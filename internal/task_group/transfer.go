package task_group

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"golang.org/x/time/rate"
)

type SrcPathToRemove string

// SkipOnGroupFailure prevents deleting source files/directories when any
// transfer in the same Move coordinator group failed or was canceled.
func (SrcPathToRemove) SkipOnGroupFailure() bool { return true }

// DstDir carries the target VFS directory when groupID is an opaque per-operation
// UUID rather than the destination path itself, isolating concurrent operations
// that write into the same directory.
type DstDir string

// ActualPath
type DstPathToHook string

// OnDone is called once the transfers of the group are over and at least one
// of them succeeded, after the hooks and the removals of the group.
type OnDone func(ctx context.Context)

func HookAndRemove(ctx context.Context, groupID string, payloads ...any) {
	defer func() {
		for _, payload := range payloads {
			if done, ok := payload.(OnDone); ok {
				done(ctx)
			}
		}
	}()
	dstPath := groupID
	for _, payload := range payloads {
		if d, ok := payload.(DstDir); ok && string(d) != "" {
			dstPath = string(d)
			break
		}
	}
	dstStorage, dstActualPath, err := op.GetStorageAndActualPath(dstPath)
	if err != nil {
		log.Error(errors.WithMessage(err, "failed get dst storage"))
		return
	}
	dstNeedHandleHook := setting.GetBool(conf.HandleHookAfterWriting)
	dstHandleHookLimit := setting.GetFloat(conf.HandleHookRateLimit, .0)
	var listLimiter *rate.Limiter
	if dstNeedHandleHook && dstHandleHookLimit > .0 {
		listLimiter = rate.NewLimiter(rate.Limit(dstHandleHookLimit), 1)
	}
	hookedPaths := make(map[string]struct{})
	handleHook := func(actualPath string) {
		if _, ok := hookedPaths[actualPath]; ok {
			return
		}
		if listLimiter != nil {
			_ = listLimiter.Wait(ctx)
		}
		files, e := op.List(ctx, dstStorage, actualPath, model.ListArgs{SkipHook: true})
		if e != nil {
			log.Errorf("failed handle objs update hook: %v", e)
		} else {
			op.HandleObjsUpdateHook(ctx, utils.GetFullPath(dstStorage.GetStorage().MountPath, actualPath), files)
			hookedPaths[actualPath] = struct{}{}
		}
	}
	if dstNeedHandleHook {
		handleHook(dstActualPath)
	}
	for _, payload := range payloads {
		switch p := payload.(type) {
		case DstPathToHook:
			if dstNeedHandleHook {
				handleHook(string(p))
			}
		case SrcPathToRemove:
			srcStorage, srcActualPath, err := op.GetStorageAndActualPath(string(p))
			if err != nil {
				log.Error(errors.WithMessage(err, "failed get src storage"))
				continue
			}
			// The destination already holds the moved objects, so skip recycle bins.
			removeCtx := context.WithValue(ctx, conf.RemovePermanentlyKey, struct{}{})
			err = verifyAndRemove(removeCtx, srcStorage, dstStorage, srcActualPath, dstActualPath)
			if err != nil {
				log.Error(err)
			}
		}
	}
}

func verifyAndRemove(ctx context.Context, srcStorage, dstStorage driver.Driver, srcPath, dstPath string) error {
	srcObj, err := op.GetUnwrap(ctx, srcStorage, srcPath)
	if err != nil {
		return errors.WithMessagef(err, "failed get src [%s] file", path.Join(srcStorage.GetStorage().MountPath, srcPath))
	}

	dstObjPath := path.Join(dstPath, srcObj.GetName())
	dstObj, err := op.GetUnwrap(ctx, dstStorage, dstObjPath)
	if err != nil {
		return errors.WithMessagef(err, "failed get dst [%s] file", path.Join(dstStorage.GetStorage().MountPath, dstObjPath))
	}
	if dstObj == nil {
		return errors.Errorf("dst [%s] object is nil", path.Join(dstStorage.GetStorage().MountPath, dstObjPath))
	}
	if model.ObjHasMask(dstObj, model.Temp) {
		return errors.Errorf("dst [%s] is still a temporary object, refusing to remove src", path.Join(dstStorage.GetStorage().MountPath, dstObjPath))
	}
	if srcObj.IsDir() != dstObj.IsDir() {
		return errors.Errorf("src [%s] and dst [%s] type mismatch (dir=%v vs %v)", path.Join(srcStorage.GetStorage().MountPath, srcPath), path.Join(dstStorage.GetStorage().MountPath, dstObjPath), srcObj.IsDir(), dstObj.IsDir())
	}

	if !dstObj.IsDir() {
		if err := verifyFileIntegrity(srcObj, dstObj); err != nil {
			return errors.WithMessagef(err, "dst [%s] verification failed, refusing to remove src", path.Join(dstStorage.GetStorage().MountPath, dstObjPath))
		}
		err = op.Remove(ctx, srcStorage, srcPath)
		if err != nil {
			return fmt.Errorf("failed remove %s: %+v", path.Join(srcStorage.GetStorage().MountPath, srcPath), err)
		}
		return nil
	}

	// Verify directory
	srcObjs, err := op.List(ctx, srcStorage, srcPath, model.ListArgs{})
	if err != nil {
		return errors.WithMessagef(err, "failed list src [%s] objs", path.Join(srcStorage.GetStorage().MountPath, srcPath))
	}

	hasErr := false
	for _, obj := range srcObjs {
		srcSubPath := path.Join(srcPath, obj.GetName())
		err := verifyAndRemove(ctx, srcStorage, dstStorage, srcSubPath, dstObjPath)
		if err != nil {
			log.Error(err)
			hasErr = true
		}
	}
	if hasErr {
		return errors.Errorf("some subitems of [%s] failed to verify and remove", path.Join(srcStorage.GetStorage().MountPath, srcPath))
	}
	err = op.Remove(ctx, srcStorage, srcPath)
	if err != nil {
		return fmt.Errorf("failed remove %s: %+v", path.Join(srcStorage.GetStorage().MountPath, srcPath), err)
	}
	return nil
}

func verifyFileIntegrity(srcObj, dstObj model.Obj) error {
	srcSize := srcObj.GetSize()
	dstSize := dstObj.GetSize()
	if srcSize >= 0 && dstSize >= 0 && srcSize != dstSize {
		return fmt.Errorf("size mismatch: src=%d dst=%d", srcSize, dstSize)
	}
	srcHash := srcObj.GetHash()
	dstHash := dstObj.GetHash()
	for _, ht := range []*utils.HashType{utils.SHA256, utils.SHA1, utils.MD5} {
		sh := strings.TrimSpace(srcHash.GetHash(ht))
		dh := strings.TrimSpace(dstHash.GetHash(ht))
		if sh != "" && dh != "" {
			if !strings.EqualFold(sh, dh) {
				return fmt.Errorf("%s hash mismatch: src=%s dst=%s", ht.Name, sh, dh)
			}
			return nil
		}
	}
	return nil
}

var TransferCoordinator *TaskGroupCoordinator = NewTaskGroupCoordinator("HookAndRemove", HookAndRemove)
