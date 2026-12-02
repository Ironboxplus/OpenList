package tool

import "context"

// DownloadedHook is told that the files of a finished offline download are in
// its target directory dstDirPath.
type DownloadedHook func(ctx context.Context, taskID, dstDirPath string)

var downloadedHooks []DownloadedHook

// RegisterDownloadedHook adds a hook told about every finished download. Call
// it at start-up, before any download runs.
func RegisterDownloadedHook(h DownloadedHook) {
	downloadedHooks = append(downloadedHooks, h)
}
