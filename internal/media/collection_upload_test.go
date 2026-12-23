package media

import (
	"context"
	"fmt"
	stdpath "path"
	"sync"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"strings"
)

// nonGetterMemDriver mimics cloud drivers (Quark, Baidu, Aliyun, OneDrive) that
// cache directory listings and do NOT implement driver.Getter.
type nonGetterMemDriver struct {
	model.Storage
	addition struct{}
	mu       sync.Mutex
	children map[string][]model.Obj
}

func (d *nonGetterMemDriver) Config() driver.Config {
	return driver.Config{Name: "NonGetterMem", LocalSort: true, DefaultRoot: "/"}
}
func (d *nonGetterMemDriver) GetAddition() driver.Additional { return &d.addition }
func (d *nonGetterMemDriver) Init(context.Context) error     { return nil }
func (d *nonGetterMemDriver) Drop(context.Context) error     { return nil }
func (d *nonGetterMemDriver) GetRootId() string              { return "/" }
func (d *nonGetterMemDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	return nil, errs.NotSupport
}
func (d *nonGetterMemDriver) List(_ context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p := dir.GetID()
	src := d.children[p]
	out := make([]model.Obj, len(src))
	copy(out, src)
	return out, nil
}
func (d *nonGetterMemDriver) add(parent, name string, isDir bool, size int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.children == nil {
		d.children = map[string][]model.Obj{}
	}
	id := stdpath.Join(parent, name)
	for _, existing := range d.children[parent] {
		if existing.GetName() == name {
			return
		}
	}
	d.children[parent] = append(d.children[parent], &model.Object{
		ID: id, Name: name, IsFolder: isDir, Size: size, Modified: time.Now(),
	})
}

var nonGetterOnce sync.Once

// On a non-Getter cached driver (like Quark/Aliyun/Baidu/OneDrive) whose library
// root listing is warm in dirCache, an incremental scan targeting a newly added
// collection folder must still find and index the collection and its works.
func TestIncrementalScanFindsNewCollectionOnNonGetterDriverWithWarmCache(t *testing.T) {
	nonGetterOnce.Do(func() {
		op.RegisterDriver(func() driver.Driver { return &nonGetterMemDriver{} })
	})
	conf.Conf = conf.DefaultConfig(t.TempDir())
	g, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:media-col-ng-%d?mode=memory&cache=shared", time.Now().UnixNano())), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	db.Init(g)
	mount := "/ng-media"
	id, err := op.CreateStorage(context.Background(), model.Storage{
		Driver: "NonGetterMem", MountPath: mount, Addition: "{}", CacheExpiration: 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = op.DeleteStorageById(context.Background(), id) })
	s, err := op.GetStorageByMountPath(mount)
	if err != nil {
		t.Fatal(err)
	}
	d := s.(*nonGetterMemDriver)
	d.add("/", "lib", true, 0)
	d.add("/lib", "OldMovie (2020)", true, 0)
	d.add("/lib/OldMovie (2020)", "old.mkv", false, 10<<20)

	sp := &model.MediaScanPath{MediaType: model.MediaTypeVideo, Name: "lib", Path: mount + "/lib", PathMerge: true}
	if err := db.CreateMediaScanPath(sp); err != nil {
		t.Fatal(err)
	}
	// Warm dirCache["/ng-media/lib"] with initial full scan.
	ScanMediaPath(sp)
	waitScans(t)

	// Externally upload a brand-new collection folder under /lib.
	d.add("/lib", "诺兰合集", true, 0)
	d.add("/lib/诺兰合集", "盗梦空间 (2010)", true, 0)
	d.add("/lib/诺兰合集/盗梦空间 (2010)", "inception.mkv", false, 20<<20)
	d.add("/lib/诺兰合集", "星际穿越 (2014)", true, 0)
	d.add("/lib/诺兰合集/星际穿越 (2014)", "interstellar.mkv", false, 20<<20)

	job, err := QueueScanOfPath(mount+"/lib/诺兰合集", ScanRequest{})
	if err != nil {
		t.Fatal(err)
	}
	waitScans(t)
	j := ScanJob(job.ID)
	if j == nil || j.State != model.MediaScanJobDone {
		t.Fatalf("incremental scan of new collection failed: %+v", j)
	}
	col, err := db.GetVideoItemByPath(mount + "/lib/诺兰合集")
	if err != nil || col == nil || col.VideoType != model.VideoTypeCollection || col.Hidden {
		t.Fatalf("collection row = %+v (err=%v), want visible collection", col, err)
	}
	if m := missingWorks(t, mount+"/lib/诺兰合集/盗梦空间 (2010)", mount+"/lib/诺兰合集/星际穿越 (2014)"); len(m) > 0 {
		t.Fatalf("collection member works missing: %v", m)
	}
}

// A collection folder that was scanned early while empty/non-video (stored as
// ignore/Hidden) must be re-examined and upgraded to a visible collection when
// the library root is incrementally scanned after its works finish uploading.
func TestIncrementalScanRootRescansPreviouslyIgnoredFolder(t *testing.T) {
	d, sp := incLibrary(t, "/inc-ignore-col", "Existing (2020)")
	d.AddDir("/lib/新合集")
	d.AddFile("/lib/新合集/readme.txt", "uploading")
	ScanMediaPath(sp)
	waitScans(t)

	early, err := db.GetVideoItemByPath("/inc-ignore-col/lib/新合集")
	if err != nil || early == nil || early.VideoType != model.VideoTypeIgnore || !early.Hidden {
		t.Fatalf("expected early non-video folder to be saved as hidden ignore, got %+v (err=%v)", early, err)
	}

	// Now the two movies inside the collection finish uploading.
	d.AddDir("/lib/新合集/电影A (2021)")
	d.AddFile("/lib/新合集/电影A (2021)/a.mkv", "video-a")
	d.AddDir("/lib/新合集/电影B (2022)")
	d.AddFile("/lib/新合集/电影B (2022)/b.mkv", "video-b")

	job, err := QueueScanOfPath("/inc-ignore-col/lib", ScanRequest{})
	if err != nil {
		t.Fatal(err)
	}
	waitScans(t)
	j := ScanJob(job.ID)
	if j == nil || j.State != model.MediaScanJobDone {
		t.Fatalf("root incremental scan failed: %+v", j)
	}
	col, err := db.GetVideoItemByPath("/inc-ignore-col/lib/新合集")
	if err != nil || col == nil || col.VideoType != model.VideoTypeCollection || col.Hidden {
		t.Fatalf("collection after root rescan = %+v (err=%v), want visible collection", col, err)
	}
	if m := missingWorks(t, "/inc-ignore-col/lib/新合集/电影A (2021)", "/inc-ignore-col/lib/新合集/电影B (2022)"); len(m) > 0 {
		t.Fatalf("collection members missing after upgrade: %v", m)
	}
}

// Uploading a brand-new collection folder via op.Put (Web/WebDAV/Multipart/rclone
// upload — NOT offline download) must automatically schedule a debounced
// incremental scan so the collection and its works appear in TopLevel media list.
func TestUploadNewCollectionAutoScansAndAppearsTopLevel(t *testing.T) {
	prevDebounce := WriteScanDebounce
	WriteScanDebounce = 30 * time.Millisecond
	defer func() { WriteScanDebounce = prevDebounce }()

	d, sp := incLibrary(t, "/inc-put-col", "Existing (2020)")
	op.Cache.SetSetting(conf.MediaEnabled, &model.SettingItem{Key: conf.MediaEnabled, Value: "true"})
	if err := db.SaveMediaConfig(&model.MediaConfig{MediaType: model.MediaTypeVideo, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	op.RegisterWritePathHook(NotifyWrittenPath)

	ScanMediaPath(sp)
	waitScans(t)

	ctx := context.Background()
	putVideo := func(dir, name string) {
		t.Helper()
		f := &stream.FileStream{
			Obj:    &model.Object{Name: name, Size: 10, Modified: time.Now()},
			Reader: strings.NewReader("0123456789"),
		}
		if err := op.Put(ctx, d, dir, f, nil); err != nil {
			t.Fatalf("op.Put(%s/%s): %v", dir, name, err)
		}
	}
	putVideo("/lib/上传合集/影片一 (2023)", "movie1.mkv")
	putVideo("/lib/上传合集/影片二 (2024)", "movie2.mkv")

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		col, _ := db.GetVideoItemByPath("/inc-put-col/lib/上传合集")
		if col != nil && col.VideoType == model.VideoTypeCollection && !col.Hidden {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	waitScans(t)

	col, err := db.GetVideoItemByPath("/inc-put-col/lib/上传合集")
	if err != nil || col == nil || col.VideoType != model.VideoTypeCollection || col.Hidden {
		t.Fatalf("uploaded collection not indexed as visible collection: %+v (err=%v)", col, err)
	}
	if m := missingWorks(t, "/inc-put-col/lib/上传合集/影片一 (2023)", "/inc-put-col/lib/上传合集/影片二 (2024)"); len(m) > 0 {
		t.Fatalf("uploaded collection children missing: %v", m)
	}
	f := false
	items, _, err := db.ListMediaItems(db.MediaItemQuery{
		MediaType: model.MediaTypeVideo, Hidden: &f, TopLevel: true, Page: 1, PageSize: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	foundCol := false
	for _, it := range items {
		if it.ID == col.ID {
			foundCol = true
		}
	}
	if !foundCol {
		t.Fatalf("newly uploaded collection %q missing from TopLevel media list", col.FileName)
	}
}

func TestWriteScanTargetNestedCollectionAndExistingShow(t *testing.T) {
	_, sp := incLibrary(t, "/inc-target", "Existing (2020)")

	mustSave := func(it *model.MediaItem) {
		t.Helper()
		if err := db.CreateOrUpdateMediaItem(it); err != nil {
			t.Fatalf("CreateOrUpdateMediaItem(%s/%s): %v", it.FolderPath, it.FileName, err)
		}
	}
	mustSave(&model.MediaItem{FolderPath: "/inc-target/lib", FileName: "Col1", MediaType: model.MediaTypeVideo, VideoType: model.VideoTypeCollection})
	// Non-collection first child inside Col1 would have misled the old GetMediaItemByFolderPath lookup.
	mustSave(&model.MediaItem{FolderPath: "/inc-target/lib/Col1", FileName: "FirstMovie", MediaType: model.MediaTypeVideo, VideoType: model.VideoTypeMovie})
	mustSave(&model.MediaItem{FolderPath: "/inc-target/lib/Col1", FileName: "ShowA", MediaType: model.MediaTypeVideo, VideoType: model.VideoTypeTV})
	mustSave(&model.MediaItem{FolderPath: "/inc-target/lib/Col1", FileName: "Col2", MediaType: model.MediaTypeVideo, VideoType: model.VideoTypeCollection})
	mustSave(&model.MediaItem{FolderPath: "/inc-target/lib/Col1/Col2", FileName: "Col3", MediaType: model.MediaTypeVideo, VideoType: model.VideoTypeCollection})

	cases := []struct {
		in   string
		want string
	}{
		{"/inc-target/lib/Col1/ShowA/E05.mkv", "/inc-target/lib/Col1/ShowA"},
		{"/inc-target/lib/Col1/Col2/NewMovie/m.mkv", "/inc-target/lib/Col1/Col2/NewMovie"},
		{"/inc-target/lib/Col1/Col2/Col3/DeepShow/E01.mkv", "/inc-target/lib/Col1/Col2/Col3/DeepShow"},
		{"/inc-target/lib/BrandNewCol/M1/a.mkv", "/inc-target/lib/BrandNewCol"},
	}
	for _, tc := range cases {
		if got := writeScanTarget(sp, tc.in); got != tc.want {
			t.Errorf("writeScanTarget(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCreateOrUpdateMediaItemPreservesHiddenWhenKeptScraped(t *testing.T) {
	incLibrary(t, "/inc-keep-hidden", "Existing (2020)")
	if err := db.CreateOrUpdateMediaItem(&model.MediaItem{
		FolderPath: "/inc-keep-hidden/lib",
		FileName:   "LockedMovie",
		MediaType:  model.MediaTypeVideo,
		VideoType:  model.VideoTypeMovie,
		Locked:     true,
		Hidden:     false,
	}); err != nil {
		t.Fatalf("seed locked item: %v", err)
	}
	if err := db.CreateOrUpdateMediaItem(&model.MediaItem{
		FolderPath: "/inc-keep-hidden/lib",
		FileName:   "LockedMovie",
		MediaType:  model.MediaTypeVideo,
		VideoType:  model.VideoTypeIgnore,
		Hidden:     true,
	}); err != nil {
		t.Fatalf("rescan locked item: %v", err)
	}
	got, err := db.GetVideoItemByPath("/inc-keep-hidden/lib/LockedMovie")
	if err != nil || got == nil {
		t.Fatalf("GetVideoItemByPath: got=%+v err=%v", got, err)
	}
	if got.VideoType != model.VideoTypeMovie || got.Hidden {
		t.Fatalf("locked item corrupted after rescan: video_type=%s hidden=%v", got.VideoType, got.Hidden)
	}
}
