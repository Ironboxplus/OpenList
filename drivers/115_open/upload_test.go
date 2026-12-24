package _115_open

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

func TestUploadPreHashedStatus1CallsUploadInitOnce(t *testing.T) {
	var initCalls atomic.Int32
	var tokenCalls atomic.Int32
	d, _ := newTestOpen115(t, "trash", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/upload/init":
			initCalls.Add(1)
			writeSDKSuccess(t, w, map[string]any{
				"status":    1,
				"pick_code": "pc-1",
				"bucket":    "bkt",
				"object":    "obj",
			})
		case "/open/upload/get_token":
			tokenCalls.Add(1)
			// Stop before actual OSS transfer; we only verify UploadInit was not repeated.
			writeSDKResponse(t, w, map[string]any{"state": false, "code": 500, "message": "stop-after-init"})
		default:
			t.Fatalf("unexpected 115 API path: %s", r.URL.Path)
		}
	})
	sha := "da39a3ee5e6b4b0d3255bfef95601890afd80709"
	s := &mockFileStreamer{
		name: "prehashed.bin",
		size: 100,
		hashInfo: utils.NewHashInfoByMap(map[*utils.HashType]string{
			utils.SHA1:      sha,
			utils.SHA1_128K: sha,
		}),
		data: make([]byte, 100),
	}
	dstDir := &model.Object{ID: "0", Name: "root", IsFolder: true}
	if err := d.Put(context.Background(), dstDir, s, func(float64) {}); err == nil {
		t.Fatal("expected error from stop-after-init mock")
	}
	if got := initCalls.Load(); got != 1 {
		t.Fatalf("/open/upload/init called %d times for pre-hashed status=1 upload, want 1", got)
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("/open/upload/get_token called %d times, want 1", got)
	}
}

func TestIsPartAlreadyExistError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"generic error", errStr("some random error"), false},
		{"timeout", errStr("net/http: timeout awaiting response headers"), false},
		{"part already exist", errStr(`oss: service returned error: StatusCode=409, ErrorCode=PartAlreadyExist, ErrorMessage="For sequential multipart upload, you can't overwrite uploaded parts."`), true},
		{"partial match", errStr("PartAlreadyExist"), true},
		{"case sensitive", errStr("partalreadyexist"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isPartAlreadyExistError(tt.err); got != tt.want {
				t.Errorf("isPartAlreadyExistError() = %v, want %v", got, tt.want)
			}
		})
	}
}

type errStr string

func (e errStr) Error() string { return string(e) }
