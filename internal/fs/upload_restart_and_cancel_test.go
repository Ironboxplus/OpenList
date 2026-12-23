package fs

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/task_group"
	"github.com/OpenListTeam/tache"
	"github.com/google/uuid"
)

func TestUploadTaskCanRestartRejected(t *testing.T) {
	ut := &UploadTask{}
	if err := ut.CanRestart(); err == nil {
		t.Fatal("UploadTask.CanRestart() = nil, want non-nil error")
	}
}

func TestArchiveContentUploadTaskAtomicFinalized(t *testing.T) {
	sub := filepath.Join(t.TempDir(), "extract-dir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	at := &ArchiveContentUploadTask{FilePath: sub}
	if err := at.CanRestart(); err != nil {
		t.Fatalf("CanRestart before finalize = %v, want nil", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = at.CanRestart()
			at.deleteSrcFile()
		}()
	}
	wg.Wait()
	if err := at.CanRestart(); err == nil {
		t.Fatal("CanRestart after finalize = nil, want error")
	}
	if _, err := os.Stat(sub); !os.IsNotExist(err) {
		t.Fatalf("expected temp dir %q removed, stat err = %v", sub, err)
	}
}

func TestFileTransferTaskCancelCapturesGroupIDBeforeSetRetry(t *testing.T) {
	prevConf := conf.Conf
	conf.Conf = conf.DefaultConfig(t.TempDir())
	t.Cleanup(func() { conf.Conf = prevConf })

	oldGID := uuid.NewString()
	task_group.TransferCoordinator.AddTask(oldGID, nil)

	ft := &FileTransferTask{
		TaskType: copy,
		groupID:  oldGID,
	}
	ctx, cancel := context.WithCancel(context.Background())
	ft.SetCtx(ctx)
	ft.SetCancelFunc(cancel)
	ft.SetState(tache.StatePending)

	// Cancel claims oldGID synchronously and starts Done(oldGID, false) async;
	// immediately calling SetRetry must assign a fresh groupID without racing
	// or having the stale async goroutine mark the new group done.
	ft.Cancel()
	ft.SetRetry(0, 1)

	newGID := ft.groupID
	if newGID == "" || newGID == oldGID {
		t.Fatalf("expected fresh groupID after SetRetry, old=%q new=%q", oldGID, newGID)
	}
	time.Sleep(40 * time.Millisecond)
	if ft.coordDone.Load() {
		t.Fatal("stale Cancel goroutine poisoned coordDone of restarted task")
	}
	ft.finishCoord(context.Background(), false, false)
	if !ft.coordDone.Load() {
		t.Fatal("expected finishCoord to mark new group done")
	}
}
