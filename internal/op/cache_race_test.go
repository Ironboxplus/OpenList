package op_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

type nestedListDriver struct {
	model.Storage
	addition struct{}
	subLists atomic.Int32
}

func (d *nestedListDriver) Config() driver.Config {
	return driver.Config{Name: "NestedListTest", LocalSort: true, DefaultRoot: "/"}
}
func (d *nestedListDriver) GetAddition() driver.Additional { return &d.addition }
func (d *nestedListDriver) Init(context.Context) error     { return nil }
func (d *nestedListDriver) Drop(context.Context) error     { return nil }
func (d *nestedListDriver) GetRootId() string              { return "root" }
func (d *nestedListDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	return nil, errs.NotSupport
}
func (d *nestedListDriver) List(_ context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	switch dir.GetID() {
	case "root":
		return []model.Obj{&model.Object{ID: "parent", Name: "parent", IsFolder: true}}, nil
	case "parent":
		return []model.Obj{&model.Object{ID: "child", Name: "child", IsFolder: true}}, nil
	case "child":
		d.subLists.Add(1)
		return []model.Obj{&model.Object{ID: "f1", Name: "a.mkv", Size: 1}}, nil
	}
	return nil, nil
}

// DeleteDirectoryTree must evict cached descendant directories even when the
// parent directory itself is no longer present in dirCache.
func TestDeleteDirectoryTreeClearsOrphanChildren(t *testing.T) {
	ctx := context.WithValue(context.Background(), conf.SkipHookKey, struct{}{})
	d := &nestedListDriver{}
	d.ID = 9301
	d.MountPath = "/orphan-tree-cache"
	d.CacheExpiration = 30
	d.SetStatus(op.WORK)
	t.Cleanup(func() { op.Cache.DeleteDirectoryTree(d, "/") })

	if _, err := op.List(ctx, d, "/parent/child", model.ListArgs{}); err != nil {
		t.Fatal(err)
	}
	if d.subLists.Load() != 1 {
		t.Fatalf("expected 1 initial list of child, got %d", d.subLists.Load())
	}
	// Evict only /parent (simulating TTL expiry or single-dir delete), leaving /parent/child orphaned in cache.
	op.Cache.DeleteDirectory(d, "/parent")

	// Now DeleteDirectoryTree("/parent") must still evict /parent/child.
	op.Cache.DeleteDirectoryTree(d, "/parent")

	if _, err := op.List(ctx, d, "/parent/child", model.ListArgs{}); err != nil {
		t.Fatal(err)
	}
	if d.subLists.Load() != 2 {
		t.Fatalf("orphan /parent/child stayed cached after DeleteDirectoryTree(/parent): subLists=%d, want 2", d.subLists.Load())
	}
}
