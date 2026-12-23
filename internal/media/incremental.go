package media

import (
	"context"
	"errors"
	"fmt"
	stdpath "path"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/media/identify"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
)

// Incremental scans: what a finished offline download, or a person's "scan
// this folder", adds to a video library. The other media servers do the same
// with the path a downloader reports (Plex library/sections/{id}/refresh?path=,
// Kodi VideoLibrary.Scan(directory), Jellyfin /Library/Media/Updated, Sonarr's
// Connect calling them on import): the path, not the library.
//
// A full scan (doScanPath) lists the whole scan path, reads every work, and
// removes the rows it did not produce. An incremental scan of a path p lists p
// once and reads only what is new there, or, when p is a folder inside a work,
// that one work; works already in the library cost no request, which matters
// on 115 (about one call a second). It removes nothing: what it did not read it
// did not produce, so removing is left to the full scan. The targets are read
// as the full scan reads them (scanTargets), and the folders they sit in are
// consolidated afterwards as after a full scan.
//
// One scan of a media type runs at a time (lockScans): a request that comes
// while a full scan runs waits for it in the queue. Video libraries only for
// now; music is read by album (doScanMusicByAlbum) and has no incremental scan
// yet.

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
	// again when the download's files are not in the listing yet: a cloud
	// drive can list a finished offline download a little later.
	DownloadScanRetries = 4
	// downloadScanRetryDelay is the wait before the first look again; each
	// further one waits twice as long (15 s, 30 s, 1 min, 2 min).
	downloadScanRetryDelay = 15 * time.Second
)

// keptJobs is how many finished jobs are kept for the progress endpoint and
// the task list.
const keptJobs = 50

var scanLocks = map[model.MediaType]*sync.Mutex{
	model.MediaTypeVideo: {},
	model.MediaTypeMusic: {},
	model.MediaTypeImage: {},
	model.MediaTypeBook:  {},
}

// lockScans waits until no other scan of the media type runs and returns the
// unlock: a full scan and the incremental ones of a type run one at a time.
func lockScans(mt model.MediaType) func() {
	l, ok := scanLocks[mt]
	if !ok {
		return func() {}
	}
	l.Lock()
	return l.Unlock
}

type scanJob struct {
	view    model.MediaScanJob
	taskIDs []string
	retries int           // looks again left
	delay   time.Duration // before the next look again
}

func (j *scanJob) snapshot() model.MediaScanJob {
	v := j.view
	v.Items = append([]model.MediaScanJobItem{}, j.view.Items...)
	return v
}

// jobQueue holds the incremental scans of the video libraries: the queued ones
// in order, the running one, those waiting to look again, and the last
// finished ones. Everything in it is guarded by mu.
type jobQueue struct {
	mu      sync.Mutex
	pending []*scanJob
	working bool
	jobs    []*scanJob // oldest first
}

var videoJobs = &jobQueue{}

// QueueScanOfPath queues an incremental scan of p, which must be in a video
// library. A request for a path whose scan has not started (queued, or
// waiting to look again) joins that scan.
func QueueScanOfPath(p string, req ScanRequest) (model.MediaScanJob, error) {
	p = utils.FixAndCleanPath(p)
	sp, err := db.FindScanPathFor(model.MediaTypeVideo, p)
	if err != nil {
		return model.MediaScanJob{}, err
	}
	if sp == nil {
		return model.MediaScanJob{}, ErrNotInLibrary
	}
	return videoJobs.add(p, req), nil
}

// QueueDownloadScan is the offline download hook: the files of a finished
// download that landed in a video library are added to it, when the setting
// (on by default) and the video library are on.
func QueueDownloadScan(_ context.Context, taskID, dstDirPath string) {
	if !setting.GetBool(conf.MediaEnabled) || !setting.GetBool(conf.MediaScanOnDownload) {
		return
	}
	if cfg, err := db.GetMediaConfig(model.MediaTypeVideo); err != nil || !cfg.Enabled {
		return
	}
	_, err := QueueScanOfPath(dstDirPath, ScanRequest{TaskID: taskID, Retries: DownloadScanRetries})
	if err != nil && !errors.Is(err, ErrNotInLibrary) {
		log.Warnf("media scan of download %s [%s]: %v", taskID, dstDirPath, err)
	}
}

func (q *jobQueue) add(p string, req ScanRequest) model.MediaScanJob {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, j := range q.jobs {
		if j.view.Path == p && (j.view.State == model.MediaScanJobQueued || j.view.State == model.MediaScanJobWaiting) {
			if req.TaskID != "" {
				j.taskIDs = append(j.taskIDs, req.TaskID)
			}
			j.retries = max(j.retries, req.Retries)
			return j.snapshot()
		}
	}
	j := &scanJob{
		view: model.MediaScanJob{
			ID: uuid.NewString(), MediaType: model.MediaTypeVideo, Path: p,
			State: model.MediaScanJobQueued, Items: []model.MediaScanJobItem{}, CreatedAt: time.Now(),
		},
		retries: req.Retries,
		delay:   downloadScanRetryDelay,
	}
	if req.TaskID != "" {
		j.taskIDs = []string{req.TaskID}
	}
	q.jobs = append(q.jobs, j)
	q.trim()
	q.pending = append(q.pending, j)
	q.start()
	return j.snapshot()
}

// start runs the worker if it is not running. Call with mu.
func (q *jobQueue) start() {
	if !q.working {
		q.working = true
		go q.work()
	}
}

// trim forgets the oldest finished jobs beyond keptJobs. Call with mu.
func (q *jobQueue) trim() {
	finished := 0
	for _, j := range q.jobs {
		if j.view.EndedAt != nil {
			finished++
		}
	}
	kept := q.jobs[:0]
	for _, j := range q.jobs {
		if j.view.EndedAt != nil && finished > keptJobs {
			finished--
			continue
		}
		kept = append(kept, j)
	}
	q.jobs = kept
}

func (q *jobQueue) work() {
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.working = false
			q.mu.Unlock()
			return
		}
		j := q.pending[0]
		q.pending = q.pending[1:]
		q.mu.Unlock()
		q.run(j)
	}
}

func (q *jobQueue) run(j *scanJob) {
	unlock := lockScans(model.MediaTypeVideo)
	q.mu.Lock()
	j.view.State = model.MediaScanJobRunning
	j.view.Attempt++
	p := j.view.Path
	q.mu.Unlock()
	items, found, err := scanPathIncrementally(context.Background(), p)
	unlock()

	q.mu.Lock()
	defer q.mu.Unlock()
	// only "not there yet" is looked at again: nothing new in the listing, or
	// the folder itself not found; any other error ends the job
	notYet := (err == nil && !found) || errs.IsObjectNotFound(err)
	if notYet && j.retries > 0 {
		j.retries--
		j.view.State = model.MediaScanJobWaiting
		delay := j.delay
		j.delay *= 2
		time.AfterFunc(delay, func() { q.again(j) })
		return
	}
	now := time.Now()
	j.view.EndedAt = &now
	j.view.Items = items
	if err != nil {
		j.view.State = model.MediaScanJobFailed
		j.view.Error = err.Error()
		log.Warnf("media incremental scan [%s]: %v", p, err)
	} else {
		j.view.State = model.MediaScanJobDone
		log.Infof("media incremental scan [%s]: %d works added or changed (look %d)", p, len(items), j.view.Attempt)
	}
	q.trim()
}

// again queues a job that waited to look again.
func (q *jobQueue) again(j *scanJob) {
	q.mu.Lock()
	defer q.mu.Unlock()
	j.view.State = model.MediaScanJobQueued
	q.pending = append(q.pending, j)
	q.start()
}

// find returns a copy of the first job that matches, newest first.
func (q *jobQueue) find(match func(*scanJob) bool) *model.MediaScanJob {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := len(q.jobs) - 1; i >= 0; i-- {
		if match(q.jobs[i]) {
			v := q.jobs[i].snapshot()
			return &v
		}
	}
	return nil
}

// ScanJob returns the incremental scan job with the id, or nil.
func ScanJob(id string) *model.MediaScanJob {
	return videoJobs.find(func(j *scanJob) bool { return j.view.ID == id })
}

// ScanJobForTask returns the incremental scan of an offline download's files, or nil.
func ScanJobForTask(taskID string) *model.MediaScanJob {
	if taskID == "" {
		return nil
	}
	return videoJobs.find(func(j *scanJob) bool {
		for _, id := range j.taskIDs {
			if id == taskID {
				return true
			}
		}
		return false
	})
}

// ScanJobs returns the incremental scans of the media type, newest first.
func ScanJobs(mt model.MediaType) []model.MediaScanJob {
	if mt != model.MediaTypeVideo {
		return nil
	}
	q := videoJobs
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]model.MediaScanJob, 0, len(q.jobs))
	for i := len(q.jobs) - 1; i >= 0; i-- {
		out = append(out, q.jobs[i].snapshot())
	}
	return out
}

// scanIdle reports whether no incremental scan of the media type is queued,
// running or waiting to look again.
func scanIdle(mt model.MediaType) bool {
	if mt != model.MediaTypeVideo {
		return true
	}
	q := videoJobs
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, j := range q.jobs {
		if j.view.EndedAt == nil {
			return false
		}
	}
	return true
}

// scanPathIncrementally adds to its library what is new at p. It returns the
// works it added or changed, whether there was anything new, and the error
// that kept it from reading p.
func scanPathIncrementally(ctx context.Context, p string) ([]model.MediaScanJobItem, bool, error) {
	sp, err := db.FindScanPathFor(model.MediaTypeVideo, p)
	if err != nil {
		return nil, false, err
	}
	if sp == nil {
		return nil, false, ErrNotInLibrary // the library went away since the request
	}
	targets, depth, refreshed, err := incrementalTargets(ctx, sp, p)
	if err != nil || len(targets) == 0 {
		return nil, false, err
	}
	before := map[string]string{}
	forgotParent := map[string]bool{}
	for _, t := range targets {
		if it, err := db.GetVideoItemByPath(t); err == nil && it != nil {
			before[t] = fingerprint(it)
		}
		// If the parent directory was not already freshly listed by
		// incrementalTargets, drop its single-dir cache entry so newly added
		// works/collections are visible even on non-Getter drivers.
		parent := stdpath.Dir(t)
		if !refreshed[parent] && !forgotParent[parent] {
			forgetDir(parent)
			forgotParent[parent] = true
		}
		// a known work is read again past what the last scan left in the cache
		forgetListings(t)
	}
	res := scanTargets(ctx, sp, targets, depth, &ScanProgress{})
	if len(res.unread) == len(targets) {
		return nil, false, res.unread[targets[0]]
	}
	ConsolidateVideoFolders(ctx, parentDirs(res.queue))
	items := []model.MediaScanJobItem{}
	found := false
	for _, id := range res.saved {
		it, err := db.GetMediaItemByID(id)
		if err != nil {
			continue
		}
		if old, ok := before[db.MediaItemPath(it)]; ok && old == fingerprint(it) {
			continue // a known work the scan found as it was
		}
		found = true
		if !it.Hidden {
			items = append(items, jobItem(it))
		}
	}
	return items, found, nil
}

// incrementalTargets finds what a scan of p reads: the new works directly in
// p when p is the library (or a collection in it), else the one work p is or
// is inside. depth gives how far below the library's own works a target is.
func incrementalTargets(ctx context.Context, sp *model.MediaScanPath, p string) ([]string, map[string]int, map[string]bool, error) {
	depth := map[string]int{}
	refreshed := map[string]bool{}
	if !sp.PathMerge {
		// a work per video file: the files below p not yet in the library
		objs, err := scanList(ctx, p, &fs.ListArgs{NoLog: true, Refresh: true})
		if err != nil {
			return nil, nil, nil, err
		}
		refreshed[p] = true
		var files, failed []string
		for _, o := range objs {
			child := stdpath.Join(p, o.GetName())
			if o.IsDir() {
				_ = walkVFS(ctx, child, sp.MediaType, &files, &failed)
			} else if isMediaFile(o.GetName(), sp.MediaType) {
				files = append(files, child)
			}
		}
		news, err := notInLibrary(files)
		return news, depth, refreshed, err
	}
	root := utils.FixAndCleanPath(sp.Path)
	if p == root {
		news, err := newMembers(ctx, p, false)
		refreshed[p] = true
		return news, depth, refreshed, err
	}
	segs := strings.Split(strings.TrimPrefix(p, strings.TrimSuffix(root, "/")+"/"), "/")
	cur, d := stdpath.Join(root, segs[0]), 0
	for i := 1; ; i++ {
		it, err := db.GetVideoItemByPath(cur)
		if err != nil {
			return nil, nil, nil, err
		}
		if it != nil && it.VideoType == model.VideoTypeCollection && d < maxCollectionDepth {
			if i == len(segs) {
				// p is the collection: the new works in it
				news, err := newMembers(ctx, cur, true)
				refreshed[cur] = true
				for _, n := range news {
					depth[n] = d + 1
				}
				return news, depth, refreshed, err
			}
			cur, d = stdpath.Join(cur, segs[i]), d+1
			continue
		}
		// a work, new or known: p is it or a folder inside it
		depth[cur] = d
		return []string{cur}, depth, refreshed, nil
	}
}

// newMembers lists dir once (past the cache) and returns what in it would be a
// work of its own and is not in the library yet: the folders and videos of the
// library, or the members of a collection.
func newMembers(ctx context.Context, dir string, collection bool) ([]string, error) {
	objs, err := scanList(ctx, dir, &fs.ListArgs{NoLog: true, Refresh: true})
	if err != nil {
		return nil, err
	}
	var members []string
	if collection {
		entries := make([]identify.Entry, 0, len(objs))
		for _, o := range objs {
			entries = append(entries, identify.Entry{Name: o.GetName(), IsDir: o.IsDir(), Size: o.GetSize()})
		}
		members = collectionChildren(dir, entries)
	} else {
		for _, o := range objs {
			if o.IsDir() || isMediaFile(o.GetName(), model.MediaTypeVideo) {
				members = append(members, stdpath.Join(dir, o.GetName()))
			}
		}
	}
	return notInLibrary(members)
}

// notInLibrary keeps the paths that have no work yet (removed works count as
// none), plus unlocked auto-ignored folders so an empty/partial collection
// folder scanned mid-upload is re-evaluated once its works land.
func notInLibrary(paths []string) ([]string, error) {
	var out []string
	for _, p := range paths {
		it, err := db.GetVideoItemByPath(p)
		if err != nil {
			return nil, err
		}
		if it == nil || (it.VideoType == model.VideoTypeIgnore && !it.Locked && it.Source != model.MediaSourceManual) {
			out = append(out, p)
		}
	}
	return out, nil
}

// forgetDir drops the cached listing of the single directory p (non-recursive).
func forgetDir(p string) {
	if s, actual, err := op.GetStorageAndActualPath(p); err == nil {
		op.Cache.DeleteDirectory(s, actual)
	}
}

// forgetListings drops the cached listings of p and below.
func forgetListings(p string) {
	if s, actual, err := op.GetStorageAndActualPath(p); err == nil {
		op.Cache.DeleteDirectoryTree(s, actual)
	}
}

// fingerprint is what a scan can change of a work.
func fingerprint(it *model.MediaItem) string {
	return fmt.Sprintf("%s|%t|%d|%t|%s", it.VideoType, it.IsFolder, it.FileSize, it.Hidden, it.Episodes)
}

func jobItem(it *model.MediaItem) model.MediaScanJobItem {
	title, _ := it.DisplayTitles(setting.GetStr(conf.MediaTitleSource, model.TitleSourceFile))
	if title == "" {
		title = it.FileName
	}
	return model.MediaScanJobItem{ID: it.ID, Path: db.MediaItemPath(it), Title: title, IsFolder: it.IsFolder, Recognized: recognized(it)}
}

// recognized is the opposite of the frontend's isPendingMedia: a locked work,
// or one the rules or a match are sure of with no candidates left to choose.
func recognized(it *model.MediaItem) bool {
	if it.Locked {
		return true
	}
	c := strings.TrimSpace(it.Candidates)
	return it.Confidence >= model.MediaPendingConfidence && (c == "" || c == "[]" || c == "null")
}
