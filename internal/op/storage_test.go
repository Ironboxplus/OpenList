package op_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	mapset "github.com/deckarep/golang-set/v2"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func init() {
	dB, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{})
	if err != nil {
		panic("failed to connect database")
	}
	conf.Conf = conf.DefaultConfig("data")
	db.Init(dB)
}

func TestCreateStorage(t *testing.T) {
	var storages = []struct {
		storage model.Storage
		isErr   bool
	}{
		{storage: model.Storage{Driver: "Local", MountPath: "/local", Addition: `{"root_folder_path":"."}`}, isErr: false},
		{storage: model.Storage{Driver: "Local", MountPath: "/local", Addition: `{"root_folder_path":"."}`}, isErr: true},
		{storage: model.Storage{Driver: "None", MountPath: "/none", Addition: `{"root_folder_path":"."}`}, isErr: true},
	}
	for _, storage := range storages {
		_, err := op.CreateStorage(context.Background(), storage.storage)
		if err != nil {
			if !storage.isErr {
				t.Errorf("failed to create storage: %+v", err)
			} else {
				t.Logf("expect failed to create storage: %+v", err)
			}
		}
	}
}

func TestGetStorageVirtualFilesByPath(t *testing.T) {
	setupStorages(t)
	virtualFiles := op.GetStorageVirtualFilesByPath("/a")
	var names []string
	for _, virtualFile := range virtualFiles {
		names = append(names, virtualFile.GetName())
	}
	var expectedNames = []string{"b", "c", "d"}
	if utils.SliceEqual(names, expectedNames) {
		t.Logf("passed")
	} else {
		t.Errorf("expected: %+v, got: %+v", expectedNames, names)
	}
}

func TestGetBalancedStorage(t *testing.T) {
	set := mapset.NewSet[string]()
	for i := 0; i < 5; i++ {
		storage := op.GetBalancedStorage("/a/d/e1")
		set.Add(storage.GetStorage().MountPath)
	}
	expected := mapset.NewSet([]string{"/a/d/e1", "/a/d/e1.balance"}...)
	if !expected.Equal(set) {
		t.Errorf("expected: %+v, got: %+v", expected, set)
	}
}

func setupStorages(t *testing.T) {
	var storages = []model.Storage{
		{Driver: "Local", MountPath: "/a/b", Order: 0, Addition: `{"root_folder_path":"."}`},
		{Driver: "Local", MountPath: "/adc", Order: 0, Addition: `{"root_folder_path":"."}`},
		{Driver: "Local", MountPath: "/a/c", Order: 1, Addition: `{"root_folder_path":"."}`},
		{Driver: "Local", MountPath: "/a/d", Order: 2, Addition: `{"root_folder_path":"."}`},
		{Driver: "Local", MountPath: "/a/d/e1", Order: 3, Addition: `{"root_folder_path":"."}`},
		{Driver: "Local", MountPath: "/a/d/e", Order: 4, Addition: `{"root_folder_path":"."}`},
		{Driver: "Local", MountPath: "/a/d/e1.balance", Order: 4, Addition: `{"root_folder_path":"."}`},
	}
	for _, storage := range storages {
		_, err := op.CreateStorage(context.Background(), storage)
		if err != nil {
			t.Fatalf("failed to create storage: %+v", err)
		}
	}
}

// A storage is put in the map only after its status is set, so a reader that
// finds it never sees the status the previous run left in the database.
func TestStorageInMapHasFinalStatus(t *testing.T) {
	ctx := context.Background()
	for i := 0; i < 50; i++ {
		mount := fmt.Sprintf("/final-status-%d", i)
		row := model.Storage{Driver: "Local", MountPath: mount, Addition: `{"root_folder_path":"."}`}
		row.SetStatus("stale error from the previous run")
		if err := db.CreateStorage(&row); err != nil {
			t.Fatal(err)
		}
		bad := make(chan string, 1)
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				default:
				}
				if st, err := op.GetStorageByMountPath(mount); err == nil {
					if got := st.GetStorage().Status; got != op.WORK {
						bad <- got
					}
					return
				}
			}
		}()
		err := op.LoadStorage(ctx, row)
		close(stop)
		<-done
		if err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-bad:
			t.Fatalf("found %s in the map with status %q", mount, got)
		default:
		}
	}
}

type blockingDropDriver struct {
	model.Storage
	addition struct{}
}

var (
	blockingDropOnce    sync.Once
	blockingDropMu      sync.Mutex
	blockingDropEntered chan struct{}
	blockingDropRelease chan struct{}
)

func (d *blockingDropDriver) Config() driver.Config {
	return driver.Config{Name: "BlockingDropTest", CheckStatus: true, DefaultRoot: "/"}
}
func (d *blockingDropDriver) GetAddition() driver.Additional { return &d.addition }
func (d *blockingDropDriver) Init(context.Context) error     { return nil }
func (d *blockingDropDriver) Drop(context.Context) error {
	blockingDropMu.Lock()
	entered, release := blockingDropEntered, blockingDropRelease
	blockingDropMu.Unlock()
	if entered != nil {
		select {
		case <-entered:
		default:
			close(entered)
		}
	}
	if release != nil {
		<-release
	}
	return nil
}
func (d *blockingDropDriver) List(context.Context, model.Obj, model.ListArgs) ([]model.Obj, error) {
	return nil, nil
}
func (d *blockingDropDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	return nil, errs.NotSupport
}

// While UpdateStorage is blocked inside Drop (for example closing a cfs volume),
// neither the database row nor the in-memory driver may keep reporting "work".
func TestUpdateStorageDoesNotReportWorkWhileDropping(t *testing.T) {
	blockingDropOnce.Do(func() {
		op.RegisterDriver(func() driver.Driver { return &blockingDropDriver{} })
	})
	ctx := context.Background()
	mount := "/blocking-drop-test"
	id, err := op.CreateStorage(ctx, model.Storage{
		Driver:    "BlockingDropTest",
		MountPath: mount,
		Addition:  "{}",
	})
	if err != nil {
		t.Fatalf("CreateStorage: %v", err)
	}
	t.Cleanup(func() {
		blockingDropMu.Lock()
		blockingDropEntered = nil
		blockingDropRelease = nil
		blockingDropMu.Unlock()
		_ = op.DeleteStorageById(ctx, id)
	})

	row, err := db.GetStorageById(id)
	if err != nil {
		t.Fatalf("GetStorageById: %v", err)
	}
	if row.Status != op.WORK {
		t.Fatalf("initial status = %q, want %q", row.Status, op.WORK)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	blockingDropMu.Lock()
	blockingDropEntered = entered
	blockingDropRelease = release
	blockingDropMu.Unlock()

	updated := *row
	updated.Remark = "updated-while-dropping"
	done := make(chan error, 1)
	go func() {
		done <- op.UpdateStorage(ctx, updated)
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("UpdateStorage never entered Drop")
	}

	midRow, err := db.GetStorageById(id)
	if err != nil {
		t.Fatalf("GetStorageById during Drop: %v", err)
	}
	if midRow.Status == op.WORK {
		close(release)
		<-done
		t.Fatalf("db status remained %q while UpdateStorage was blocked in Drop", midRow.Status)
	}
	if st, err := op.GetStorageByMountPath(mount); err == nil && st.GetStorage().Status == op.WORK {
		close(release)
		<-done
		t.Fatalf("in-memory storage status remained %q while UpdateStorage was blocked in Drop", st.GetStorage().Status)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("UpdateStorage failed: %v", err)
	}
	afterRow, err := db.GetStorageById(id)
	if err != nil {
		t.Fatalf("GetStorageById after UpdateStorage: %v", err)
	}
	if afterRow.Status != op.WORK {
		t.Fatalf("db status after UpdateStorage = %q, want %q", afterRow.Status, op.WORK)
	}
}
