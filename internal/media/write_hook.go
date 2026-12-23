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

type writeDebouncer struct {
	mu     sync.Mutex
	timers map[string]*time.Timer
}

var videoWriteDebouncer = &writeDebouncer{timers: map[string]*time.Timer{}}

func (d *writeDebouncer) schedule(target string) {
	delay := WriteScanDebounce
	d.mu.Lock()
	if t, ok := d.timers[target]; ok {
		t.Reset(delay)
		d.mu.Unlock()
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		d.mu.Lock()
		if d.timers[target] == timer {
			delete(d.timers, target)
		}
		d.mu.Unlock()
		if _, err := QueueScanOfPath(target, ScanRequest{Retries: 1}); err != nil {
			log.Debugf("media write-triggered scan [%s]: %v", target, err)
		}
	})
	d.timers[target] = timer
	d.mu.Unlock()
}

// NotifyWrittenPath is registered as an op.WritePathHook so any upload, copy,
// move, rename, WebDAV or multipart write into a video media library queues a
// debounced incremental scan of the affected top-level work or collection.
func NotifyWrittenPath(vfsPath string) {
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
	first, _, _ := strings.Cut(rel, "/")
	if first == "" {
		return root
	}
	return stdpath.Join(root, first)
}
