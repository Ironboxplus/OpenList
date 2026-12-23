package rclonefs_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/rclonefs"
	"github.com/rclone/rclone/fs/object"
)

// Moving /a/x.txt to /b/y.txt when /b/x.txt already exists must NOT overwrite
// or collide with /b/x.txt.
func TestMoveWithinCrossDirRenameDoesNotCollideWithExistingName(t *testing.T) {
	ctx := noHookCtx(t)
	mount := "/move-collide"
	_ = mountLocal(t, mount)
	f, err := rclonefs.New(ctx, mount, mount)
	if err != nil {
		t.Fatal(err)
	}
	put := func(rel, body string) {
		t.Helper()
		_, err := f.Put(ctx, bytes.NewReader([]byte(body)), object.NewStaticObjectInfo(rel, time.Now(), int64(len(body)), true, nil, nil))
		if err != nil {
			t.Fatalf("put %s: %v", rel, err)
		}
	}
	put("a/x.txt", "from-a")
	put("b/x.txt", "keep-b")

	srcObj, err := f.NewObject(ctx, "a/x.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Move(ctx, srcObj, "b/y.txt"); err != nil {
		// Returning ErrorCantMove is acceptable (rclone falls back to copy+delete);
		// what is forbidden is clobbering b/x.txt.
		t.Logf("Move returned %v (fallback ok)", err)
	}
	bObj, err := f.NewObject(ctx, "b/x.txt")
	if err != nil {
		t.Fatalf("existing b/x.txt disappeared after moving a/x.txt -> b/y.txt: %v", err)
	}
	rc, err := bObj.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(rc)
	rc.Close()
	if buf.String() != "keep-b" {
		t.Fatalf("existing b/x.txt was overwritten: got %q, want %q", buf.String(), "keep-b")
	}
}
