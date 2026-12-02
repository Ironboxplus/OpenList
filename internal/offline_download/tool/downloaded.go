package tool

import (
	"context"
	stdpath "path"

	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/task_group"
)

// DownloadedHook is told that the files of a finished offline download are in
// its target directory dstDirPath: when the download completes, for a tool
// that downloads into the target itself (TempDir == DstDirPath: 115's cloud
// download into a 115 folder, where OpenList writes nothing and no write hook
// fires), or else once the transfers that move the files there are over.
type DownloadedHook func(ctx context.Context, taskID, dstDirPath string)

var downloadedHooks []DownloadedHook

// RegisterDownloadedHook adds a hook told about every finished download. Call
// it at start-up, before any download runs.
func RegisterDownloadedHook(h DownloadedHook) {
	downloadedHooks = append(downloadedHooks, h)
}

// downloaded tells the hooks that the task's files are in DstDirPath.
func (t *DownloadTask) downloaded(ctx context.Context) {
	for _, h := range downloadedHooks {
		h(ctx, t.GetID(), t.DstDirPath)
	}
}

// transferThen runs queue, which queues the transfers of the downloaded files
// into DstDirPath, and has the hooks told once those transfers are over (the
// transfer group of the target directory completes with a success). The task
// holds the group open until everything is queued, so a transfer that ends
// at once cannot complete the group before the rest is in it.
func (t *DownloadTask) transferThen(queue func() error) error {
	storage, actual, err := op.GetStorageAndActualPath(t.DstDirPath)
	if err != nil {
		return queue() // which reports the same error
	}
	group := stdpath.Join(storage.GetStorage().MountPath, actual)
	task_group.TransferCoordinator.AddTask(group, task_group.OnDone(t.downloaded))
	defer task_group.TransferCoordinator.Done(context.WithoutCancel(t.Ctx()), group, false)
	return queue()
}
