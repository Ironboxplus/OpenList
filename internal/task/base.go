package task

import (
	"context"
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
	if retry > 0 || !conf.Conf.Tasks.AllowRetryCanceled || t.Ctx() == nil {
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
