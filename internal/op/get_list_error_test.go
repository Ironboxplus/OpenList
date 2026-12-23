package op_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

type listErrGetterDriver struct {
	model.Storage
	addition struct{}
	listErr  error
	gets     atomic.Int32
	mu       sync.Mutex
	extra    map[string]model.Obj
}

func (d *listErrGetterDriver) Config() driver.Config {
	return driver.Config{Name: "ListErrGetter", LocalSort: true, DefaultRoot: "/"}
}
func (d *listErrGetterDriver) GetAddition() driver.Additional { return &d.addition }
func (d *listErrGetterDriver) Init(context.Context) error     { return nil }
func (d *listErrGetterDriver) Drop(context.Context) error     { return nil }
func (d *listErrGetterDriver) GetRootId() string              { return "root-id" }
func (d *listErrGetterDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	return nil, errs.NotSupport
}
func (d *listErrGetterDriver) List(_ context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	if dir.GetID() == "root-id" {
		return []model.Obj{&model.Object{ID: "dir-id", Name: "dir", IsFolder: true}}, nil
	}
	if d.listErr != nil {
		return nil, d.listErr
	}
	return []model.Obj{&model.Object{ID: "a-id", Name: "a.txt", Size: 1}}, nil
}
func (d *listErrGetterDriver) Get(_ context.Context, p string) (model.Obj, error) {
	d.gets.Add(1)
	d.mu.Lock()
	obj, ok := d.extra[p]
	d.mu.Unlock()
	if ok {
		return obj, nil
	}
	return nil, errs.NotImplement
}
func (d *listErrGetterDriver) Remove(_ context.Context, _ model.Obj) error { return nil }

var (
	_ driver.Getter = (*listErrGetterDriver)(nil)
	_ driver.Remove = (*listErrGetterDriver)(nil)
)

// When driver.Get defers with errs.NotImplement and op.Get falls back to List,
// a List error (rate limit, 5xx, context cancel) must propagate instead of
// turning into ObjectNotFound (which makes op.Remove return nil false success).
func TestOpGetAndRemovePropagateListErrorWhenGetterReturnsNotImplement(t *testing.T) {
	ctx := context.WithValue(context.Background(), conf.SkipHookKey, struct{}{})
	boom := errors.New("429 rate limited")
	d := &listErrGetterDriver{listErr: boom}
	d.ID = 9201
	d.MountPath = "/list-err-getter"
	d.CacheExpiration = 30
	d.SetStatus(op.WORK)
	t.Cleanup(func() { op.Cache.DeleteDirectoryTree(d, "/") })

	if _, err := op.Get(ctx, d, "/dir/file.txt"); !errors.Is(err, boom) {
		t.Fatalf("op.Get swallowed List error: got %v, want %v", err, boom)
	}
	if err := op.Remove(ctx, d, "/dir/file.txt"); !errors.Is(err, boom) {
		t.Fatalf("op.Remove swallowed List error as already-deleted: got %v, want %v", err, boom)
	}
}

// A cached directory miss must still consult driver.Getter so drivers with
// virtual/filtered Get entries (e.g. NeteaseMusic .lrc, CFImgBed virtualDir,
// S3 placeholders) and externally added folders keep working.
func TestOpGetCallsDriverGetterOnCachedDirectoryMiss(t *testing.T) {
	ctx := context.WithValue(context.Background(), conf.SkipHookKey, struct{}{})
	d := &listErrGetterDriver{
		extra: map[string]model.Obj{
			"/dir/external.lrc": &model.Object{ID: "lrc-1", Name: "external.lrc", Size: 42},
		},
	}
	d.ID = 9202
	d.MountPath = "/cached-dir-getter-fallback"
	d.CacheExpiration = 30
	d.SetStatus(op.WORK)
	t.Cleanup(func() { op.Cache.DeleteDirectoryTree(d, "/") })

	if _, err := op.List(ctx, d, "/dir", model.ListArgs{}); err != nil {
		t.Fatalf("initial List: %v", err)
	}
	d.gets.Store(0)
	obj, err := op.Get(ctx, d, "/dir/external.lrc")
	if err != nil {
		t.Fatalf("op.Get on cached dir miss failed to consult driver.Getter: %v", err)
	}
	if obj.GetID() != "lrc-1" || d.gets.Load() != 1 {
		t.Fatalf("got obj=%+v gets=%d, want id=lrc-1 gets=1", obj, d.gets.Load())
	}
}
