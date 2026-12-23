package stream

import (
	"bytes"
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

// Reconnecting on mid-stream EOF under a 1-slot FileGate must close the old
// gated body before acquiring a new slot, avoiding a self-deadlock.
func TestSelfHealingReconnectUnderSingleFileGateSlotDoesNotDeadlock(t *testing.T) {
	data := []byte("0123456789abcdefghij")
	gate := (&FileGate{}).ConnGate("single-slot-key", func() int { return 1 })
	var calls atomic.Int32

	makeLink := func() *model.Link {
		attempt := calls.Add(1)
		return &model.Link{
			Gate: gate,
			RangeReader: RangeReaderFunc(func(_ context.Context, r http_range.Range) (io.ReadCloser, error) {
				slice := sliceForRange(data, r)
				if attempt == 1 {
					return newFlakyReadCloser(slice, 5, io.ErrUnexpectedEOF), nil
				}
				return io.NopCloser(bytes.NewReader(slice)), nil
			}),
		}
	}

	link := makeLink()
	link.Refresher = func(_ context.Context) (*model.Link, model.Obj, error) {
		return makeLink(), nil, nil
	}

	rr, err := GetRangeReaderFromLink(int64(len(data)), link)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	rc, err := rr.RangeRead(ctx, http_range.Range{Start: 0, Length: int64(len(data))})
	if err != nil {
		t.Fatalf("RangeRead: %v", err)
	}
	defer rc.Close()

	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll under 1-slot FileGate failed (deadlock/timeout): %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("got %q, want %q", got, data)
	}
}
