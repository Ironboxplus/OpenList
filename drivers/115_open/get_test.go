package _115_open

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

// driver.Get's only job after Fix 4 is "is this a folder, and if so what's
// its FileID/name". Files are rejected with errs.NotImplement so op.Get
// falls back to the list-based path — that response carries
// GetFilesResp_File.FS as int64 and is always correct. The 115
// "Get folder info" API (yuque rl8zrhe2nag21dfw) is folder-oriented and
// resp.Size is unreliable for file paths anyway.

func TestFolderInfoToObj_Folder(t *testing.T) {
	resp := &sdk.GetFolderInfoResp{
		FileID: "1234", FileName: "Movies", FileCategory: "0",
	}
	obj := folderInfoToObj(resp)
	if !obj.IsDir() {
		t.Fatalf("IsDir() = false, want true (FileCategory 0 = folder)")
	}
	if obj.GetID() != "1234" || obj.GetName() != "Movies" {
		t.Fatalf("obj = %+v, want id=1234 name=Movies", obj)
	}
}

func TestFromFolderInfo_FileReturnsNotImplement(t *testing.T) {
	// File path response: even with sha1/pickcode populated, fast-path
	// must defer to list — Size is not byte-accurate for files.
	resp := &sdk.GetFolderInfoResp{
		FileID: "3370024725891437210", FileName: "Django Unchained 2012.mkv",
		FileCategory: "1", Sha1: "17C6301550DE8E22D477EB9BA3901A99B9961494",
		PickCode: "cqghjg71avvncddhi", Size: "36767958354",
	}
	obj, err := fromFolderInfo(resp)
	if obj != nil {
		t.Fatalf("obj = %+v, want nil (files must defer to List)", obj)
	}
	if !errors.Is(err, errs.NotImplement) {
		t.Fatalf("err = %v, want errs.NotImplement (so op.Get falls through to list path)", err)
	}
}

// driver.Get maps "path not found" via isObjectNotFound to errs.NotImplement so
// op.Get can fall through to its cached list path instead of surfacing a raw SDK error. The SDK surfaces this
// two ways and both must be honored: ErrDataEmpty (GetFolderInfoByPath returns
// an empty array — the realistic case) and ErrObjectNotFound (upstream #2596's
// SDK not-found mapping, kept as a forward-compatible second arm). Any other
// error must NOT be swallowed.
func TestIsObjectNotFound(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"ErrDataEmpty (empty folder-info array)", sdk.ErrDataEmpty, true},
		{"ErrObjectNotFound (upstream #2596 mapping)", sdk.ErrObjectNotFound, true},
		{"wrapped ErrDataEmpty", fmt.Errorf("GetFolderInfoByPath: %w", sdk.ErrDataEmpty), true},
		{"wrapped ErrObjectNotFound", fmt.Errorf("GetFolderInfoByPath: %w", sdk.ErrObjectNotFound), true},
		{"unrelated error must propagate", errors.New("429 rate limited"), false},
		{"nil is not not-found", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isObjectNotFound(tt.err); got != tt.want {
				t.Fatalf("isObjectNotFound(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestFromFolderInfo_FolderReturnsObj(t *testing.T) {
	resp := &sdk.GetFolderInfoResp{
		FileID: "1234", FileName: "Movies", FileCategory: "0",
	}
	obj, err := fromFolderInfo(resp)
	if err != nil {
		t.Fatalf("unexpected err = %v", err)
	}
	if obj == nil || !obj.IsDir() || obj.GetID() != "1234" {
		t.Fatalf("obj = %+v, want non-nil folder with ID 1234", obj)
	}
}

// Deleting several files from a cold 115 folder whose file paths return
// ErrDataEmpty from GetFolderInfoByPath must populate op.Cache.dirCache on the
// first lookup and list the folder once, not once per file.
func TestOpen115OpRemoveMultipleFilesInColdDirListsOnce(t *testing.T) {
	var (
		mu        sync.Mutex
		listCalls atomic.Int32
		files     = []sdk.GetFilesResp_File{
			{Fid: "fid-0", Pid: "log-dir", Fn: "f0.gz", Fc: "1", FS: 100},
			{Fid: "fid-1", Pid: "log-dir", Fn: "f1.gz", Fc: "1", FS: 100},
			{Fid: "fid-2", Pid: "log-dir", Fn: "f2.gz", Fc: "1", FS: 100},
			{Fid: "fid-3", Pid: "log-dir", Fn: "f3.gz", Fc: "1", FS: 100},
			{Fid: "fid-4", Pid: "log-dir", Fn: "f4.gz", Fc: "1", FS: 100},
		}
	)
	d, _ := newTestOpen115(t, "trash", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/folder/get_info":
			switch r.FormValue("path") {
			case "/log":
				writeSDKSuccess(t, w, map[string]any{
					"file_id":       "log-dir",
					"file_name":     "log",
					"file_category": "0",
				})
			default:
				// 115 returns an empty array for file paths and missing paths.
				writeSDKSuccess(t, w, []any{})
			}
		case "/open/ufile/files":
			listCalls.Add(1)
			mu.Lock()
			snapshot := append([]sdk.GetFilesResp_File(nil), files...)
			mu.Unlock()
			writeSDKResponse(t, w, map[string]any{
				"state": true,
				"count": len(snapshot),
				"data":  snapshot,
			})
		case "/open/ufile/delete":
			ids := strings.Split(r.FormValue("file_ids"), ",")
			mu.Lock()
			files = slices.DeleteFunc(files, func(f sdk.GetFilesResp_File) bool {
				return slices.Contains(ids, f.Fid)
			})
			mu.Unlock()
			writeSDKSuccess(t, w, []string{})
		default:
			t.Fatalf("unexpected 115 API path: %s", r.URL.Path)
		}
	})
	d.PageSize = 200
	d.parentPath = ""
	d.Storage.ID = 9102
	d.Storage.MountPath = "/115-cold-rm-test"
	d.Storage.CacheExpiration = 30
	d.Storage.SetStatus(op.WORK)
	t.Cleanup(func() { op.Cache.DeleteDirectoryTree(d, "/") })

	ctx := context.WithValue(context.Background(), conf.SkipHookKey, struct{}{})
	for i := 0; i < 5; i++ {
		if err := op.Remove(ctx, d, fmt.Sprintf("/log/f%d.gz", i)); err != nil {
			t.Fatalf("op.Remove f%d.gz: %v", i, err)
		}
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("deleting 5 files in one cold folder listed the folder %d times, want 1", got)
	}
	if _, err := op.Get(ctx, d, "/log/f0.gz"); !errs.IsObjectNotFound(err) {
		t.Fatalf("op.Get removed file = %v, want ObjectNotFound", err)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("lookup of removed file in cached folder listed the folder %d times, want 1", got)
	}
	mu.Lock()
	left := len(files)
	mu.Unlock()
	if left != 0 {
		t.Fatalf("%d files still left on 115 after removing all 5", left)
	}
}

func TestOpen115GetFileSkipsFolderOnlyGetter(t *testing.T) {
	var (
		mu              sync.Mutex
		folderInfoPaths []string
		listCalls       atomic.Int32
	)
	d, _ := newTestOpen115(t, "trash", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/folder/get_info":
			p := r.FormValue("path")
			mu.Lock()
			folderInfoPaths = append(folderInfoPaths, p)
			mu.Unlock()
			if p == "/movies" {
				writeSDKSuccess(t, w, map[string]any{
					"file_id":       "movies-dir",
					"file_name":     "movies",
					"file_category": "0",
				})
				return
			}
			writeSDKSuccess(t, w, []any{})
		case "/open/ufile/files":
			listCalls.Add(1)
			writeSDKResponse(t, w, map[string]any{
				"state": true,
				"count": 1,
				"data": []sdk.GetFilesResp_File{
					{Fid: "fid-a", Pid: "movies-dir", Fn: "a.mkv", Fc: "1", FS: 1024},
				},
			})
		default:
			t.Fatalf("unexpected 115 API path: %s", r.URL.Path)
		}
	})
	d.PageSize = 200
	d.parentPath = ""
	d.Storage.ID = 9103
	d.Storage.MountPath = "/115-getfile-test"
	d.Storage.CacheExpiration = 30
	d.Storage.SetStatus(op.WORK)
	t.Cleanup(func() { op.Cache.DeleteDirectoryTree(d, "/") })

	ctx := context.WithValue(context.Background(), conf.SkipHookKey, struct{}{})
	if _, err := op.GetFile(ctx, d, "/movies/missing.mkv"); !errs.IsObjectNotFound(err) {
		t.Fatalf("op.GetFile(missing) = %v, want ObjectNotFound", err)
	}
	obj, err := op.GetFile(ctx, d, "/movies/a.mkv")
	if err != nil || obj.GetID() != "fid-a" {
		t.Fatalf("op.GetFile(a.mkv) = %+v, %v; want fid-a", obj, err)
	}
	// Second missing lookup in the now-cached folder must make zero remote calls.
	if _, err := op.GetFile(ctx, d, "/movies/other-missing.mkv"); !errs.IsObjectNotFound(err) {
		t.Fatalf("op.GetFile(other-missing) = %v, want ObjectNotFound", err)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("listCalls = %d, want 1", got)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range folderInfoPaths {
		if strings.HasSuffix(p, ".mkv") {
			t.Fatalf("op.GetFile called folder-only GetFolderInfoByPath on file path %q (all=%v)", p, folderInfoPaths)
		}
	}
}

func TestListMapsSDKObjectNotFound(t *testing.T) {
	d, _ := newTestOpen115(t, "trash", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/open/ufile/files" {
			t.Fatalf("unexpected 115 API path: %s", r.URL.Path)
		}
		writeSDKError(t, w, 430004, "not found")
	})
	d.PageSize = 200
	d.Storage.ID = 9104
	d.Storage.MountPath = "/115-list-notfound-test"
	d.Storage.SetStatus(op.WORK)

	ctx := context.WithValue(context.Background(), conf.SkipHookKey, struct{}{})
	_, err := op.ListIn(ctx, d, &Obj{Fid: "gone-cid", Fn: "gone", Fc: "0"}, "/gone", model.ListArgs{Refresh: true})
	if !errs.IsObjectNotFound(err) {
		t.Fatalf("op.ListIn error = %v, want errs.IsObjectNotFound == true", err)
	}
	if !errors.Is(err, sdk.ErrObjectNotFound) {
		t.Fatalf("op.ListIn error = %v, want errors.Is(err, sdk.ErrObjectNotFound) == true", err)
	}
}
