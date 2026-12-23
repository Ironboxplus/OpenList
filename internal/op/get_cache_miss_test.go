package op_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

// countingGetterDriver models a cached storage that also implements
// driver.Getter (like 115_open) and counts List and Get calls.
type countingGetterDriver struct {
	model.Storage
	addition struct{}
	lists    atomic.Int32
	gets     atomic.Int32
	mu       sync.Mutex
	files    map[string]model.Obj
}

func (d *countingGetterDriver) Config() driver.Config {
	return driver.Config{Name: "CountingGetter", LocalSort: true, DefaultRoot: "/"}
}
func (d *countingGetterDriver) GetAddition() driver.Additional { return &d.addition }
func (d *countingGetterDriver) Init(context.Context) error     { return nil }
func (d *countingGetterDriver) Drop(context.Context) error     { return nil }
func (d *countingGetterDriver) GetRootId() string              { return "root-id" }

func (d *countingGetterDriver) List(_ context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	d.lists.Add(1)
	if dir.GetID() == "root-id" {
		return []model.Obj{&model.Object{ID: "logs-id", Name: "logs", IsFolder: true}}, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]model.Obj, 0, len(d.files))
	for _, f := range d.files {
		out = append(out, f)
	}
	return out, nil
}

func (d *countingGetterDriver) Get(_ context.Context, path string) (model.Obj, error) {
	d.gets.Add(1)
	if path == "/logs" {
		return &model.Object{ID: "logs-id", Name: "logs", IsFolder: true}, nil
	}
	return nil, errs.ObjectNotFound
}

func (d *countingGetterDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	return nil, errs.NotSupport
}

func (d *countingGetterDriver) Remove(_ context.Context, obj model.Obj) error {
	d.mu.Lock()
	delete(d.files, obj.GetName())
	d.mu.Unlock()
	return nil
}

var (
	_ driver.Getter = (*countingGetterDriver)(nil)
	_ driver.Remove = (*countingGetterDriver)(nil)
)

// When a directory's listing is already in op.Cache.dirCache, looking up or
// removing a missing (or already-removed) file in that directory must not
// bypass dirCache to hit driver.Get on every miss.
func TestOpGetDoesNotCallDriverGetOnCachedDirectoryMiss(t *testing.T) {
	ctx := context.WithValue(context.Background(), conf.SkipHookKey, struct{}{})
	d := &countingGetterDriver{
		files: map[string]model.Obj{
			"seg-0.gz": &model.Object{ID: "id-0", Name: "seg-0.gz", Size: 10},
			"seg-1.gz": &model.Object{ID: "id-1", Name: "seg-1.gz", Size: 10},
		},
	}
	d.ID = 9101
	d.MountPath = "/counting-getter-miss"
	d.CacheExpiration = 30
	d.SetStatus(op.WORK)
	t.Cleanup(func() { op.Cache.DeleteDirectoryTree(d, "/") })

	if _, err := op.List(ctx, d, "/logs", model.ListArgs{}); err != nil {
		t.Fatalf("initial List: %v", err)
	}
	if err := op.Remove(ctx, d, "/logs/seg-0.gz"); err != nil {
		t.Fatalf("first Remove: %v", err)
	}
	d.lists.Store(0)
	d.gets.Store(0)

	// Removing an already-removed file or looking up a missing file in the
	// cached /logs directory must not fall through to driver.Get.
	if err := op.Remove(ctx, d, "/logs/seg-0.gz"); err != nil {
		t.Fatalf("second Remove of already-removed file: %v", err)
	}
	if _, err := op.Get(ctx, d, "/logs/missing.gz"); !errs.IsObjectNotFound(err) {
		t.Fatalf("Get missing file = %v, want ObjectNotFound", err)
	}
	if got := d.gets.Load(); got != 0 {
		t.Fatalf("cached directory miss called driver.Get %d times, want 0", got)
	}
	if got := d.lists.Load(); got != 0 {
		t.Fatalf("cached directory miss called driver.List %d times, want 0", got)
	}
}
