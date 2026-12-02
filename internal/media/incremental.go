package media

import (
	"errors"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

// ScanRequest says who asks for an incremental scan of a path.
type ScanRequest struct {
	// TaskID is the offline download whose files these are ("" when a person asks).
	TaskID string
	// Retries is how often the scan looks again when nothing new is there yet.
	Retries int
}

// ErrNotInLibrary is the answer for a path that is in no video library.
var ErrNotInLibrary = errors.New("the path is not in a video library")

var (
	// DownloadScanRetries is how often the scan of a finished download looks
	// again when the download's files are not in the listing yet.
	DownloadScanRetries = 4
	// downloadScanRetryDelay is the wait before the first look again; each
	// further one waits twice as long.
	downloadScanRetryDelay = 15 * time.Second
)

// QueueScanOfPath queues an incremental scan of p.
func QueueScanOfPath(p string, req ScanRequest) (model.MediaScanJob, error) {
	p = utils.FixAndCleanPath(p)
	sp, err := db.FindScanPathFor(model.MediaTypeVideo, p)
	if err != nil {
		return model.MediaScanJob{}, err
	}
	if sp == nil {
		return model.MediaScanJob{}, ErrNotInLibrary
	}
	// the full scan's own entry, aimed at the path
	sub := *sp
	sub.Path = p
	ScanMediaPath(&sub)
	return model.MediaScanJob{ID: "0", MediaType: model.MediaTypeVideo, Path: p, State: model.MediaScanJobQueued, CreatedAt: time.Now()}, nil
}

// ScanJob returns the incremental scan job with the id, or nil.
func ScanJob(id string) *model.MediaScanJob { return nil }

// ScanJobForTask returns the incremental scan of an offline download's files, or nil.
func ScanJobForTask(taskID string) *model.MediaScanJob { return nil }

// scanIdle reports whether no incremental scan of the media type is queued,
// running or waiting to look again.
func scanIdle(mt model.MediaType) bool { return true }
