package task_group

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

func TestVerifyFileIntegrity(t *testing.T) {
	now := time.Now()
	obj := func(name string, size int64, hashes map[*utils.HashType]string) model.Obj {
		return &model.Object{
			Name:     name,
			Size:     size,
			Modified: now,
			HashInfo: utils.NewHashInfoByMap(hashes),
		}
	}

	if err := verifyFileIntegrity(
		obj("a.bin", 100, map[*utils.HashType]string{utils.SHA1: "abcdef"}),
		obj("a.bin", 100, map[*utils.HashType]string{utils.SHA1: "ABCDEF"}),
	); err != nil {
		t.Fatalf("case-insensitive matching SHA1 failed: %v", err)
	}

	if err := verifyFileIntegrity(
		obj("a.bin", 100, nil),
		obj("a.bin", 50, nil),
	); err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("expected size mismatch error, got %v", err)
	}

	if err := verifyFileIntegrity(
		obj("a.bin", 100, map[*utils.HashType]string{utils.SHA1: "111111"}),
		obj("a.bin", 100, map[*utils.HashType]string{utils.SHA1: "222222"}),
	); err == nil || !strings.Contains(err.Error(), "hash mismatch") {
		t.Fatalf("expected hash mismatch error, got %v", err)
	}

	// Missing hash on one side is allowed as long as sizes match.
	if err := verifyFileIntegrity(
		obj("a.bin", 100, map[*utils.HashType]string{utils.SHA1: "111111"}),
		obj("a.bin", 100, nil),
	); err != nil {
		t.Fatalf("missing hash on dst with matching size should pass: %v", err)
	}
}

type mockVerifyDriver struct {
	model.Storage
	objs    map[string]model.Obj
	removed []string
}

func (m *mockVerifyDriver) Config() driver.Config {
	return driver.Config{Name: "mock-verify", NoCache: true}
}
func (m *mockVerifyDriver) GetAddition() driver.Additional { return &driver.RootPath{} }
func (m *mockVerifyDriver) Init(context.Context) error     { return nil }
func (m *mockVerifyDriver) Drop(context.Context) error     { return nil }
func (m *mockVerifyDriver) List(_ context.Context, _ model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	var out []model.Obj
	for _, o := range m.objs {
		out = append(out, o)
	}
	return out, nil
}
func (m *mockVerifyDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	return nil, nil
}
func (m *mockVerifyDriver) Get(_ context.Context, p string) (model.Obj, error) {
	if o, ok := m.objs[p]; ok {
		return o, nil
	}
	return nil, nil
}
func (m *mockVerifyDriver) Remove(_ context.Context, o model.Obj) error {
	m.removed = append(m.removed, o.GetPath())
	return nil
}

func TestVerifyAndRemoveRefusesTempObjectAndMismatches(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	srcFile := &model.Object{
		Path:     "/movie.mkv",
		Name:     "movie.mkv",
		Size:     2048,
		Modified: now,
		HashInfo: utils.NewHashInfoByMap(map[*utils.HashType]string{utils.SHA1: "aaaa"}),
	}
	srcDrv := &mockVerifyDriver{
		Storage: model.Storage{MountPath: "/src"},
		objs:    map[string]model.Obj{"/movie.mkv": srcFile},
	}

	// 1) Destination still marked model.Temp must refuse to remove source.
	dstTemp := &mockVerifyDriver{
		Storage: model.Storage{MountPath: "/dst"},
		objs: map[string]model.Obj{
			"/movie.mkv": &model.ObjWrapMask{
				Obj:  &model.Object{Path: "/movie.mkv", Name: "movie.mkv", Size: 2048, Modified: now},
				Mask: model.Temp,
			},
		},
	}
	if err := verifyAndRemove(ctx, srcDrv, dstTemp, "/movie.mkv", "/"); err == nil {
		t.Fatal("expected verifyAndRemove to reject model.Temp destination")
	}
	if len(srcDrv.removed) != 0 {
		t.Fatalf("source was removed despite model.Temp dst: %v", srcDrv.removed)
	}

	// 2) Destination with mismatched size must refuse to remove source.
	dstShort := &mockVerifyDriver{
		Storage: model.Storage{MountPath: "/dst"},
		objs: map[string]model.Obj{
			"/movie.mkv": &model.Object{Path: "/movie.mkv", Name: "movie.mkv", Size: 1024, Modified: now},
		},
	}
	if err := verifyAndRemove(ctx, srcDrv, dstShort, "/movie.mkv", "/"); err == nil {
		t.Fatal("expected verifyAndRemove to reject truncated destination")
	}
	if len(srcDrv.removed) != 0 {
		t.Fatalf("source was removed despite size mismatch: %v", srcDrv.removed)
	}

	// 3) Verified matching destination removes source cleanly.
	dstOK := &mockVerifyDriver{
		Storage: model.Storage{MountPath: "/dst"},
		objs: map[string]model.Obj{
			"/movie.mkv": &model.Object{
				Path:     "/movie.mkv",
				Name:     "movie.mkv",
				Size:     2048,
				Modified: now,
				HashInfo: utils.NewHashInfoByMap(map[*utils.HashType]string{utils.SHA1: "AAAA"}),
			},
		},
	}
	if err := verifyAndRemove(ctx, srcDrv, dstOK, "/movie.mkv", "/"); err != nil {
		t.Fatalf("expected matching dst to remove src, got %v", err)
	}
	if len(srcDrv.removed) != 1 || srcDrv.removed[0] != "/movie.mkv" {
		t.Fatalf("removed = %v, want [/movie.mkv]", srcDrv.removed)
	}
}

func TestTransferCoordinatorIsolatesConcurrentGroupsToSameDstDir(t *testing.T) {
	c := NewTaskGroupCoordinator("test-iso", HookAndRemove)
	ctx := context.Background()

	var doneA, doneB int
	c.AddTask("op-uuid-A", DstDir("/nowhere/shared-dst"))
	c.AppendPayload("op-uuid-A", OnDone(func(context.Context) { doneA++ }))
	c.AddTask("op-uuid-B", DstDir("/nowhere/shared-dst"))
	c.AppendPayload("op-uuid-B", OnDone(func(context.Context) { doneB++ }))

	// Finishing op A must fire op A's OnDone immediately even though op B
	// targets the exact same destination directory and is still pending.
	c.Done(ctx, "op-uuid-A", true)
	if doneA != 1 || doneB != 0 {
		t.Fatalf("after op A done: doneA=%d doneB=%d, want 1/0", doneA, doneB)
	}
	c.Done(ctx, "op-uuid-B", true)
	if doneA != 1 || doneB != 1 {
		t.Fatalf("after op B done: doneA=%d doneB=%d, want 1/1", doneA, doneB)
	}
}
