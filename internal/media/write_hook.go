package media

import (
	stdpath "path"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	log "github.com/sirupsen/logrus"
)

// WriteScanDebounce coalesces multi-file uploads (such as uploading a new
// collection folder containing many movies) into a single incremental scan once
// writes to that work/collection settle, preventing premature half-uploaded
// classification and respecting rate-limited cloud drives (e.g. 115 1 req/s).
var WriteScanDebounce = 5 * time.Second

type debouncedEntry struct {
	timer *time.Timer
	gen   uint64
}

type writeDebouncer struct {
	mu      sync.Mutex
	entries map[string]*debouncedEntry
	seq     uint64
}

var (
	videoWriteDebouncer = &writeDebouncer{entries: map[string]*debouncedEntry{}}
	writeHookOnce       sync.Once
	writeHookCh         = make(chan string, 1024)
)

func ensureWriteHookWorker() {
	writeHookOnce.Do(func() {
		go func() {
			for p := range writeHookCh {
				processWrittenPath(p)
			}
		}()
	})
}

func (d *writeDebouncer) schedule(target string) {
	delay := WriteScanDebounce
	d.mu.Lock()
	d.seq++
	gen := d.seq
	if cur, ok := d.entries[target]; ok {
		cur.timer.Stop()
	}
	var entry *debouncedEntry
	entry = &debouncedEntry{
		gen: gen,
		timer: time.AfterFunc(delay, func() {
			d.mu.Lock()
			cur := d.entries[target]
			if cur != entry || cur.gen != gen {
				d.mu.Unlock()
				return
			}
			delete(d.entries, target)
			d.mu.Unlock()
			if _, err := QueueScanOfPath(target, ScanRequest{Retries: 1}); err != nil {
				log.Debugf("media write-triggered scan [%s]: %v", target, err)
			}
		}),
	}
	d.entries[target] = entry
	d.mu.Unlock()
}

// NotifyWrittenPath is registered as an op.WritePathHook so any upload, copy,
// move, rename, WebDAV or multipart write into a video media library queues a
// debounced incremental scan of the affected top-level work or collection.
// Work is dispatched asynchronously so hot upload/copy/move paths never block on SQLite.
func NotifyWrittenPath(vfsPath string) {
	if !setting.GetBool(conf.MediaEnabled) {
		return
	}
	ensureWriteHookWorker()
	select {
	case writeHookCh <- vfsPath:
	default:
		log.Debugf("media write hook queue full, dropping path [%s]", vfsPath)
	}
}

func processWrittenPath(vfsPath string) {
	if !setting.GetBool(conf.MediaEnabled) {
		return
	}
	cfg, err := db.GetMediaConfig(model.MediaTypeVideo)
	if err != nil || !cfg.Enabled {
		return
	}
	p := utils.FixAndCleanPath(vfsPath)
	sp, err := db.FindScanPathFor(model.MediaTypeVideo, p)
	if err != nil || sp == nil {
		return
	}
	target := writeScanTarget(sp, p)
	videoWriteDebouncer.schedule(target)
}

func writeScanTarget(sp *model.MediaScanPath, p string) string {
	root := utils.FixAndCleanPath(sp.Path)
	if p == root {
		return root
	}
	if !sp.PathMerge {
		dir := stdpath.Dir(p)
		if utils.IsSubPath(root, dir) {
			return dir
		}
		return root
	}
	rel := strings.TrimPrefix(p, strings.TrimSuffix(root, "/")+"/")
	parts := strings.Split(rel, "/")
	if len(parts) == 0 || parts[0] == "" {
		return root
	}
	// Walk through already-indexed collection segments (up to maxCollectionDepth)
	// so uploading a new movie into a nested existing collection or a new episode
	// into an existing show inside a collection targets that exact member, while
	// brand-new collections target their top-level folder below root.
	cur := root
	for i := 0; i < len(parts); i++ {
		if parts[i] == "" {
			break
		}
		next := stdpath.Join(cur, parts[i])
		if i == len(parts)-1 || i >= maxCollectionDepth {
			return next
		}
		item, err := db.GetVideoItemByPath(next)
		if err != nil || item == nil || item.VideoType != model.VideoTypeCollection {
			return next
		}
		cur = next
	}
	return cur
}
