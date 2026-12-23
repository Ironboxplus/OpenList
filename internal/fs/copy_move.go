package fs

import (
	"context"
	"fmt"
	stdpath "path"
	"sync/atomic"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/internal/task"
	"github.com/OpenListTeam/OpenList/v4/internal/task_group"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/OpenListTeam/tache"
	"github.com/google/uuid"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
)

type taskType uint8

func (t taskType) String() string {
	switch t {
	case copy:
		return "copy"
	case move:
		return "move"
	case merge:
		return "merge"
	default:
		return "unknown"
	}
}

const (
	copy taskType = iota
	move
	merge
)

type FileTransferTask struct {
	TaskData
	TaskType        taskType
	groupID         string
	coordDone       atomic.Bool
	spawnedChildren bool
}

func (t *FileTransferTask) finishCoord(ctx context.Context, neutral, success bool) {
	gid := t.groupID
	if gid == "" || !t.coordDone.CompareAndSwap(false, true) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	} else {
		ctx = context.WithoutCancel(ctx)
	}
	if neutral {
		task_group.TransferCoordinator.ReleaseHolder(ctx, gid)
	} else {
		task_group.TransferCoordinator.Done(ctx, gid, success)
	}
}

func (t *FileTransferTask) finishCoordAsync(ctx context.Context, neutral, success bool) {
	gid := t.groupID
	if gid == "" || !t.coordDone.CompareAndSwap(false, true) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	} else {
		ctx = context.WithoutCancel(ctx)
	}
	go func() {
		if neutral {
			task_group.TransferCoordinator.ReleaseHolder(ctx, gid)
		} else {
			task_group.TransferCoordinator.Done(ctx, gid, success)
		}
	}()
}

func (t *FileTransferTask) GetName() string {
	return fmt.Sprintf("%s [%s](%s) to [%s](%s)", t.TaskType, t.SrcStorageMp, t.SrcActualPath, t.DstStorageMp, t.DstActualPath)
}

func (t *FileTransferTask) Run() error {
	t.MarkRunStart()
	defer t.MarkRunEnd()
	t.spawnedChildren = false
	if t.SrcStorage == nil {
		if srcStorage, _, err := op.GetStorageAndActualPath(t.SrcStorageMp); err == nil {
			t.SrcStorage = srcStorage
		} else {
			return err
		}
		if dstStorage, _, err := op.GetStorageAndActualPath(t.DstStorageMp); err == nil {
			t.DstStorage = dstStorage
		} else {
			return err
		}
	}

	t.ClearEndTime()
	t.SetStartTime(time.Now())
	defer func() { t.SetEndTime(time.Now()) }()
	return t.RunWithNextTaskCallback(func(nextTask *FileTransferTask) error {
		t.spawnedChildren = true
		task_group.TransferCoordinator.AddTask(t.groupID, nil)
		if t.TaskType == copy || t.TaskType == merge {
			CopyTaskManager.Add(nextTask)
		} else {
			MoveTaskManager.Add(nextTask)
		}
		return nil
	})
}

func (t *FileTransferTask) OnSucceeded() {
	t.finishCoord(t.Ctx(), t.spawnedChildren, true)
}

func (t *FileTransferTask) OnFailed() {
	t.finishCoord(t.Ctx(), false, false)
}

func (t *FileTransferTask) Cancel() {
	prevState := t.GetState()
	t.TaskData.Cancel()
	if prevState == tache.StatePending || prevState == tache.StateWaitingRetry {
		t.finishCoordAsync(t.Ctx(), false, false)
	}
}

func (t *FileTransferTask) SetRetry(retry int, maxRetry int) {
	t.TaskData.SetRetry(retry, maxRetry)
	if retry == 0 &&
		(len(t.groupID) == 0 || // 重启恢复
			(t.GetErr() == nil && t.GetState() != tache.StatePending)) { // 手动重试
		t.groupID = uuid.NewString()
		t.coordDone.Store(false)
		dstDir := stdpath.Join(t.DstStorageMp, t.DstActualPath)
		task_group.TransferCoordinator.AddTask(t.groupID, task_group.DstDir(dstDir))
		if t.TaskType == move {
			task_group.TransferCoordinator.AppendPayload(t.groupID, task_group.SrcPathToRemove(stdpath.Join(t.SrcStorageMp, t.SrcActualPath)))
		}
	}
}

func supportsNamedNativeCopy(storage driver.Driver) bool {
	_, hasMkdir := storage.(driver.Mkdir)
	if !hasMkdir {
		_, hasMkdir = storage.(driver.MkdirResult)
	}
	_, hasCopy := storage.(driver.Copy)
	if !hasCopy {
		_, hasCopy = storage.(driver.CopyResult)
	}
	_, hasMove := storage.(driver.Move)
	if !hasMove {
		_, hasMove = storage.(driver.MoveResult)
	}
	_, hasRename := storage.(driver.Rename)
	if !hasRename {
		_, hasRename = storage.(driver.RenameResult)
	}
	_, hasRemove := storage.(driver.Remove)
	return hasMkdir && hasCopy && hasMove && hasRename && hasRemove
}

func namedCopyStageObjectPath(stageDirPath, srcPath, dstName string) string {
	name := stdpath.Base(srcPath)
	if dstName != "" {
		name = dstName
	}
	return stdpath.Join(stageDirPath, name)
}

func copyNamedInStorage(ctx context.Context, storage driver.Driver, srcPath, dstDirPath, dstName string) error {
	stageDirPath := stdpath.Join(dstDirPath, ".openlist-copy-"+uuid.NewString())
	stageCtx := context.WithValue(ctx, conf.SkipHookKey, struct{}{})
	if err := op.MakeDir(stageCtx, storage, stageDirPath); err != nil {
		return errors.WithMessage(err, "failed create copy staging directory")
	}
	stageCreated := true
	removeStage := func() error {
		return op.Remove(stageCtx, storage, stageDirPath)
	}
	defer func() {
		if !stageCreated {
			return
		}
		if err := removeStage(); err != nil {
			log.WithError(err).Warnf("copy staging directory remains and requires cleanup: %s", stageDirPath)
		}
	}()

	if err := op.Copy(stageCtx, storage, srcPath, stageDirPath); err != nil {
		return errors.WithMessage(err, "failed copy object into staging directory")
	}
	srcName := stdpath.Base(srcPath)
	stageObjPath := namedCopyStageObjectPath(stageDirPath, srcPath, "")
	if srcName != dstName {
		if err := op.Rename(stageCtx, storage, stageObjPath, dstName); err != nil {
			return errors.WithMessage(err, "failed rename object in staging directory")
		}
		stageObjPath = namedCopyStageObjectPath(stageDirPath, srcPath, dstName)
	}
	// Staging operations suppress hooks so intermediate paths stay invisible.
	// The final move intentionally uses the caller context to publish the target
	// and trigger the normal cache/update hooks exactly once.
	if err := op.Move(ctx, storage, stageObjPath, dstDirPath); err != nil {
		return errors.WithMessage(err, "failed move copied object from staging directory")
	}
	if err := removeStage(); err != nil {
		return errors.WithMessagef(err, "failed remove copy staging directory %s; cleanup will be retried", stageDirPath)
	}
	stageCreated = false
	return nil
}

func transfer(ctx context.Context, taskType taskType, srcObjPath, dstDirPath, dstName string, skipHook ...bool) (task.TaskExtensionInfo, error) {
	srcStorage, srcObjActualPath, err := op.GetStorageAndActualPath(srcObjPath)
	if err != nil {
		return nil, errors.WithMessage(err, "failed get src storage")
	}
	dstStorage, dstDirActualPath, err := op.GetStorageAndActualPath(dstDirPath)
	if err != nil {
		return nil, errors.WithMessage(err, "failed get dst storage")
	}

	if srcStorage.GetStorage() == dstStorage.GetStorage() {
		if utils.IsBool(skipHook...) {
			ctx = context.WithValue(ctx, conf.SkipHookKey, struct{}{})
		}
		if taskType == copy || taskType == merge {
			if dstName != "" {
				if supportsNamedNativeCopy(srcStorage) {
					err = copyNamedInStorage(ctx, srcStorage, srcObjActualPath, dstDirActualPath, dstName)
					if !errors.Is(err, errs.NotImplement) && !errors.Is(err, errs.NotSupport) {
						return nil, err
					}
				}
			} else {
				err = op.Copy(ctx, srcStorage, srcObjActualPath, dstDirActualPath)
				if !errors.Is(err, errs.NotImplement) && !errors.Is(err, errs.NotSupport) {
					return nil, err
				}
			}
		} else {
			err = op.Move(ctx, srcStorage, srcObjActualPath, dstDirActualPath)
			if !errors.Is(err, errs.NotImplement) && !errors.Is(err, errs.NotSupport) {
				return nil, err
			}
		}
	}

	// Use the transfer path when native copy cannot preserve the destination
	// name or the source and destination storages differ.
	group := task.GroupFromContext(ctx)
	if group == nil {
		group = &task.TaskGroup{
			ID:   uuid.NewString(),
			Name: stdpath.Base(srcObjPath),
			Root: stdpath.Dir(srcObjPath),
		}
	}
	t := &FileTransferTask{
		TaskData: TaskData{
			TaskExtension: task.TaskExtension{
				Group: group,
			},
			SrcStorage:    srcStorage,
			DstStorage:    dstStorage,
			SrcActualPath: srcObjActualPath,
			DstActualPath: dstDirActualPath,
			DstName:       dstName,
			SrcStorageMp:  srcStorage.GetStorage().MountPath,
			DstStorageMp:  dstStorage.GetStorage().MountPath,
		},
		TaskType: taskType,
	}
	t.EnsureCreatedAt()

	t.groupID = uuid.NewString()
	task_group.TransferCoordinator.AddTask(t.groupID, task_group.DstDir(stdpath.Join(t.DstStorageMp, t.DstActualPath)))
	if ctx.Value(conf.NoTaskKey) != nil {
		var callback func(nextTask *FileTransferTask) error
		hasSuccess := false
		callback = func(nextTask *FileTransferTask) error {
			nextTask.Base.SetCtx(ctx)
			err := nextTask.RunWithNextTaskCallback(callback)
			if err == nil {
				hasSuccess = true
			}
			return err
		}
		t.Base.SetCtx(ctx)
		err = t.RunWithNextTaskCallback(callback)
		if err == nil {
			hasSuccess = true
		}
		if taskType == move && err == nil {
			task_group.TransferCoordinator.AppendPayload(t.groupID, task_group.SrcPathToRemove(srcObjPath))
		}
		doneOK := hasSuccess
		if taskType == move {
			doneOK = err == nil && hasSuccess
		}
		task_group.TransferCoordinator.Done(context.WithoutCancel(ctx), t.groupID, doneOK)
		return nil, err
	}

	t.Creator, _ = ctx.Value(conf.UserKey).(*model.User)
	t.ApiUrl = conf.GetApiUrl(ctx)
	if taskType == copy || taskType == merge {
		CopyTaskManager.Add(t)
	} else {
		task_group.TransferCoordinator.AppendPayload(t.groupID, task_group.SrcPathToRemove(srcObjPath))
		MoveTaskManager.Add(t)
	}
	return t, nil
}

func (t *FileTransferTask) RunWithNextTaskCallback(f func(nextTask *FileTransferTask) error) error {
	t.Status = "getting src object"
	srcObj, err := op.Get(t.Ctx(), t.SrcStorage, t.SrcActualPath)
	if err != nil {
		return errors.WithMessagef(err, "failed get src [%s] file", t.SrcActualPath)
	}

	if srcObj.IsDir() {
		t.Status = "src object is dir, listing objs"
		objs, err := op.List(t.Ctx(), t.SrcStorage, t.SrcActualPath, model.ListArgs{})
		if err != nil {
			return errors.WithMessagef(err, "failed list src [%s] objs", t.SrcActualPath)
		}
		dstName := srcObj.GetName()
		if t.DstName != "" {
			dstName = t.DstName
		}
		dstActualPath := stdpath.Join(t.DstActualPath, dstName)
		task_group.TransferCoordinator.AppendPayload(t.groupID, task_group.DstPathToHook(dstActualPath))

		t.Status = "ensuring destination directory exists"
		if err := op.MakeDir(t.Ctx(), t.DstStorage, dstActualPath); err != nil {
			return errors.WithMessagef(err, "failed create dst dir [%s]", dstActualPath)
		}
		existedObjs := make(map[string]bool)
		if t.TaskType == merge {
			existedObjs, err = t.existingDstFiles(dstActualPath)
			if err != nil {
				return err
			}
		}

		for _, obj := range objs {
			if err := t.Ctx().Err(); err != nil {
				return err
			}

			if t.TaskType == merge && !obj.IsDir() && existedObjs[obj.GetName()] {
				// skip existed file
				continue
			}

			child := &FileTransferTask{
				TaskType: t.TaskType,
				TaskData: TaskData{
					TaskExtension: task.TaskExtension{
						Creator: t.Creator,
						Group:   task.CloneGroup(t.Group),
						ApiUrl:  t.ApiUrl,
					},
					SrcStorage:    t.SrcStorage,
					DstStorage:    t.DstStorage,
					SrcActualPath: stdpath.Join(t.SrcActualPath, obj.GetName()),
					DstActualPath: dstActualPath,
					SrcStorageMp:  t.SrcStorageMp,
					DstStorageMp:  t.DstStorageMp,
				},
				groupID: t.groupID,
			}
			child.EnsureCreatedAt()
			err = f(child)
			if err != nil {
				return err
			}
		}
		t.Status = fmt.Sprintf("src object is dir, added all %s tasks of objs", t.TaskType)
		return nil
	}

	t.Status = "getting src object link"
	link, srcObj, err := op.Link(t.Ctx(), t.SrcStorage, t.SrcActualPath, model.LinkArgs{})
	if err != nil {
		return errors.WithMessagef(err, "failed get [%s] link", t.SrcActualPath)
	}
	// any link provided is seekable
	streamObj := srcObj
	if t.DstName != "" {
		streamObj = &model.ObjWrapName{Name: t.DstName, Obj: srcObj}
	}
	ss, err := stream.NewSeekableStream(&stream.FileStream{
		Obj: streamObj,
		Ctx: t.Ctx(),
	}, link)
	if err != nil {
		_ = link.Close()
		return errors.WithMessagef(err, "failed get [%s] stream", t.SrcActualPath)
	}
	t.SetTotalBytes(ss.GetSize())
	t.Status = "uploading"
	return op.Put(context.WithValue(t.Ctx(), conf.SkipHookKey, struct{}{}), t.DstStorage, t.DstActualPath, ss, t.SetProgress)
}

// existingDstFiles wraps existingDstFilesFn with the storage-bound List call,
// for use by RunWithNextTaskCallback. Returns the set of file names already
// present at dstActualPath; a non-existent destination yields an empty map
// rather than an error so merge tasks can run against a fresh destination.
func (t *FileTransferTask) existingDstFiles(dstActualPath string) (map[string]bool, error) {
	listDst := func(ctx context.Context, path string) ([]model.Obj, error) {
		return op.List(ctx, t.DstStorage, path, model.ListArgs{})
	}
	return existingDstFilesFn(t.Ctx(), listDst, dstActualPath)
}

// existingDstFilesFn collects names of files (not directories) already
// present at dstPath. A non-existent destination (errs.ObjectNotFound,
// possibly wrapped) is treated as an empty result so merge tasks can run
// against fresh destinations — see PR #1898. Other List errors propagate.
//
// listDst is injected so tests can drive this without a real storage driver.
func existingDstFilesFn(
	ctx context.Context,
	listDst func(context.Context, string) ([]model.Obj, error),
	dstPath string,
) (map[string]bool, error) {
	dstObjs, err := listDst(ctx, dstPath)
	if err != nil && !errors.Is(err, errs.ObjectNotFound) {
		return nil, errors.WithMessagef(err, "failed list dst [%s] objs", dstPath)
	}
	existed := make(map[string]bool, len(dstObjs))
	for _, obj := range dstObjs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !obj.IsDir() {
			existed[obj.GetName()] = true
		}
	}
	return existed, nil
}

var (
	CopyTaskManager *tache.Manager[*FileTransferTask]
	MoveTaskManager *tache.Manager[*FileTransferTask]
)
