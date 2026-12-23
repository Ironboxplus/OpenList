package task

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/tache"
)

type TaskGroup struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	Root string `json:"root,omitempty"`
}

func CloneGroup(g *TaskGroup) *TaskGroup {
	if g == nil {
		return nil
	}
	cp := *g
	return &cp
}

type taskGroupCtxKey struct{}

func WithGroup(ctx context.Context, g *TaskGroup) context.Context {
	if g == nil {
		return ctx
	}
	return context.WithValue(ctx, taskGroupCtxKey{}, CloneGroup(g))
}

func GroupFromContext(ctx context.Context) *TaskGroup {
	if ctx == nil {
		return nil
	}
	g, _ := ctx.Value(taskGroupCtxKey{}).(*TaskGroup)
	return CloneGroup(g)
}

type TaskExtension struct {
	tache.Base
	Creator    *model.User
	Group      *TaskGroup `json:"group,omitempty"`
	CreatedAt  *time.Time `json:"created_at,omitempty"`
	StartTime  *time.Time `json:"start_time,omitempty"`
	EndTime    *time.Time `json:"end_time,omitempty"`
	TotalBytes int64
	ApiUrl     string

	stateMu     sync.Mutex  `json:"-"`
	sawFailing  bool        `json:"-"`
	execSettled bool        `json:"-"`
	inRun       atomic.Bool `json:"-"`
	ranOnce     atomic.Bool `json:"-"`
	restarting  atomic.Bool `json:"-"`
}

func (t *TaskExtension) SetState(state tache.State) {
	t.stateMu.Lock()
	switch state {
	case tache.StateRunning:
		t.sawFailing = false
		t.execSettled = false
	case tache.StateFailing:
		t.sawFailing = true
	case tache.StateCanceled, tache.StateFailed:
		if t.sawFailing {
			t.execSettled = true
		}
	case tache.StateSucceeded:
		t.execSettled = true
	case tache.StateWaitingRetry:
		t.sawFailing = false
		t.execSettled = false
		t.ranOnce.Store(false)
	}
	t.Base.SetState(state)
	t.stateMu.Unlock()
}

func (t *TaskExtension) GetState() tache.State {
	t.stateMu.Lock()
	s := t.Base.GetState()
	t.stateMu.Unlock()
	return s
}

func (t *TaskExtension) Cancel() {
	t.stateMu.Lock()
	t.Base.Cancel()
	t.stateMu.Unlock()
}

func (t *TaskExtension) MarkRunStart() {
	t.ranOnce.Store(true)
	t.inRun.Store(true)
}

func (t *TaskExtension) MarkRunEnd() {
	t.inRun.Store(false)
}

func (t *TaskExtension) TryBeginRestart() bool {
	return t.restarting.CompareAndSwap(false, true)
}

func (t *TaskExtension) SetRestarting(v bool) {
	t.restarting.Store(v)
}

func (t *TaskExtension) IsRestarting() bool {
	return t.restarting.Load()
}

// IsSettledForRestart reports whether any prior worker execution (including
// OnFailed hooks and tache/worker.go's final SetState(finalState)) has finished.
func (t *TaskExtension) IsSettledForRestart(hasOnFailed bool) bool {
	t.stateMu.Lock()
	s := t.Base.GetState()
	settled := t.execSettled
	t.stateMu.Unlock()
	if s != tache.StateCanceled && s != tache.StateFailed {
		return false
	}
	if t.inRun.Load() {
		return false
	}
	if hasOnFailed && t.ranOnce.Load() && !settled {
		return false
	}
	return true
}

func (t *TaskExtension) SetCtx(ctx context.Context) {
	if t.Creator != nil {
		ctx = context.WithValue(ctx, conf.UserKey, t.Creator)
	}
	if len(t.ApiUrl) > 0 {
		ctx = context.WithValue(ctx, conf.ApiUrlKey, t.ApiUrl)
	}
	t.Base.SetCtx(ctx)
}

func (t *TaskExtension) SetCreator(creator *model.User) {
	t.Creator = creator
	t.Persist()
}

func (t *TaskExtension) GetCreator() *model.User {
	return t.Creator
}

func (t *TaskExtension) SetGroup(group *TaskGroup) {
	t.Group = CloneGroup(group)
	t.Persist()
}

func (t *TaskExtension) GetGroup() *TaskGroup {
	return t.Group
}

func (t *TaskExtension) SetCreatedAt(createdAt time.Time) {
	t.CreatedAt = &createdAt
}

func (t *TaskExtension) GetCreatedAt() *time.Time {
	return t.CreatedAt
}

func (t *TaskExtension) EnsureCreatedAt() {
	if t.CreatedAt == nil {
		now := time.Now()
		t.CreatedAt = &now
	}
}

// ResetCtxForRestart replaces a cancelled context with a fresh cancellable
// context so an explicit restart can execute even when AllowRetryCanceled is false.
func (t *TaskExtension) ResetCtxForRestart() {
	if t.Ctx() == nil {
		ctx, cancel := context.WithCancel(context.Background())
		t.SetCtx(ctx)
		t.SetCancelFunc(cancel)
		return
	}
	select {
	case <-t.Ctx().Done():
		ctx, cancel := context.WithCancel(context.Background())
		t.SetCtx(ctx)
		t.SetCancelFunc(cancel)
	default:
	}
}

func (t *TaskExtension) SetStartTime(startTime time.Time) {
	t.StartTime = &startTime
}

func (t *TaskExtension) GetStartTime() *time.Time {
	return t.StartTime
}

func (t *TaskExtension) SetEndTime(endTime time.Time) {
	t.EndTime = &endTime
}

func (t *TaskExtension) GetEndTime() *time.Time {
	return t.EndTime
}

func (t *TaskExtension) ClearEndTime() {
	t.EndTime = nil
}

func (t *TaskExtension) SetTotalBytes(totalBytes int64) {
	t.TotalBytes = totalBytes
}

func (t *TaskExtension) GetTotalBytes() int64 {
	return t.TotalBytes
}

func (t *TaskExtension) SetRetry(retry int, maxRetry int) {
	t.Base.SetRetry(retry, maxRetry)
	if retry > 0 || conf.Conf == nil || !conf.Conf.Tasks.AllowRetryCanceled || t.Ctx() == nil {
		return
	}
	select {
	case <-t.Ctx().Done():
		ctx, cancel := context.WithCancel(context.Background())
		t.SetCtx(ctx)
		t.SetCancelFunc(cancel)
	default:
	}
}

type TaskExtensionInfo interface {
	tache.TaskWithInfo
	GetCreator() *model.User
	GetGroup() *TaskGroup
	GetCreatedAt() *time.Time
	GetStartTime() *time.Time
	GetEndTime() *time.Time
	GetTotalBytes() int64
}
