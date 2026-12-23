package net

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

func TestRequestHttpRedactsQueryAndBoundsErrorBody(t *testing.T) {
	prevConf := conf.Conf
	if conf.Conf == nil {
		conf.Conf = &conf.Config{}
	}
	// Use a direct client without http.ProxyFromEnvironment so we don't trigger
	// stdlib's global envProxyOnce before proxy-env tests in this package run.
	prevClient := httpClient
	once.Do(func() {})
	httpClient = &http.Client{Transport: &http.Transport{}}
	t.Cleanup(func() {
		httpClient = prevClient
		conf.Conf = prevConf
	})
	bigBody := strings.Repeat("E", 32*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, bigBody)
	}))
	defer srv.Close()

	_, err := RequestHttp(context.Background(), http.MethodGet, nil, srv.URL+"/file.mkv?sign=SECRET123&k=TOPSECRET")
	if err == nil {
		t.Fatal("expected error for 403 upstream response")
	}
	if strings.Contains(err.Error(), "SECRET123") || strings.Contains(err.Error(), "TOPSECRET") {
		t.Fatalf("RequestHttp error leaked signed URL query params: %s", err.Error())
	}
	if len(err.Error()) > 6000 {
		t.Fatalf("RequestHttp error body unbounded: len=%d, want <= 6000", len(err.Error()))
	}
}

type rrFunc func(context.Context, http_range.Range) (io.ReadCloser, error)

func (f rrFunc) RangeRead(ctx context.Context, r http_range.Range) (io.ReadCloser, error) {
	return f(ctx, r)
}

func TestServeHTTPDoesNotLeakUpstreamError(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/d/movie.mkv", nil)
	rr := rrFunc(func(_ context.Context, _ http_range.Range) (io.ReadCloser, error) {
		return nil, fmt.Errorf("http request [https://cdn.example/f?sign=SECRET_URL] failure,status: %w", HttpStatusCodeError(http.StatusForbidden))
	})
	_ = ServeHTTP(rec, req, "movie.mkv", time.Now(), 100, rr)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "SECRET_URL") {
		t.Fatalf("ServeHTTP leaked upstream error/URL to client: %q", rec.Body.String())
	}
}

func TestDownloaderRetriesTransientNetworkError(t *testing.T) {
	data := bytes.Repeat([]byte("A"), 64*1024)
	var calls atomic.Int32
	down := NewDownloader(func(d *Downloader) {
		d.Concurrency = 1
		d.PartSize = 32 * 1024
		d.PartBodyMaxRetries = 2
		d.HttpClient = func(_ context.Context, p *HttpRequestParams) (*http.Response, error) {
			if calls.Add(1) == 1 {
				return nil, io.ErrUnexpectedEOF
			}
			start := p.Range.Start
			end := start + p.Range.Length
			if end > int64(len(data)) {
				end = int64(len(data))
			}
			h := http.Header{}
			h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, len(data)))
			return &http.Response{
				StatusCode:    http.StatusPartialContent,
				ContentLength: end - start,
				Header:        h,
				Body:          io.NopCloser(bytes.NewReader(data[start:end])),
			}, nil
		}
	})
	rc, err := down.Download(context.Background(), &HttpRequestParams{
		URL:   "https://example.invalid/file.bin",
		Size:  int64(len(data)),
		Range: http_range.Range{Start: 0, Length: int64(len(data))},
	})
	if err != nil {
		t.Fatalf("Download setup failed: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("Download failed on first transient network error instead of retrying: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("downloaded %d bytes, want %d", len(got), len(data))
	}
	if calls.Load() < 2 {
		t.Fatalf("expected retry after transient EOF, calls=%d", calls.Load())
	}
}
