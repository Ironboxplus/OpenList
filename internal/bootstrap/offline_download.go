package bootstrap

import (
	"github.com/OpenListTeam/OpenList/v4/internal/media"
	"github.com/OpenListTeam/OpenList/v4/internal/offline_download/tool"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

func InitOfflineDownloadTools() {
	for k, v := range tool.Tools {
		res, err := v.Init()
		if err != nil {
			utils.Log.Warnf("init offline download tool %s failed: %s", k, err)
		} else {
			utils.Log.Infof("init offline download tool %s success: %s", k, res)
		}
	}
	// a finished download that landed in a video library is added to it
	tool.RegisterDownloadedHook(media.QueueDownloadScan)
	// any direct/WebDAV/multipart/copy/move/rename write into a video library
	// schedules a debounced incremental scan of the affected work or collection
	op.RegisterWritePathHook(media.NotifyWrittenPath)
}
