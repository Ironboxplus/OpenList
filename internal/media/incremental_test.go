package media

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/testutil/fakedriver"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// incLibrary mounts an in-memory storage at mount with a video library at
// mount+"/lib" (path merge: the folders under it are its works, as a library
// marked from the file browser is) holding the works named.
func incLibrary(t *testing.T, mount string, works ...string) (*fakedriver.Driver, *model.MediaScanPath) {
	t.Helper()
	conf.Conf = conf.DefaultConfig(t.TempDir())
	g, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:media-inc-%d?mode=memory&cache=shared", time.Now().UnixNano())), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	db.Init(g)
	id, err := op.CreateStorage(context.Background(), model.Storage{Driver: fakedriver.DriverName, MountPath: mount, Addition: "{}", CacheExpiration: 30})
	if err != nil {
		t.Fatalf("create storage: %v", err)
	}
	t.Cleanup(func() { _ = op.DeleteStorageById(context.Background(), id) })
	s, err := op.GetStorageByMountPath(mount)
	if err != nil {
		t.Fatal(err)
	}
	d := s.(*fakedriver.Driver)
	d.AddDir("/lib")
	for _, w := range works {
		addWork(d, w)
	}
	sp := &model.MediaScanPath{MediaType: model.MediaTypeVideo, Name: "lib", Path: mount + "/lib", PathMerge: true}
	if err := db.CreateMediaScanPath(sp); err != nil {
		t.Fatal(err)
	}
	return d, sp
}

// addWork puts a film folder with its video into the library.
func addWork(d *fakedriver.Driver, name string) {
	d.AddDir("/lib/" + name)
	d.AddFile("/lib/"+name+"/"+name+".mkv", "x")
}

// waitScans waits until no scan of the video library runs, is queued, or
// waits to look again.
func waitScans(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if !GetProgress(model.MediaTypeVideo).Running && scanIdle(model.MediaTypeVideo) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the scans were not over after 20 s")
}

// missingWorks returns the paths that have no work in the library.
func missingWorks(t *testing.T, paths ...string) []string {
	t.Helper()
	var out []string
	for _, p := range paths {
		it, err := db.GetVideoItemByPath(p)
		if err != nil {
			t.Fatal(err)
		}
		if it == nil {
			out = append(out, p)
		}
	}
	return out
}

// A scan of a new folder adds its work and leaves the rest of the library
// alone. Removing what a scan did not produce is the full scan's: the full
// scan's entry aimed at the folder would prune A and B, which it did not produce.
func TestIncrementalScanAddsTheNewWorkAndRemovesNothing(t *testing.T) {
	d, sp := incLibrary(t, "/inc-add", "A (2001)", "B (2002)")
	ScanMediaPath(sp)
	waitScans(t)
	if m := missingWorks(t, "/inc-add/lib/A (2001)", "/inc-add/lib/B (2002)"); len(m) > 0 {
		t.Fatalf("the full scan did not produce %v", m)
	}

	addWork(d, "C (2003)")
	job, err := QueueScanOfPath("/inc-add/lib/C (2003)", ScanRequest{})
	if err != nil {
		t.Fatal(err)
	}
	waitScans(t)
	if m := missingWorks(t, "/inc-add/lib/A (2001)", "/inc-add/lib/B (2002)", "/inc-add/lib/C (2003)"); len(m) > 0 {
		t.Fatalf("not in the library after the scan of the new folder: %v", m)
	}
	j := ScanJob(job.ID)
	if j == nil || j.State != model.MediaScanJobDone || len(j.Items) != 1 || j.Items[0].Path != "/inc-add/lib/C (2003)" {
		t.Fatalf("job %+v, want done with the one new work", j)
	}
}

// A request that comes while a full scan runs waits for it and is then carried
// out; it is not answered "started" and dropped, as a second full scan is.
func TestIncrementalScanWaitsForARunningFullScan(t *testing.T) {
	d, sp := incLibrary(t, "/inc-wait", "A (2001)", "B (2002)")
	// the full scan is held in the listing of B, after it listed the library
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	d.OnList = func(p string) {
		if p == "/lib/B (2002)" {
			once.Do(func() { close(entered) })
			<-release
		}
	}
	ScanMediaPath(sp)
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		close(release)
		t.Fatal("the full scan never listed B")
	}
	if !GetProgress(model.MediaTypeVideo).Running {
		close(release)
		t.Fatal("the full scan is not running")
	}

	addWork(d, "C (2003)")
	_, err := QueueScanOfPath("/inc-wait/lib/C (2003)", ScanRequest{})
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	waitScans(t)
	if m := missingWorks(t, "/inc-wait/lib/A (2001)", "/inc-wait/lib/B (2002)", "/inc-wait/lib/C (2003)"); len(m) > 0 {
		t.Fatalf("not in the library once both scans were over: %v", m)
	}
}

// A scan of the library itself lists it once and reads only what is new there:
// the works already in the library cost no request (115 answers about one a
// second).
func TestIncrementalScanOfTheLibraryReadsOnlyWhatIsNew(t *testing.T) {
	d, sp := incLibrary(t, "/inc-root", "A (2001)", "B (2002)")
	ScanMediaPath(sp)
	waitScans(t)

	addWork(d, "D (2004)")
	d.ResetCounts()
	job, err := QueueScanOfPath("/inc-root/lib", ScanRequest{})
	if err != nil {
		t.Fatal(err)
	}
	waitScans(t)
	if m := missingWorks(t, "/inc-root/lib/A (2001)", "/inc-root/lib/B (2002)", "/inc-root/lib/D (2004)"); len(m) > 0 {
		t.Fatalf("not in the library after the scan: %v", m)
	}
	if n := d.ListCount("/lib"); n != 1 {
		t.Fatalf("the library was listed %d times, want 1", n)
	}
	for _, p := range append(append([]string{}, d.GetPaths...), d.ListPaths...) {
		if strings.HasPrefix(p, "/lib/A") || strings.HasPrefix(p, "/lib/B") {
			t.Fatalf("a work already in the library was read again: %s (gets %v, lists %v)", p, d.GetPaths, d.ListPaths)
		}
	}
	if j := ScanJob(job.ID); j == nil || len(j.Items) != 1 || j.Items[0].Path != "/inc-root/lib/D (2004)" {
		t.Fatalf("job %+v, want the one new work", j)
	}
}

// A download whose files are not in the listing yet (a cloud drive shows a
// finished offline download a little later) is looked at again, and the scan
// finds them then.
func TestDownloadScanLooksAgainUntilTheFilesAreThere(t *testing.T) {
	prev := downloadScanRetryDelay
	downloadScanRetryDelay = 300 * time.Millisecond
	defer func() { downloadScanRetryDelay = prev }()
	d, sp := incLibrary(t, "/inc-retry", "A (2001)")
	ScanMediaPath(sp)
	waitScans(t)

	job, err := QueueScanOfPath("/inc-retry/lib", ScanRequest{TaskID: "download-1", Retries: 3})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		j := ScanJob(job.ID)
		if j != nil && j.State == model.MediaScanJobWaiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %+v never waited to look again", j)
		}
		time.Sleep(5 * time.Millisecond)
	}
	addWork(d, "E (2005)")
	waitScans(t)
	j := ScanJob(job.ID)
	if j == nil || j.State != model.MediaScanJobDone || j.Attempt != 2 || len(j.Items) != 1 || j.Items[0].Path != "/inc-retry/lib/E (2005)" {
		t.Fatalf("job %+v, want done at the second look with the new work", j)
	}
	if byTask := ScanJobForTask("download-1"); byTask == nil || byTask.ID != job.ID {
		t.Fatalf("the download's job is %+v", byTask)
	}
}

// A folder that does not show up is looked at again as often as asked, and then
// the job fails with the storage's answer (it does not end as "nothing new").
// A path outside every library is refused at once.
func TestIncrementalScanOfAMissingWorkIsLookedAtAgainThenFails(t *testing.T) {
	prev := downloadScanRetryDelay
	downloadScanRetryDelay = 10 * time.Millisecond
	defer func() { downloadScanRetryDelay = prev }()
	_, sp := incLibrary(t, "/inc-gone", "A (2001)")
	ScanMediaPath(sp)
	waitScans(t)

	job, err := QueueScanOfPath("/inc-gone/lib/Z (2009)", ScanRequest{Retries: 2})
	if err != nil {
		t.Fatal(err)
	}
	waitScans(t)
	j := ScanJob(job.ID)
	if j == nil || j.State != model.MediaScanJobFailed || j.Attempt != 3 || j.Error == "" {
		t.Fatalf("job %+v, want failed after 3 looks", j)
	}
	if _, err := QueueScanOfPath("/inc-gone/elsewhere", ScanRequest{}); err != ErrNotInLibrary {
		t.Fatalf("a path outside the library: %v", err)
	}
}

// A scan of a folder inside a work (where a show's new episode landed) reads
// the work again, past the listings the last scan left in the cache.
func TestIncrementalScanInsideAWorkReadsItAgain(t *testing.T) {
	d, sp := incLibrary(t, "/inc-show")
	d.AddDir("/lib/Breaking Bad")
	d.AddFile("/lib/Breaking Bad/Breaking.Bad.S01E01.mkv", "x")
	d.AddFile("/lib/Breaking Bad/Breaking.Bad.S01E02.mkv", "x")
	ScanMediaPath(sp)
	waitScans(t)
	show, err := db.GetVideoItemByPath("/inc-show/lib/Breaking Bad")
	if err != nil || show == nil {
		t.Fatalf("the full scan did not produce the show: %v", err)
	}
	if eps, _ := db.ListMediaEpisodes(show.ID); len(eps) != 2 {
		t.Fatalf("the show has %d episodes, want 2 (kind %q)", len(eps), show.VideoType)
	}

	d.AddFile("/lib/Breaking Bad/Breaking.Bad.S01E03.mkv", "x")
	job, err := QueueScanOfPath("/inc-show/lib/Breaking Bad", ScanRequest{})
	if err != nil {
		t.Fatal(err)
	}
	waitScans(t)
	if eps, _ := db.ListMediaEpisodes(show.ID); len(eps) != 3 {
		t.Fatalf("the show has %d episodes after the scan, want 3", len(eps))
	}
	if j := ScanJob(job.ID); j == nil || len(j.Items) != 1 || j.Items[0].ID != show.ID {
		t.Fatalf("job %+v, want the show", j)
	}
}
