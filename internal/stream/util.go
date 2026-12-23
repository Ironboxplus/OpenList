package stream

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	hcache "github.com/OpenListTeam/OpenList/v4/internal/hybrid_cache"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/OpenListTeam/OpenList/v4/pkg/buffer"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	log "github.com/sirupsen/logrus"
)

const (
	// 链接刷新相关常量
	MAX_LINK_REFRESH_COUNT = 50 // 下载链接最大刷新次数（支持长时间传输）

	// RangeRead 重试相关常量
	MAX_RANGE_READ_RETRY_COUNT = 5 // RangeRead 最大重试次数（从3增加到5）
)

type RangeReaderFunc func(ctx context.Context, httpRange http_range.Range) (io.ReadCloser, error)

func (f RangeReaderFunc) RangeRead(ctx context.Context, httpRange http_range.Range) (io.ReadCloser, error) {
	return f(ctx, httpRange)
}

// IsLinkExpiredError checks if the error indicates an expired download link
func IsLinkExpiredError(err error) bool {
	if err == nil {
		return false
	}

	// Don't treat context cancellation as link expiration
	// This happens when user pauses/seeks video or cancels download
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	errStr := strings.ToLower(err.Error())

	// Common expired link error keywords
	expiredKeywords := []string{
		"expired", "invalid signature", "token expired",
		"access denied", "forbidden", "unauthorized",
		"link has expired", "url expired", "request has expired",
		"signature expired", "accessdenied", "invalidtoken",
	}
	for _, keyword := range expiredKeywords {
		if strings.Contains(errStr, keyword) {
			return true
		}
	}

	// Check for HTTP status codes that typically indicate expired links
	if statusErr, ok := errs.UnwrapOrSelf(err).(net.HttpStatusCodeError); ok {
		code := int(statusErr)
		// All 4xx client errors may indicate expired/invalid links
		// 400 Bad Request, 401 Unauthorized, 403 Forbidden, 404 Not Found, 410 Gone, etc.
		if code >= 400 && code < 500 {
			return true
		}
	}

	return false
}

// RefreshableRangeReader wraps a RangeReader with link refresh capability
type RefreshableRangeReader struct {
	link         *model.Link
	size         int64
	innerReader  model.RangeReaderIF
	mu           sync.Mutex
	refreshCount int // track refresh count to avoid infinite loops
}

// NewRefreshableRangeReader creates a new RefreshableRangeReader
func NewRefreshableRangeReader(link *model.Link, size int64) *RefreshableRangeReader {
	return &RefreshableRangeReader{
		link: link,
		size: size,
	}
}

func (r *RefreshableRangeReader) getInnerReader() (model.RangeReaderIF, error) {
	if r.innerReader != nil {
		return r.innerReader, nil
	}

	// Create inner reader without Refresher to avoid recursion (Clone does not carry it over)
	linkCopy := r.link.Clone()

	reader, err := GetRangeReaderFromLink(r.size, linkCopy)
	if err != nil {
		return nil, err
	}
	r.innerReader = reader
	return reader, nil
}

// RangeRead obtains a reader reference under lock, then issues the range
// request outside the lock. The local copy of `reader` remains valid even
// if a concurrent refresh nils r.innerReader and replaces r.link, because
// doRefreshLocked only clears the pointer — it does not close or invalidate
// the old reader object. Each reader is an independent RangeReaderFunc
// (closure over a URL), so stale readers simply use the old URL; if it has
// expired, selfHealingReadCloser handles the retry transparently.
func (r *RefreshableRangeReader) RangeRead(ctx context.Context, httpRange http_range.Range) (io.ReadCloser, error) {
	r.mu.Lock()
	reader, err := r.getInnerReader()
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}

	rc, err := reader.RangeRead(ctx, httpRange)
	if err != nil {
		// Check if we should try to refresh on initial connection error
		if IsLinkExpiredError(err) && r.link.Refresher != nil {
			rc, err = r.refreshAndRetry(ctx, httpRange)
		}
		if err != nil {
			return nil, err
		}
	}

	// Wrap the ReadCloser with self-healing capability to detect 0-byte reads
	// This handles cases where cloud providers return 200 OK but empty body for expired links
	return &selfHealingReadCloser{
		ReadCloser: rc,
		refresher:  r,
		ctx:        ctx,
		httpRange:  httpRange,
		firstRead:  false,
		closed:     false,
	}, nil
}

func (r *RefreshableRangeReader) refreshAndRetry(ctx context.Context, httpRange http_range.Range) (io.ReadCloser, error) {
	r.mu.Lock()
	if err := r.doRefreshLocked(ctx); err != nil {
		r.mu.Unlock()
		return nil, err
	}

	reader, err := r.getInnerReader()
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return reader.RangeRead(ctx, httpRange)
}

// doRefreshLocked 执行实际的刷新逻辑（需要持有锁）
func (r *RefreshableRangeReader) doRefreshLocked(ctx context.Context) error {
	if r.refreshCount >= MAX_LINK_REFRESH_COUNT {
		return fmt.Errorf("max refresh attempts (%d) reached", MAX_LINK_REFRESH_COUNT)
	}

	log.Infof("Link expired, attempting to refresh...")
	// Use independent context for refresh to prevent cancellation from affecting link refresh
	refreshCtx := context.WithoutCancel(ctx)
	newLink, _, refreshErr := r.link.Refresher(refreshCtx)
	if refreshErr != nil {
		return fmt.Errorf("failed to refresh link: %w", refreshErr)
	}

	newLink.Refresher = r.link.Refresher
	newLink.Gate = r.link.Gate
	r.link = newLink
	r.innerReader = nil
	r.refreshCount++

	log.Infof("Link refreshed successfully")
	return nil
}

// selfHealingReadCloser wraps an io.ReadCloser and automatically refreshes the link
// if the upstream reader dies before the requested range is fully delivered.
type selfHealingReadCloser struct {
	io.ReadCloser
	refresher *RefreshableRangeReader
	ctx       context.Context
	httpRange http_range.Range
	firstRead bool
	bytesRead int64
	closed    bool
	mu        sync.Mutex
}

func (s *selfHealingReadCloser) Read(p []byte) (n int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.ReadCloser == nil {
		return 0, errors.New("read from closed reader")
	}

	n, err = s.ReadCloser.Read(p)
	s.bytesRead += int64(n)
	wasFirstRead := !s.firstRead
	s.firstRead = true

	// Detect 0-byte read on first attempt (indicates link may be expired but returned 200 OK)
	if s.shouldReconnectAfterRead(wasFirstRead, n, err) {
		if reconnectErr := s.reconnectFromCurrentOffsetLocked(); reconnectErr != nil {
			log.Errorf("Failed to refresh link after interrupted read: %v", reconnectErr)
			return n, err
		}

		if n > 0 {
			return n, nil
		}

		n, err = s.ReadCloser.Read(p)
		s.bytesRead += int64(n)
		return n, err
	}

	return n, err
}

func (s *selfHealingReadCloser) shouldReconnectAfterRead(wasFirstRead bool, n int, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if s.remainingBytes() <= 0 {
		return false
	}

	// The downloader gives up on an expired link (403 and the like) and the
	// reader sees that error mid-stream: refresh and go on from here.
	if IsLinkExpiredError(err) {
		log.Warnf("Detected expired link after %d bytes (%v), attempting to refresh link...", s.bytesRead, err)
		return true
	}

	if wasFirstRead && n == 0 && (err == io.EOF || err == io.ErrUnexpectedEOF) {
		log.Warnf("Detected 0-byte read on first attempt, attempting to refresh link...")
		return true
	}

	if errors.Is(err, io.ErrUnexpectedEOF) {
		log.Warnf("Detected interrupted read after %d bytes, attempting to refresh link...", s.bytesRead)
		return true
	}

	errStr := strings.ToLower(err.Error())
	if strings.Contains(errStr, "connection reset by peer") {
		log.Warnf("Detected upstream connection reset after %d bytes, attempting to refresh link...", s.bytesRead)
		return true
	}

	return false
}

func (s *selfHealingReadCloser) reconnectFromCurrentOffsetLocked() error {
	nextRange := s.httpRange
	nextRange.Start += s.bytesRead
	if nextRange.Length >= 0 {
		nextRange.Length -= s.bytesRead
	}

	// Release the old reader (and any FileGate connection slot it holds) BEFORE
	// opening the replacement stream so a 1-slot FileGate cannot self-deadlock.
	if s.ReadCloser != nil {
		_ = s.ReadCloser.Close()
		s.ReadCloser = nil
	}

	s.refresher.mu.Lock()
	refreshErr := s.refresher.doRefreshLocked(s.ctx)
	if refreshErr != nil {
		s.refresher.mu.Unlock()
		return refreshErr
	}

	reader, getErr := s.refresher.getInnerReader()
	s.refresher.mu.Unlock()
	if getErr != nil {
		return getErr
	}

	newRc, rangeErr := reader.RangeRead(s.ctx, nextRange)
	if rangeErr != nil {
		return rangeErr
	}

	s.ReadCloser = newRc
	log.Infof("Successfully refreshed link and reconnected from offset %d", nextRange.Start)
	return nil
}

func (s *selfHealingReadCloser) remainingBytes() int64 {
	length := s.httpRange.Length
	if length < 0 || s.httpRange.Start+length > s.refresher.size {
		length = s.refresher.size - s.httpRange.Start
	}
	remaining := length - s.bytesRead
	if remaining < 0 {
		return 0
	}
	return remaining
}

func (s *selfHealingReadCloser) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true
	if s.ReadCloser == nil {
		return nil
	}
	rc := s.ReadCloser
	s.ReadCloser = nil
	return rc.Close()
}

func GetRangeReaderFromLink(size int64, link *model.Link) (model.RangeReaderIF, error) {
	// If link has a Refresher, wrap with RefreshableRangeReader for automatic refresh on expiry
	if link.Refresher != nil {
		return NewRefreshableRangeReader(link, size), nil
	}

	if link.RangeReader != nil {
		if link.Concurrency < 1 && link.PartSize < 1 {
			return gateRangeReader(link.Gate, link.RangeReader), nil
		}
		down := net.NewDownloader(func(d *net.Downloader) {
			d.Concurrency = link.Concurrency
			d.PartSize = link.PartSize
			d.HttpClient = gateHttpClient(link.Gate, net.GetRangeReaderHttpRequestFunc(link.RangeReader))
		})
		rangeReader := func(ctx context.Context, httpRange http_range.Range) (io.ReadCloser, error) {
			return down.Download(ctx, &net.HttpRequestParams{
				Range: httpRange,
				Size:  size,
			})
		}
		// RangeReader只能在驱动限速
		return RangeReaderFunc(rangeReader), nil
	}

	if len(link.URL) == 0 {
		return nil, errors.New("invalid link: must have at least one of URL or RangeReader")
	}

	if link.Concurrency > 0 || link.PartSize > 0 {
		down := net.NewDownloader(func(d *net.Downloader) {
			d.Concurrency = link.Concurrency
			d.PartSize = link.PartSize
			d.HttpClient = gateHttpClient(link.Gate, func(ctx context.Context, params *net.HttpRequestParams) (*http.Response, error) {
				if ServerDownloadLimit == nil {
					return net.DefaultHttpRequestFunc(ctx, params)
				}
				resp, err := net.DefaultHttpRequestFunc(ctx, params)
				if err == nil && resp.Body != nil {
					resp.Body = &RateLimitReader{
						Ctx:     ctx,
						Reader:  resp.Body,
						Limiter: ServerDownloadLimit,
					}
				}
				return resp, err
			})
		})
		rangeReader := func(ctx context.Context, httpRange http_range.Range) (io.ReadCloser, error) {
			requestHeader, _ := ctx.Value(conf.RequestHeaderKey).(http.Header)
			header := net.ProcessHeader(requestHeader, link.Header)
			return down.Download(ctx, &net.HttpRequestParams{
				Range:     httpRange,
				Size:      size,
				URL:       link.URL,
				HeaderRef: header,
			})
		}
		return RangeReaderFunc(rangeReader), nil
	}

	rangeReader := func(ctx context.Context, httpRange http_range.Range) (io.ReadCloser, error) {
		if httpRange.Length < 0 || httpRange.Start+httpRange.Length > size {
			httpRange.Length = size - httpRange.Start
		}
		requestHeader, _ := ctx.Value(conf.RequestHeaderKey).(http.Header)
		header := net.ProcessHeader(requestHeader, link.Header)
		header = http_range.ApplyRangeToHttpHeader(httpRange, header)

		response, err := net.RequestHttp(ctx, "GET", header, link.URL)
		if err != nil {
			if _, ok := errs.UnwrapOrSelf(err).(net.HttpStatusCodeError); ok {
				return nil, err
			}
			return nil, fmt.Errorf("http request failure, err:%w", err)
		}
		// "Soft 200" expired-link guard: when we asked for ≥1 byte but the
		// server promised 0 (e.g. 115 CDN for a stale `?t=` URL — 200 OK +
		// Content-Length: 0), the body would be empty and any downstream
		// client would interpret it as a corrupt/empty file. Surface this
		// as an explicit "expired" error so RefreshableRangeReader can
		// trigger a refresh, and callers without a Refresher fail loudly
		// instead of streaming silence. ContentLength == -1 means the
		// server used chunked transfer encoding and is excluded.
		if httpRange.Length > 0 && response.ContentLength == 0 {
			response.Body.Close()
			return nil, fmt.Errorf("link expired: server returned status %d with Content-Length: 0 (expected %d bytes from %s)",
				response.StatusCode, httpRange.Length, net.RedactURL(link.URL))
		}
		if ServerDownloadLimit != nil {
			response.Body = &RateLimitReader{
				Ctx:     ctx,
				Reader:  response.Body,
				Limiter: ServerDownloadLimit,
			}
		}
		if httpRange.Start == 0 && httpRange.Length == size ||
			response.StatusCode == http.StatusPartialContent ||
			checkContentRange(&response.Header, httpRange.Start) {
			return response.Body, nil
		} else if response.StatusCode == http.StatusOK {
			log.Warnf("remote http server not supporting range request, expect low perfromace!")
			readCloser, err := net.GetRangedHttpReader(response.Body, httpRange.Start, httpRange.Length)
			if err != nil {
				return nil, err
			}
			return readCloser, nil
		}
		return response.Body, nil
	}
	return gateRangeReader(link.Gate, RangeReaderFunc(rangeReader)), nil
}

func GetRangeReaderFromMFile(size int64, file model.File) *model.FileRangeReader {
	return &model.FileRangeReader{
		RangeReaderIF: RangeReaderFunc(func(ctx context.Context, httpRange http_range.Range) (io.ReadCloser, error) {
			length := httpRange.Length
			if length < 0 || httpRange.Start+length > size {
				length = size - httpRange.Start
			}
			return &model.FileCloser{File: io.NewSectionReader(file, httpRange.Start, length)}, nil
		}),
	}
}

// 139 cloud does not properly return 206 http status code, add a hack here
func checkContentRange(header *http.Header, offset int64) bool {
	start, _, err := http_range.ParseContentRange(header.Get("Content-Range"))
	if err != nil {
		log.Warnf("exception trying to parse Content-Range, will ignore,err=%s", err)
	}
	if start == offset {
		return true
	}
	return false
}

type ReaderWithCtx struct {
	io.Reader
	Ctx context.Context
}

func (r *ReaderWithCtx) Read(p []byte) (n int, err error) {
	if utils.IsCanceled(r.Ctx) {
		return 0, r.Ctx.Err()
	}
	return r.Reader.Read(p)
}

func (r *ReaderWithCtx) Close() error {
	if c, ok := r.Reader.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

func CacheFullAndHash(stream model.FileStreamer, up *model.UpdateProgress, hashType *utils.HashType, hashParams ...any) (model.File, string, error) {
	h := hashType.NewFunc(hashParams...)
	tmpF, err := stream.CacheFullAndWriter(up, h)
	if err != nil {
		return nil, "", err
	}
	return tmpF, hex.EncodeToString(h.Sum(nil)), nil
}

// ReadFullWithRangeRead 使用 RangeRead 从文件流中读取数据到 buf
// file: 文件流
// buf: 目标缓冲区
// off: 读取的起始偏移量
// 返回值: 实际读取的字节数和错误
// 支持自动重试（最多5次），快速重试策略（1秒、2秒、3秒、4秒、5秒）
// 注意：链接刷新现在由 RefreshableRangeReader 内部的 selfHealingReadCloser 自动处理
func ReadFullWithRangeRead(file model.FileStreamer, buf []byte, off int64) (int, error) {
	length := int64(len(buf))
	var lastErr error

	// 重试最多 MAX_RANGE_READ_RETRY_COUNT 次
	for retry := 0; retry < MAX_RANGE_READ_RETRY_COUNT; retry++ {
		reader, err := file.RangeRead(http_range.Range{Start: off, Length: length})
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return 0, err
			}
			lastErr = fmt.Errorf("RangeRead failed at offset %d: %w", off, err)
			log.Debugf("RangeRead retry %d failed: %v", retry+1, lastErr)
			// 快速重试：1秒、2秒、3秒、4秒、5秒（连接失败快速重试）
			time.Sleep(time.Duration(retry+1) * time.Second)
			continue
		}

		n, err := io.ReadFull(reader, buf)
		if closer, ok := reader.(io.Closer); ok {
			closer.Close()
		}

		if err == nil {
			return n, nil
		}

		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return n, err
		}

		lastErr = fmt.Errorf("failed to read all data via RangeRead at offset %d: (expect=%d, actual=%d) %w", off, length, n, err)
		log.Debugf("RangeRead retry %d read failed: %v", retry+1, lastErr)

		// 快速重试：1秒、2秒、3秒、4秒、5秒（读取失败快速重试）
		// 注意：0字节读取导致的链接过期现在由 selfHealingReadCloser 自动处理
		time.Sleep(time.Duration(retry+1) * time.Second)
	}

	return 0, lastErr
}

// StreamHashFile 流式计算文件哈希值，避免将整个文件加载到内存
// file: 文件流
// hashType: 哈希算法类型
// progressWeight: 进度权重（0-100），用于计算整体进度
// up: 进度回调函数
func StreamHashFile(file model.FileStreamer, hashType *utils.HashType, progressWeight float64, up *model.UpdateProgress) (string, error) {
	// 如果已经有完整缓存文件，直接使用
	if cache := file.GetFile(); cache != nil {
		hashFunc := hashType.NewFunc()
		cache.Seek(0, io.SeekStart)
		_, err := io.Copy(hashFunc, cache)
		if err != nil {
			return "", err
		}
		if up != nil && progressWeight > 0 {
			(*up)(progressWeight)
		}
		return hex.EncodeToString(hashFunc.Sum(nil)), nil
	}

	hashFunc := hashType.NewFunc()
	size := file.GetSize()
	chunkSize := int64(10 * 1024 * 1024) // 10MB per chunk

	if _, ok := file.(*SeekableStream); ok {
		return streamHashSeekableWithPrefetch(file, hashFunc, size, chunkSize, progressWeight, up)
	}

	buf := make([]byte, chunkSize)
	var offset int64 = 0
	for offset < size {
		readSize := chunkSize
		if size-offset < chunkSize {
			readSize = size - offset
		}
		n, err := io.ReadFull(file, buf[:readSize])
		if err != nil {
			log.Warnf("StreamHashFile: sequential read failed at offset %d, retrying with RangeRead: %v", offset, err)
			n, err = ReadFullWithRangeRead(file, buf[:readSize], offset)
		}
		if err != nil {
			return "", fmt.Errorf("calculate hash failed at offset %d: %w", offset, err)
		}
		hashFunc.Write(buf[:n])
		offset += int64(n)
		if up != nil && progressWeight > 0 {
			(*up)(progressWeight * float64(offset) / float64(size))
		}
	}
	return hex.EncodeToString(hashFunc.Sum(nil)), nil
}

type hashPrefetchResult struct {
	buf []byte
	n   int
	err error
}

func streamHashSeekableWithPrefetch(file model.FileStreamer, hashFunc io.Writer, size, chunkSize int64, progressWeight float64, up *model.UpdateProgress) (string, error) {
	readChunkSize := func(off int64) int64 {
		if size-off < chunkSize {
			return size - off
		}
		return chunkSize
	}

	var offset int64

	// Read first chunk synchronously
	firstSize := readChunkSize(0)
	curBuf := make([]byte, chunkSize)
	curN, curErr := ReadFullWithRangeRead(file, curBuf[:firstSize], 0)
	if curErr != nil {
		return "", fmt.Errorf("calculate hash failed at offset 0: %w", curErr)
	}

	for {
		nextOff := offset + int64(curN)

		// Launch prefetch for next chunk while we hash current
		var prefetchCh chan hashPrefetchResult
		if nextOff < size {
			prefetchCh = make(chan hashPrefetchResult, 1)
			nextSize := readChunkSize(nextOff)
			nextBuf := make([]byte, nextSize)
			go func(buf []byte, off, sz int64) {
				n, err := ReadFullWithRangeRead(file, buf[:sz], off)
				prefetchCh <- hashPrefetchResult{buf: buf, n: n, err: err}
			}(nextBuf, nextOff, nextSize)
		}

		// Hash current chunk
		hashFunc.Write(curBuf[:curN])
		offset += int64(curN)

		if up != nil && progressWeight > 0 {
			(*up)(progressWeight * float64(offset) / float64(size))
		}

		if prefetchCh == nil {
			break
		}

		// Wait for prefetch
		result := <-prefetchCh
		if result.err != nil {
			return "", fmt.Errorf("calculate hash failed at offset %d: %w", nextOff, result.err)
		}
		curBuf = result.buf
		curN = result.n
	}

	if h, ok := hashFunc.(interface{ Sum([]byte) []byte }); ok {
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	return "", fmt.Errorf("hashFunc does not implement Sum")
}

type StreamSectionReader interface {
	// 线程不安全
	GetSectionReader(off, length int64) (io.ReadSeeker, error)
	// 线程安全
	FreeSectionReader(sr io.ReadSeeker)
	// 线程不安全
	DiscardSection(off int64, length int64) error
}

func NewStreamSectionReader(file model.FileStreamer, sectionSize int, up *model.UpdateProgress) (StreamSectionReader, error) {
	if file.GetFile() != nil {
		return &cachedSectionReader{file.GetFile()}, nil
	}

	blockSize := min(uint64(sectionSize), uint64(file.GetSize()), conf.MaxBlockLimit)
	hc, err := hcache.NewHybridCache(blockSize, uint64(file.GetSize()))
	if err != nil {
		return nil, err
	}
	ss := &hybridSectionReader{file: file, hc: hc, fileSize: file.GetSize()}
	// Wait for any pending prefetch BEFORE closing hc so the background goroutine
	// never races against a closed HybridCache (utils.Closers runs FIFO).
	file.Add(closerFunc(func() error {
		_ = ss.waitPrefetch()
		return hc.Close()
	}))
	return ss, nil
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

type cachedSectionReader struct {
	cache io.ReaderAt
}

func (*cachedSectionReader) DiscardSection(off int64, length int64) error {
	return nil
}
func (s *cachedSectionReader) GetSectionReader(off, length int64) (io.ReadSeeker, error) {
	return io.NewSectionReader(s.cache, off, length), nil
}
func (*cachedSectionReader) FreeSectionReader(sr io.ReadSeeker) {}

type hybridSectionReader struct {
	file       model.FileStreamer
	fileOffset int64
	fileSize   int64
	hc         *hcache.HybridCache
	mu         sync.Mutex
	cache      []buffer.Block

	// Pass 2 prefetch: while the caller uploads block N, we read block
	// N+1 from the source in the background so download/upload overlap.
	// Access is serialized through GetSectionReader/DiscardSection which
	// are documented as 线程不安全; only the background prefetch goroutine
	// touches `prefetch` concurrently with those methods, and waitPrefetch
	// drains it before any of them touches ss.file again.
	prefetch *prefetchTask
}

type prefetchTask struct {
	off    int64        // file offset the prefetch started at
	length int64        // bytes requested
	actual int64        // bytes actually read into block (may be < length on EOF/error)
	block  buffer.Block // nil if allocation/read failed before any bytes
	err    error        // non-nil on prefetch error
	done   chan struct{}
}

// 线程不安全
func (ss *hybridSectionReader) DiscardSection(off int64, length int64) error {
	// Drain any pending prefetch first so ss.file is quiescent. If the
	// prefetched range exactly matches the discard request, we're done —
	// the bytes have already been read from the source.
	if p := ss.prefetch; p != nil {
		<-p.done
		ss.prefetch = nil
		if p.err == nil && p.off == off && p.actual == length {
			if p.block != nil {
				ss.put(p.block)
			}
			ss.fileOffset = off + length
			return nil
		}
		if p.block != nil {
			ss.put(p.block)
		}
		ss.fileOffset = p.off + p.actual
	}
	if off != ss.fileOffset {
		return fmt.Errorf("stream not cached: request offset %d != current offset %d", off, ss.fileOffset)
	}
	n, err := utils.CopyWithBufferN(io.Discard, ss.file, length)
	ss.fileOffset += n
	if err != nil {
		return fmt.Errorf("failed to skip data: (expect =%d, actual =%d) %w", length, n, err)
	}
	return nil
}

type blockRefReadSeeker struct {
	io.ReadSeeker
	b buffer.Block
}

// 线程不安全
func (ss *hybridSectionReader) GetSectionReader(off, length int64) (io.ReadSeeker, error) {
	// Try prefetched block first.
	if b, actual, err, ok := ss.takePrefetched(off, length); ok {
		if err != nil {
			if b != nil {
				ss.put(b)
			}
			return nil, fmt.Errorf("prefetch failed at offset %d: %w", off, err)
		}
		if actual < length {
			if b != nil {
				ss.put(b)
			}
			return nil, fmt.Errorf("prefetch short read at offset %d: (expect=%d, actual=%d)", off, length, actual)
		}
		ss.fileOffset = off + length
		ss.schedulePrefetch(off+length, length)
		return makeBlockReadSeeker(b, length)
	}

	if off != ss.fileOffset {
		return nil, fmt.Errorf("stream not cached: request offset %d != current offset %d", off, ss.fileOffset)
	}
	b, actual, err := ss.readBlock(length)
	if err != nil || actual != length {
		if b != nil {
			ss.put(b)
		}
		return nil, fmt.Errorf("failed to read all data: (expect =%d, actual =%d) %w", length, actual, err)
	}
	ss.fileOffset += actual
	ss.schedulePrefetch(off+length, length)
	return makeBlockReadSeeker(b, length)
}

// readBlock reads `length` bytes from ss.file into a freshly populated
// buffer.Block. The returned block may be nil if no bytes could be read.
// Caller is responsible for returning the block to the pool on error.
func (ss *hybridSectionReader) readBlock(length int64) (buffer.Block, int64, error) {
	b := ss.get()
	if b == nil {
		offset := int64(ss.hc.Size())
		written, err := ss.hc.CopyFromN(ss.file, length)
		if written == 0 {
			return nil, 0, err
		}
		b = buffer.NewBlockAdapter(
			io.NewOffsetWriter(ss.hc, offset),
			io.NewSectionReader(ss.hc, offset, written),
		)
		return b, written, err
	}
	ws := buffer.WriteAtSeekerOf(b)
	if _, err := ws.Seek(0, io.SeekStart); err != nil {
		ss.put(b)
		return nil, 0, fmt.Errorf("failed to reset cached block writer: %w", err)
	}
	written, err := utils.CopyWithBufferN(ws, ss.file, length)
	return b, written, err
}

// schedulePrefetch starts a background read of `length` bytes at file
// offset `off`. It is a no-op if there is nothing more to read or a
// prefetch is already in flight.
func (ss *hybridSectionReader) schedulePrefetch(off, length int64) {
	if length <= 0 || off >= ss.fileSize {
		return
	}
	if ss.prefetch != nil {
		return
	}
	// Clamp to remaining file size so the last partial chunk doesn't
	// produce a synthetic short-read error.
	if remaining := ss.fileSize - off; remaining < length {
		length = remaining
	}
	task := &prefetchTask{off: off, length: length, done: make(chan struct{})}
	ss.prefetch = task
	go func() {
		defer close(task.done)
		b, actual, err := ss.readBlock(length)
		task.block = b
		task.actual = actual
		task.err = err
	}()
}

// takePrefetched returns the prefetched block if it matches the caller's
// requested offset. The ok return distinguishes "no prefetch present"
// (false) from "prefetch was consumed" (true).
func (ss *hybridSectionReader) takePrefetched(off, length int64) (buffer.Block, int64, error, bool) {
	p := ss.prefetch
	if p == nil {
		return nil, 0, nil, false
	}
	<-p.done
	ss.prefetch = nil
	if p.off != off {
		if p.block != nil {
			ss.put(p.block)
		}
		// Source has already advanced by p.actual bytes past p.off.
		// Reflect that so subsequent calls see a consistent fileOffset.
		ss.fileOffset = p.off + p.actual
		return nil, 0, nil, false
	}
	// Caller may ask for fewer bytes than we prefetched (e.g. final
	// partial chunk after we over-prefetched). Allow that.
	if length > p.actual && p.err == nil {
		// Did not get as many bytes as caller wants and source didn't
		// signal an error — surface a short-read for the caller to
		// handle, but keep block so it can be returned.
		return p.block, p.actual, fmt.Errorf("short read"), true
	}
	return p.block, p.actual, p.err, true
}

func (ss *hybridSectionReader) waitPrefetch() error {
	if p := ss.prefetch; p != nil {
		<-p.done
		ss.prefetch = nil
		if p.block != nil {
			ss.put(p.block)
		}
	}
	return nil
}

func makeBlockReadSeeker(b buffer.Block, length int64) (io.ReadSeeker, error) {
	if length == b.Size() {
		rs := buffer.ReadAtSeekerOf(b)
		if _, err := rs.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("failed to reset cached block reader: %w", err)
		}
		return &blockRefReadSeeker{rs, b}, nil
	}
	return &blockRefReadSeeker{io.NewSectionReader(b, 0, length), b}, nil
}

func (ss *hybridSectionReader) get() buffer.Block {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if len(ss.cache) > 0 {
		b := ss.cache[len(ss.cache)-1]
		ss.cache = ss.cache[:len(ss.cache)-1]
		return b
	}
	return nil
}
func (ss *hybridSectionReader) put(b buffer.Block) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.cache = append(ss.cache, b)
}

func (ss *hybridSectionReader) FreeSectionReader(rs io.ReadSeeker) {
	if sr, ok := rs.(*blockRefReadSeeker); ok {
		ss.put(sr.b)
		sr.b = nil
		sr.ReadSeeker = nil
	}
}
