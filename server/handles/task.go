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

func restartSingleTask[T task.TaskExtensionInfo](ctx context.Context, manager task.Manager[T], t T) string {
	state := t.GetState()
	if state == tache.StateSucceeded {
		return "task already succeeded"
	}
	if state != tache.StateCanceled && state != tache.StateFailed {
		manager.Cancel(t.GetID())
		deadline := time.NewTimer(restartCancelWait)
		tick := time.NewTicker(20 * time.Millisecond)
		defer deadline.Stop()
		defer tick.Stop()
		for {
			s := t.GetState()
			if s == tache.StateCanceled || s == tache.StateFailed {
				break
			}
			if s == tache.StateSucceeded {
				return "task already succeeded"
			}
			select {
			case <-ctx.Done():
				return "restart timed out waiting for cancel"
			case <-deadline.C:
				return "task is still canceling, retry shortly"
			case <-tick.C:
			}
		}
	}
	if r, ok := any(t).(interface{ ResetCtxForRestart() }); ok {
		r.ResetCtxForRestart()
	}
	manager.Retry(t.GetID())
	return ""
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
		manager.Retry(task.GetID())
		common.SuccessResp(c)
	}))
	g.POST("/cancel_some", getBatchHandler(manager, func(task T) {
		manager.Cancel(task.GetID())
	}))
	g.POST("/delete_some", getBatchHandler(manager, func(task T) {
		manager.Remove(task.GetID())
	}))
	g.POST("/retry_some", getBatchHandler(manager, func(task T) {
		manager.Retry(task.GetID())
	}))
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
		for _, tid := range tids {
			t, ok := manager.GetByID(tid)
			if !ok || !isTaskOwner(t, isAdmin, uid) {
				retErrs[tid] = "task not found"
				continue
			}
			if msg := restartSingleTask(c.Request.Context(), manager, t); msg != "" {
				retErrs[tid] = msg
			}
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
