package handles

import (
	"context"
	"math"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/media"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/task"

	"github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/offline_download/tool"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/OpenListTeam/OpenList/v4/server/common"
	"github.com/OpenListTeam/tache"
	"github.com/gin-gonic/gin"
)

type TaskInfo struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Creator     string      `json:"creator"`
	CreatorRole int         `json:"creator_role"`
	State       tache.State `json:"state"`
	Status      string      `json:"status"`
	Progress    float64     `json:"progress"`
	GroupID     string      `json:"group_id,omitempty"`
	GroupName   string      `json:"group_name,omitempty"`
	GroupRoot   string      `json:"group_root,omitempty"`
	CreatedAt   *time.Time  `json:"created_at,omitempty"`
	StartTime   *time.Time  `json:"start_time"`
	EndTime     *time.Time  `json:"end_time"`
	TotalBytes  int64       `json:"total_bytes"`
	Error       string      `json:"error"`
	// MediaScan is the scan that adds a finished offline download's files to
	// the video library they landed in, if there is one.
	MediaScan *model.MediaScanJob `json:"media_scan,omitempty"`
}

func getTaskInfo[T task.TaskExtensionInfo](t T) TaskInfo {
	errMsg := ""
	if t.GetErr() != nil {
		errMsg = t.GetErr().Error()
	}
	progress := t.GetProgress()
	// if progress is NaN, set it to 100
	if math.IsNaN(progress) {
		progress = 100
	}
	creatorName := ""
	creatorRole := -1
	if t.GetCreator() != nil {
		creatorName = t.GetCreator().Username
		creatorRole = t.GetCreator().Role
	}
	var groupID, groupName, groupRoot string
	if g := t.GetGroup(); g != nil {
		groupID = g.ID
		groupName = g.Name
		groupRoot = g.Root
	}
	return TaskInfo{
		ID:          t.GetID(),
		Name:        t.GetName(),
		Creator:     creatorName,
		CreatorRole: creatorRole,
		State:       t.GetState(),
		Status:      t.GetStatus(),
		Progress:    progress,
		GroupID:     groupID,
		GroupName:   groupName,
		GroupRoot:   groupRoot,
		CreatedAt:   t.GetCreatedAt(),
		StartTime:   t.GetStartTime(),
		EndTime:     t.GetEndTime(),
		TotalBytes:  t.GetTotalBytes(),
		Error:       errMsg,
		MediaScan:   media.ScanJobForTask(t.GetID()),
	}
}

func getTaskInfos[T task.TaskExtensionInfo](tasks []T) []TaskInfo {
	return utils.MustSliceConvert(tasks, getTaskInfo[T])
}

func argsContains[T comparable](v T, slice ...T) bool {
	return utils.SliceContains(slice, v)
}

func getUserInfo(c *gin.Context) (bool, uint, bool) {
	if user, ok := c.Request.Context().Value(conf.UserKey).(*model.User); ok {
		return user.IsAdmin(), user.ID, true
	} else {
		return false, 0, false
	}
}

func isTaskOwner[T task.TaskExtensionInfo](t T, isAdmin bool, uid uint) bool {
	if isAdmin {
		return true
	}
	creator := t.GetCreator()
	return creator != nil && creator.ID == uid
}

func getTargetedHandler[T task.TaskExtensionInfo](manager task.Manager[T], callback func(c *gin.Context, task T)) gin.HandlerFunc {
	return func(c *gin.Context) {
		isAdmin, uid, ok := getUserInfo(c)
		if !ok {
			// if there is no bug, here is unreachable
			common.ErrorStrResp(c, "user invalid", 401)
			return
		}
		t, ok := manager.GetByID(c.Query("tid"))
		if !ok {
			common.ErrorStrResp(c, "task not found", 404)
			return
		}
		if !isTaskOwner(t, isAdmin, uid) {
			// to avoid an attacker using error messages to guess valid TID, return a 404 rather than a 403
			common.ErrorStrResp(c, "task not found", 404)
			return
		}
		callback(c, t)
	}
}

func getBatchHandler[T task.TaskExtensionInfo](manager task.Manager[T], callback func(task T)) gin.HandlerFunc {
	return func(c *gin.Context) {
		isAdmin, uid, ok := getUserInfo(c)
		if !ok {
			common.ErrorStrResp(c, "user invalid", 401)
			return
		}
		var tids []string
		if err := c.ShouldBind(&tids); err != nil {
			common.ErrorStrResp(c, "invalid request format", 400)
			return
		}
		retErrs := make(map[string]string)
		for _, tid := range tids {
			t, ok := manager.GetByID(tid)
			if !ok || !isTaskOwner(t, isAdmin, uid) {
				retErrs[tid] = "task not found"
				continue
			}
			callback(t)
		}
		common.SuccessResp(c, retErrs)
	}
}

var restartCancelWait = 2 * time.Second

type restartableTask interface {
	TryBeginRestart() bool
	SetRestarting(bool)
	IsSettledForRestart(hasOnFailed bool) bool
	ResetCtxForRestart()
}

type restartCheckTask interface {
	CanRestart() error
}

func restartTasksBatch[T task.TaskExtensionInfo](ctx context.Context, manager task.Manager[T], tasks []T) map[string]string {
	retErrs := make(map[string]string)
	type pendingItem struct {
		t           T
		id          string
		hasOnFailed bool
	}
	var waiting []pendingItem
	var ready []T

	// Pass 1: validate states and cancel all active tasks concurrently so N tasks
	// unwind in parallel under a single shared deadline.
	for _, t := range tasks {
		id := t.GetID()
		if chk, ok := any(t).(restartCheckTask); ok {
			if err := chk.CanRestart(); err != nil {
				retErrs[id] = err.Error()
				continue
			}
		}
		state := t.GetState()
		switch state {
		case tache.StateSucceeded:
			retErrs[id] = "task already succeeded"
		case tache.StatePending:
			// Already queued to run; canceling a queued task while workers are busy
			// would leave it stuck canceling until popped.
			continue
		case tache.StateCanceled, tache.StateFailed:
			if r, ok := any(t).(restartableTask); ok {
				if !r.TryBeginRestart() {
					retErrs[id] = "restart already in progress"
					continue
				}
				_, hasOnFailed := any(t).(tache.OnFailed)
				if !r.IsSettledForRestart(hasOnFailed) {
					waiting = append(waiting, pendingItem{t: t, id: id, hasOnFailed: hasOnFailed})
				} else {
					ready = append(ready, t)
				}
			} else {
				ready = append(ready, t)
			}
		default:
			if r, ok := any(t).(restartableTask); ok {
				if !r.TryBeginRestart() {
					retErrs[id] = "restart already in progress"
					continue
				}
			}
			manager.Cancel(id)
			_, hasOnFailed := any(t).(tache.OnFailed)
			waiting = append(waiting, pendingItem{t: t, id: id, hasOnFailed: hasOnFailed})
		}
	}

	// Pass 2: wait for all canceled workers (including OnFailed hooks and tache's
	// final SetState) to finish under one shared deadline before retrying.
	if len(waiting) > 0 {
		deadline := time.NewTimer(restartCancelWait)
		tick := time.NewTicker(15 * time.Millisecond)
		defer deadline.Stop()
		defer tick.Stop()
		remaining := waiting
		for len(remaining) > 0 {
			var next []pendingItem
			for _, item := range remaining {
				s := item.t.GetState()
				if s == tache.StateSucceeded {
					if r, ok := any(item.t).(restartableTask); ok {
						r.SetRestarting(false)
					}
					retErrs[item.id] = "task already succeeded"
					continue
				}
				settled := false
				if r, ok := any(item.t).(restartableTask); ok {
					settled = r.IsSettledForRestart(item.hasOnFailed)
				} else {
					settled = s == tache.StateCanceled || s == tache.StateFailed
				}
				if settled {
					ready = append(ready, item.t)
				} else {
					next = append(next, item)
				}
			}
			remaining = next
			if len(remaining) == 0 {
				break
			}
			select {
			case <-ctx.Done():
				for _, item := range remaining {
					if r, ok := any(item.t).(restartableTask); ok {
						r.SetRestarting(false)
					}
					retErrs[item.id] = "restart timed out waiting for cancel"
				}
				remaining = nil
			case <-deadline.C:
				for _, item := range remaining {
					if r, ok := any(item.t).(restartableTask); ok {
						r.SetRestarting(false)
					}
					retErrs[item.id] = "task is still canceling, retry shortly"
				}
				remaining = nil
			case <-tick.C:
			}
		}
	}

	for _, t := range ready {
		if r, ok := any(t).(restartableTask); ok {
			r.ResetCtxForRestart()
			r.SetRestarting(false)
		}
		manager.Retry(t.GetID())
	}
	return retErrs
}

func taskRoute[T task.TaskExtensionInfo](g *gin.RouterGroup, manager task.Manager[T]) {
	g.GET("/undone", func(c *gin.Context) {
		isAdmin, uid, ok := getUserInfo(c)
		if !ok {
			// if there is no bug, here is unreachable
			common.ErrorStrResp(c, "user invalid", 401)
			return
		}
		common.SuccessResp(c, getTaskInfos(manager.GetByCondition(func(t T) bool {
			return isTaskOwner(t, isAdmin, uid) &&
				argsContains(t.GetState(), tache.StatePending, tache.StateRunning, tache.StateCanceling,
					tache.StateErrored, tache.StateFailing, tache.StateWaitingRetry, tache.StateBeforeRetry)
		})))
	})
	g.GET("/done", func(c *gin.Context) {
		isAdmin, uid, ok := getUserInfo(c)
		if !ok {
			// if there is no bug, here is unreachable
			common.ErrorStrResp(c, "user invalid", 401)
			return
		}
		common.SuccessResp(c, getTaskInfos(manager.GetByCondition(func(t T) bool {
			return isTaskOwner(t, isAdmin, uid) &&
				argsContains(t.GetState(), tache.StateCanceled, tache.StateFailed, tache.StateSucceeded)
		})))
	})
	g.POST("/info", getTargetedHandler(manager, func(c *gin.Context, task T) {
		common.SuccessResp(c, getTaskInfo(task))
	}))
	g.POST("/cancel", getTargetedHandler(manager, func(c *gin.Context, task T) {
		manager.Cancel(task.GetID())
		common.SuccessResp(c)
	}))
	g.POST("/delete", getTargetedHandler(manager, func(c *gin.Context, task T) {
		manager.Remove(task.GetID())
		common.SuccessResp(c)
	}))
	g.POST("/retry", getTargetedHandler(manager, func(c *gin.Context, task T) {
		if chk, ok := any(task).(restartCheckTask); ok {
			if err := chk.CanRestart(); err != nil {
				common.ErrorResp(c, err, 400)
				return
			}
		}
		manager.Retry(task.GetID())
		common.SuccessResp(c)
	}))
	g.POST("/cancel_some", getBatchHandler(manager, func(task T) {
		manager.Cancel(task.GetID())
	}))
	g.POST("/delete_some", getBatchHandler(manager, func(task T) {
		manager.Remove(task.GetID())
	}))
	g.POST("/retry_some", func(c *gin.Context) {
		isAdmin, uid, ok := getUserInfo(c)
		if !ok {
			common.ErrorStrResp(c, "user invalid", 401)
			return
		}
		var tids []string
		if err := c.ShouldBind(&tids); err != nil {
			common.ErrorStrResp(c, "invalid request format", 400)
			return
		}
		retErrs := make(map[string]string)
		for _, tid := range tids {
			t, ok := manager.GetByID(tid)
			if !ok || !isTaskOwner(t, isAdmin, uid) {
				retErrs[tid] = "task not found"
				continue
			}
			if chk, ok := any(t).(restartCheckTask); ok {
				if err := chk.CanRestart(); err != nil {
					retErrs[tid] = err.Error()
					continue
				}
			}
			manager.Retry(t.GetID())
		}
		common.SuccessResp(c, retErrs)
	})
	g.POST("/restart_some", func(c *gin.Context) {
		isAdmin, uid, ok := getUserInfo(c)
		if !ok {
			common.ErrorStrResp(c, "user invalid", 401)
			return
		}
		var tids []string
		if err := c.ShouldBind(&tids); err != nil {
			common.ErrorStrResp(c, "invalid request format", 400)
			return
		}
		retErrs := make(map[string]string)
		var owned []T
		for _, tid := range tids {
			t, ok := manager.GetByID(tid)
			if !ok || !isTaskOwner(t, isAdmin, uid) {
				retErrs[tid] = "task not found"
				continue
			}
			owned = append(owned, t)
		}
		for tid, msg := range restartTasksBatch(c.Request.Context(), manager, owned) {
			retErrs[tid] = msg
		}
		common.SuccessResp(c, retErrs)
	})
	g.POST("/clear_done", func(c *gin.Context) {
		isAdmin, uid, ok := getUserInfo(c)
		if !ok {
			// if there is no bug, here is unreachable
			common.ErrorStrResp(c, "user invalid", 401)
			return
		}
		manager.RemoveByCondition(func(t T) bool {
			return isTaskOwner(t, isAdmin, uid) &&
				argsContains(t.GetState(), tache.StateCanceled, tache.StateFailed, tache.StateSucceeded)
		})
		common.SuccessResp(c)
	})
	g.POST("/clear_succeeded", func(c *gin.Context) {
		isAdmin, uid, ok := getUserInfo(c)
		if !ok {
			// if there is no bug, here is unreachable
			common.ErrorStrResp(c, "user invalid", 401)
			return
		}
		manager.RemoveByCondition(func(t T) bool {
			return isTaskOwner(t, isAdmin, uid) && t.GetState() == tache.StateSucceeded
		})
		common.SuccessResp(c)
	})
	g.POST("/retry_failed", func(c *gin.Context) {
		isAdmin, uid, ok := getUserInfo(c)
		if !ok {
			// if there is no bug, here is unreachable
			common.ErrorStrResp(c, "user invalid", 401)
			return
		}
		tasks := manager.GetByCondition(func(t T) bool {
			return isTaskOwner(t, isAdmin, uid) && t.GetState() == tache.StateFailed
		})
		for _, t := range tasks {
			manager.Retry(t.GetID())
		}
		common.SuccessResp(c)
	})
}

func SetupTaskRoute(g *gin.RouterGroup) {
	taskRoute(g.Group("/upload"), fs.UploadTaskManager)
	taskRoute(g.Group("/copy"), fs.CopyTaskManager)
	taskRoute(g.Group("/move"), fs.MoveTaskManager)
	taskRoute(g.Group("/offline_download"), tool.DownloadTaskManager)
	taskRoute(g.Group("/offline_download_transfer"), tool.TransferTaskManager)
	taskRoute(g.Group("/decompress"), fs.ArchiveDownloadTaskManager)
	taskRoute(g.Group("/decompress_upload"), fs.ArchiveContentUploadTaskManager)
}
