package _115_open

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

// An ephemeral probe driver (ID == 0) must never spend the single-use
// refresh_token even when RefreshAllowed(mount) is true.
func TestOpen115ZeroIDProbeDisallowsRefresh(t *testing.T) {
	var refreshCalls atomic.Int32
	d, _ := newTestOpen115(t, "trash", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/open/refreshToken" {
			refreshCalls.Add(1)
			writeSDKSuccess(t, w, map[string]any{"access_token": "new-a", "refresh_token": "new-r", "expires_in": 7200})
			return
		}
		writeSDKError(t, w, 40140125, "access token invalid")
	})
	d.Storage = model.Storage{ID: 0, MountPath: "/probe-zero-id", Driver: "115 Open"}
	d.Addition.AccessToken = "old-a"
	d.Addition.RefreshToken = "old-r"

	prev := op.SetRefreshPolicy(func(string) bool { return true })
	defer op.SetRefreshPolicy(prev)

	_ = d.Init(context.Background())
	if got := refreshCalls.Load(); got != 0 {
		t.Fatalf("ephemeral ID=0 probe called refreshToken %d times, want 0", got)
	}
}

// Rename must return a new Obj copy rather than mutating the caller's cached *Obj in place.
func TestOpen115RenameDoesNotMutateInputObj(t *testing.T) {
	d, _ := newTestOpen115(t, "trash", func(w http.ResponseWriter, r *http.Request) {
		writeSDKSuccess(t, w, map[string]any{})
	})
	orig := &Obj{Fid: "file-1", Pid: "dir-1", Fn: "old.txt", Fc: "1"}
	got, err := d.Rename(context.Background(), orig, "new.txt")
	if err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if orig.Fn != "old.txt" {
		t.Fatalf("Rename mutated input Obj.Fn in place to %q, want %q", orig.Fn, "old.txt")
	}
	if got == nil || got.GetName() != "new.txt" {
		t.Fatalf("Rename returned %+v, want name=new.txt", got)
	}
}
