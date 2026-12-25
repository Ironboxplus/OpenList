package _115_open

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/OpenListTeam/OpenList/v4/internal/lane"
	"net/http"
	"net/url"
	stdpath "path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/cmd/flags"
	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	log "github.com/sirupsen/logrus"
	"golang.org/x/time/rate"
)

type Open115 struct {
	model.Storage
	Addition
	client     *sdk.Client
	tokens     uploadTokenCache
	limiter    *lane.Limiter
	parentPath string
	// tokenInvalid records that this driver instance most recently reported the
	// token dead. It is consumed only by shouldNotifyTokenValid, to detect an
	// invalid->valid recovery and force-publish the newly proven pair. The
	// invalid-side notification itself is level-triggered off the storage's
	// observable status (see WithOnAccessTokenInvalid below), not this flag, so
	// a dropped first notification can never permanently silence every retry.
	tokenInvalid atomic.Bool
	tokenMu      sync.Mutex
	refresh      refreshState
}

var (
	// 回收站列表存在短暂最终一致性延迟，永久删除 fallback 查找增加短重试。
	recycleBinLookupMaxAttempts = 4
	recycleBinLookupRetryDelay  = 300 * time.Millisecond
	new115SDKClient             = sdk.New
)

func (d *Open115) Config() driver.Config {
	return config
}

func (d *Open115) GetAddition() driver.Additional {
	return &d.Addition
}

// onTokenRefreshed persists the rotated token pair. 115 Open refresh tokens are
// single use: once a new one is issued the previous one is rejected, so a lost
// write would leave the storage broken after a restart.
//
// The SDK assigns the response to its own fields before invoking this callback,
// so an empty refresh token in the response would also clear the value used by
// the next refresh request. Restore both states from the addition, which keeps
// the last usable token when the field is missing.
func (d *Open115) onTokenRefreshed(accessToken, refreshToken string) {
	d.tokenMu.Lock()
	if accessToken != "" {
		d.Addition.AccessToken = accessToken
	}
	if refreshToken != "" {
		d.Addition.RefreshToken = refreshToken
	}
	resolvedAccess := d.Addition.AccessToken
	resolvedRefresh := d.Addition.RefreshToken
	client := d.client
	d.tokenMu.Unlock()
	if client != nil {
		if accessToken == "" {
			client.SetAccessToken(resolvedAccess)
		}
		if refreshToken == "" {
			client.SetRefreshToken(resolvedRefresh)
		}
	}
	op.MustSaveDriverStorage(d)
}

func (d *Open115) Init(ctx context.Context) error {
	// This client generation can finish an old request after cluster recovery has
	// replaced the storage. The SDK reports the exact access token used by each
	// success/failure so callbacks can bind to the current generation.
	d.tokenMu.Lock()
	observedAccessToken := d.Addition.AccessToken
	initAccessToken := d.Addition.AccessToken
	initRefreshToken := d.Addition.RefreshToken
	d.tokenMu.Unlock()
	if initAccessToken == "" && initRefreshToken == "" {
		return errors.New("access token or refresh token is required")
	}
	mount := d.GetStorage().MountPath
	opts := []sdk.Option{sdk.WithRefreshToken(initRefreshToken),
		sdk.WithAccessToken(initAccessToken),
		sdk.WithOnRefreshToken(d.onTokenRefreshed),
		// Only the group's refresher may spend the single-use refresh_token, and
		// never an ephemeral probe driver (ID == 0) that cannot persist the new pair.
		sdk.WithRefreshPolicy(func() bool {
			st := d.GetStorage()
			return st != nil && st.ID != 0 && op.RefreshAllowed(mount)
		}),
		sdk.WithOnRefreshResult(func(ev sdk.RefreshEvent) { d.onRefreshResult(mount, ev) }),
		// Cluster token-validity protocol: a node only shares a token it has
		// proven valid, and pulls a fresh one from a healthy peer when its own
		// dies. Edge-triggered so the cluster only reacts to real transitions.
		sdk.WithOnAccessTokenValid(func(accessToken string) {
			st := d.GetStorage()
			d.tokenMu.Lock()
			matches := st != nil && d.Addition.AccessToken == accessToken
			changedGen := matches && accessToken != observedAccessToken
			if changedGen {
				observedAccessToken = accessToken
			}
			d.tokenMu.Unlock()
			if !matches {
				return
			}
			currentAddition := st.Addition
			currentModified := st.Modified
			// A successful authenticated request renews the cluster's in-memory
			// proof only. This avoids a periodic refresh/push while preventing a
			// working credential from ageing out of recovery advertisement.
			op.NotifyStorageTokenHealthyWithSnapshot(d, currentAddition, currentModified)
			// A refresh creates a new credential generation even when the mount
			// never left WORK. Publish that generation after the retried request
			// proves it, and also recover any pre-existing error status.
			if changedGen || d.shouldNotifyTokenValid() {
				op.NotifyStorageTokenValidWithSnapshot(d, currentAddition, currentModified)
			}
		}),
		sdk.WithOnAccessTokenInvalid(d.handleAccessTokenInvalid)}
	opts = append(opts, testBaseURLOptions()...)
	d.client = new115SDKClient(opts...)
	applySDKProxyIfConfigured(d.client)
	if flags.Debug || flags.Dev {
		d.client.SetDebug(true)
	}
	d.initLimiter()
	if initAccessToken == "" {
		// Without an access token the SDK would send an unauthenticated request
		// first and only then refresh, surfacing a misleading "40100000 参数错误".
		// Only the cluster refresher (with a persisted storage ID) may spend the
		// single-use refresh_token.
		if st := d.GetStorage(); st != nil && st.ID != 0 && op.RefreshAllowed(mount) {
			if err := d.waitAPI(ctx, "RefreshToken"); err != nil {
				return err
			}
			if _, err := d.client.RefreshToken(ctx); err != nil {
				return err
			}
		}
	}
	if err := d.waitAPI(ctx, "UserInfo"); err != nil {
		return err
	}
	_, err := d.client.UserInfo(ctx)
	if err != nil {
		return err
	}
	if d.PageSize <= 0 {
		d.PageSize = 200
	} else if d.PageSize > 1150 {
		d.PageSize = 1150
	}

	// add parent path
	d.parentPath = "/"
	if d.GetRootId() != d.Config().DefaultRoot {
		if err := d.waitAPI(ctx, "FolderInfo"); err != nil {
			return err
		}
		folderInfo, err := d.client.GetFolderInfo(ctx, d.GetRootId())
		if err != nil {
			return err
		}

		if folderInfo.FileID != d.Config().DefaultRoot {
			d.parentPath = stdpath.Join(d.parentPath, folderInfo.FileName)
		}

		parentPaths := folderInfo.Paths
		slices.Reverse(parentPaths)
		for _, parentPathInfo := range parentPaths {
			if parentPathInfo.FileID == d.Config().DefaultRoot {
				d.parentPath = stdpath.Join("/", d.parentPath)
			} else {
				d.parentPath = stdpath.Join("/", parentPathInfo.FileName, d.parentPath)
			}
		}
	}
	return nil
}

func (d *Open115) currentAccessToken() string {
	d.tokenMu.Lock()
	tok := d.Addition.AccessToken
	d.tokenMu.Unlock()
	return tok
}

// handleAccessTokenInvalid reacts to a rejected credential chain.
func (d *Open115) handleAccessTokenInvalid(accessToken string) {
	st := d.GetStorage()
	if st == nil || d.currentAccessToken() != accessToken {
		return
	}
	if d.policySkipped(accessToken) {
		// This member may not refresh, so the 401 only says the access token
		// expired or was superseded; the refresh_token may be perfectly alive
		// at the refresher. Revoking the pair here would kill it for everyone.
		// The cluster is asked for the new pair via op.NotifyRefreshRejected.
		return
	}
	d.tokenInvalid.Store(true)
	// Level-triggered on the observable status, not a one-shot latch: as
	// long as this mount still reads WORK — the bad state cluster
	// recovery needs to escape — every invalid callback must retry the
	// notification. A CAS latch would go quiet forever if the one
	// notification it allowed was itself dropped by
	// NotifyStorageTokenInvalidWithSnapshot's own generation guard (a
	// legitimate race against a concurrent storage replacement),
	// permanently stranding the mount at WORK with cluster recovery
	// never started. This naturally stops re-notifying once the status
	// actually leaves WORK.
	if op.StorageStatus(d) == op.WORK {
		op.NotifyStorageTokenInvalidWithSnapshot(d, st.Addition, st.Modified)
	}
}

func (d *Open115) shouldNotifyTokenValid() bool {
	status := op.StorageStatus(d)
	if status == op.RELOADING {
		return false
	}
	if d.tokenInvalid.CompareAndSwap(true, false) {
		return true
	}
	return status != op.WORK
}

func (d *Open115) initLimiter() {
	if d.Addition.LimitRate > 0 {
		d.limiter = lane.NewLimiter(rate.Limit(d.Addition.LimitRate))
		return
	}
	d.limiter = nil
}

func applySDKProxyIfConfigured(client *sdk.Client) {
	if client == nil || conf.Conf == nil || strings.TrimSpace(conf.Conf.ProxyAddress) == "" {
		return
	}
	proxyAddress := strings.TrimSpace(conf.Conf.ProxyAddress)
	if _, err := url.Parse(proxyAddress); err != nil {
		log.Warnf("[115] invalid proxy address ignored: %v", err)
		return
	}
	client.SetProxy(proxyAddress)
}
func (d *Open115) WaitLimit(ctx context.Context) error {
	if d.limiter != nil {
		return d.limiter.Wait(ctx)
	}
	return nil
}

func (d *Open115) Drop(ctx context.Context) error {
	return nil
}

func (d *Open115) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	start := time.Now()
	log.Infof("[115] List request started for dir: %s (ID: %s)", dir.GetName(), dir.GetID())

	var res []model.Obj
	pageSize := int64(d.PageSize)
	offset := int64(0)
	pageCount := 0

	for {
		if err := d.waitAPI(ctx, "List"); err != nil {
			return nil, err
		}

		pageStart := time.Now()
		resp, err := d.client.GetFiles(ctx, &sdk.GetFilesReq{
			CID:    dir.GetID(),
			Limit:  pageSize,
			Offset: offset,
			ASC:    d.Addition.OrderDirection == "asc",
			O:      d.Addition.OrderBy,
			// Cur:     1,
			ShowDir: true,
		})
		pageDuration := time.Since(pageStart)
		pageCount++
		log.Infof("[115] GetFiles page %d took: %v (offset=%d, limit=%d)", pageCount, pageDuration, offset, pageSize)

		if err != nil {
			log.Errorf("[115] GetFiles page %d failed after %v: %v", pageCount, pageDuration, err)
			if errors.Is(err, sdk.ErrObjectNotFound) {
				return nil, fmt.Errorf("%w: %w", errs.ObjectNotFound, err)
			}
			return nil, err
		}
		res = append(res, utils.MustSliceConvert(resp.Data, func(src sdk.GetFilesResp_File) model.Obj {
			obj := Obj(src)
			return &obj
		})...)
		if len(res) >= int(resp.Count) {
			break
		}
		offset += pageSize
	}

	totalDuration := time.Since(start)
	log.Infof("[115] List request completed in %v (%d pages, %d files)", totalDuration, pageCount, len(res))

	return res, nil
}

// MaxDownloadConnectionsPerFile is the max_conns_per_file setting, 2 when the
// storage has none. The 115 CDN answers 403 to a connection beyond its limit for
// one file, from another IP of the same account as well (measured with links from
// DownURL, where the second concurrent connection was refused).
func (d *Open115) MaxDownloadConnectionsPerFile() int {
	return driver.ConnectionsSetting(d.MaxConnsPerFile)
}

func (d *Open115) Link(ctx context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	start := time.Now()
	log.Infof("[115] Link request started for file: %s", file.GetName())

	if err := d.waitAPI(ctx, "Link"); err != nil {
		return nil, err
	}
	var ua string
	if args.Header != nil {
		ua = args.Header.Get("User-Agent")
	}
	if ua == "" {
		ua = base.UserAgent
	}
	obj, ok := file.(*Obj)
	if !ok {
		return nil, fmt.Errorf("can't convert obj")
	}
	pc := obj.Pc

	apiStart := time.Now()
	log.Infof("[115] Calling DownURL API...")
	resp, err := d.client.DownURL(ctx, pc, ua)
	apiDuration := time.Since(apiStart)
	log.Infof("[115] DownURL API took: %v", apiDuration)

	if err != nil {
		log.Errorf("[115] DownURL API failed after %v: %v", apiDuration, err)
		return nil, err
	}
	u, ok := resp[obj.GetID()]
	if !ok {
		return nil, fmt.Errorf("can't get link")
	}

	totalDuration := time.Since(start)
	log.Infof("[115] Link request completed in %v (API: %v)", totalDuration, apiDuration)

	link := &model.Link{
		URL: u.URL.URL,
		Header: http.Header{
			"User-Agent": []string{ua},
		},
	}
	// Tie the cache TTL to the CDN's own `t=` expiry so OP never serves a
	// URL that 115's CDN has already invalidated. Without this, OP would
	// hand out a dead URL and 115 responds with 200 + Content-Length: 0,
	// which downstream clients see as a corrupt/empty stream.
	if ttl, ok := parseCDNExpiry(u.URL.URL); ok {
		link.Expiration = &ttl
	}
	if n := d.MaxDownloadConnectionsPerFile(); n > 0 {
		// read in parts over as many connections as the CDN allows to one file
		link.Concurrency, link.PartSize = n, 16*utils.MB
	}
	return link, nil
}

func (d *Open115) Get(ctx context.Context, path string) (model.Obj, error) {
	if err := d.waitAPI(ctx, "Get"); err != nil {
		return nil, err
	}
	path = stdpath.Join(d.parentPath, path)
	resp, err := d.client.GetFolderInfoByPath(ctx, path)
	if err != nil {
		if isObjectNotFound(err) {
			// GetFolderInfoByPath is folder-oriented and returns empty data for
			// files or transiently missing path metadata. Defer to op.Get's
			// list-based path so the parent listing is cached in op.Cache.dirCache
			// instead of being listed uncached on every call.
			return nil, errs.NotImplement
		}
		return nil, err
	}
	if resp.FileID == "" {
		return nil, errs.NotImplement
	}
	log.Debugf("[115] GetFolderInfoByPath(%s) => Size=%q FileCategory=%q FileID=%s",
		path, resp.Size, resp.FileCategory, resp.FileID)
	return fromFolderInfo(resp)
}

func (d *Open115) MakeDir(ctx context.Context, parentDir model.Obj, dirName string) (model.Obj, error) {
	if err := d.waitAPI(ctx, "MakeDir"); err != nil {
		return nil, err
	}
	resp, err := d.client.Mkdir(ctx, parentDir.GetID(), dirName)
	if err != nil {
		return nil, err
	}
	return &Obj{
		Fid:  resp.FileID,
		Pid:  parentDir.GetID(),
		Fn:   dirName,
		Fc:   "0",
		Upt:  time.Now().Unix(),
		Uet:  time.Now().Unix(),
		UpPt: time.Now().Unix(),
	}, nil
}

func (d *Open115) Move(ctx context.Context, srcObj, dstDir model.Obj) (model.Obj, error) {
	if err := d.waitAPI(ctx, "Move"); err != nil {
		return nil, err
	}
	_, err := d.client.Move(ctx, &sdk.MoveReq{
		FileIDs: srcObj.GetID(),
		ToCid:   dstDir.GetID(),
	})
	if err != nil {
		return nil, err
	}
	return srcObj, nil
}

func (d *Open115) Rename(ctx context.Context, srcObj model.Obj, newName string) (model.Obj, error) {
	if err := d.waitAPI(ctx, "Rename"); err != nil {
		return nil, err
	}
	_, err := d.client.UpdateFile(ctx, &sdk.UpdateFileReq{
		FileID:   srcObj.GetID(),
		FileName: newName,
	})
	if err != nil {
		return nil, err
	}
	obj, ok := srcObj.(*Obj)
	if ok {
		cloned := *obj
		cloned.Fn = newName
		return &cloned, nil
	}
	return nil, nil
}

func (d *Open115) Copy(ctx context.Context, srcObj, dstDir model.Obj) (model.Obj, error) {
	if err := d.waitAPI(ctx, "Copy"); err != nil {
		return nil, err
	}
	_, err := d.client.Copy(ctx, &sdk.CopyReq{
		PID:     dstDir.GetID(),
		FileID:  srcObj.GetID(),
		NoDupli: "1",
	})
	if err != nil {
		return nil, err
	}
	return srcObj, nil
}

func (d *Open115) Remove(ctx context.Context, obj model.Obj) error {
	if err := d.waitAPI(ctx, "Remove"); err != nil {
		return err
	}
	_obj, ok := obj.(*Obj)
	if !ok {
		return fmt.Errorf("can't convert obj")
	}
	resp, err := d.client.DelFile(ctx, &sdk.DelFileReq{
		FileIDs:  _obj.GetID(),
		ParentID: _obj.Pid,
	})
	if err != nil {
		return err
	}
	if d.RemoveWay != "delete" {
		return nil
	}
	return d.removePermanently(ctx, _obj, resp)
}

func (d *Open115) removePermanently(ctx context.Context, obj *Obj, deleteResp []string) error {
	var directDeleteErr error
	for _, tid := range deleteResp {
		tid = strings.TrimSpace(tid)
		if tid == "" {
			continue
		}
		if err := d.deleteRecycleBinEntry(ctx, tid); err == nil {
			return nil
		} else if directDeleteErr == nil {
			directDeleteErr = err
		}
	}

	recycleEntry, err := d.findRecycleBinEntryWithRetry(ctx, obj)
	if err != nil {
		if directDeleteErr != nil {
			return fmt.Errorf("failed to permanently delete recycle-bin candidate: %w; fallback lookup failed: %v", directDeleteErr, err)
		}
		return err
	}
	if err := d.deleteRecycleBinEntry(ctx, recycleEntry.ID); err != nil {
		if directDeleteErr != nil {
			return fmt.Errorf("failed to permanently delete recycle-bin entry %s after candidate delete error %v: %w", recycleEntry.ID, directDeleteErr, err)
		}
		return err
	}
	return nil
}

func (d *Open115) deleteRecycleBinEntry(ctx context.Context, tid string) error {
	if err := d.waitAPI(ctx, "RbDelete"); err != nil {
		return err
	}
	_, err := d.client.RbDelete(ctx, tid)
	return err
}

func (d *Open115) findRecycleBinEntry(ctx context.Context, obj *Obj) (*sdk.RbListResp_FileInfo, error) {
	pageSize := d.PageSize
	if pageSize <= 0 {
		pageSize = 200
	} else if pageSize > 1150 {
		pageSize = 1150
	}

	offset := int64(0)
	for {
		if err := d.waitAPI(ctx, "RbList"); err != nil {
			return nil, err
		}
		resp, err := d.client.RbList(ctx, pageSize, offset)
		if err != nil {
			return nil, err
		}
		if entry := matchRecycleBinEntry(obj, resp.Files); entry != nil {
			return entry, nil
		}

		count, err := strconv.ParseInt(resp.Count, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse recycle bin count %q: %w", resp.Count, err)
		}
		offset += pageSize
		if offset >= count || len(resp.Files) == 0 {
			break
		}
	}

	return nil, fmt.Errorf("recycle bin entry not found for object id=%s name=%s parent=%s", obj.GetID(), obj.GetName(), obj.Pid)
}

func isRecycleBinEntryNotFoundErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "recycle bin entry not found")
}

func (d *Open115) findRecycleBinEntryWithRetry(ctx context.Context, obj *Obj) (*sdk.RbListResp_FileInfo, error) {
	attempts := recycleBinLookupMaxAttempts
	if attempts < 1 {
		attempts = 1
	}

	var lastErr error
	for i := 0; i < attempts; i++ {
		entry, err := d.findRecycleBinEntry(ctx, obj)
		if err == nil {
			return entry, nil
		}

		lastErr = err
		if !isRecycleBinEntryNotFoundErr(err) || i == attempts-1 {
			break
		}

		wait := recycleBinLookupRetryDelay * time.Duration(i+1)
		if wait <= 0 {
			continue
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}

	return nil, lastErr
}

func matchRecycleBinEntry(obj *Obj, files map[string]sdk.RbListResp_FileInfo) *sdk.RbListResp_FileInfo {
	if len(files) == 0 {
		return nil
	}
	if entry, ok := files[obj.GetID()]; ok {
		matched := entry
		return &matched
	}

	size := strconv.FormatInt(obj.GetSize(), 10)
	for _, entry := range files {
		if entry.ID == obj.GetID() {
			matched := entry
			return &matched
		}
		cid := string(entry.CID)
		if obj.IsDir() {
			if entry.FileName == obj.GetName() && cid == obj.Pid {
				matched := entry
				return &matched
			}
			continue
		}
		if obj.Sha1 != "" && entry.SHA1 != "" && strings.EqualFold(entry.SHA1, obj.Sha1) {
			if entry.FileName == obj.GetName() || cid == obj.Pid {
				matched := entry
				return &matched
			}
		}
		if entry.FileName == obj.GetName() && cid == obj.Pid && entry.FileSize == size {
			matched := entry
			return &matched
		}
	}
	return nil
}

// Put uploads file into dstDir. An upload over a file of the same name
// replaces it, as it does on every other storage: 115 itself keeps both, two
// files with one name in one folder (measured 2026-11-13 on the 115 Open API:
// a second upload of f.txt with other content left two f.txt, and OpenList went
// on listing and reading the old one). So once the new file is in, the one it
// replaces (op.Put hands it over as file.GetExist()) is removed. An instant
// upload of the very same content under the same name answers with the existing
// file's own id; that is no new file, and nothing is removed.
func (d *Open115) Put(ctx context.Context, dstDir model.Obj, file model.FileStreamer, up driver.UpdateProgress) error {
	id, err := d.upload(ctx, dstDir, file, up)
	if err != nil {
		return err
	}
	old := file.GetExist()
	if old == nil || old.IsDir() || old.GetID() == id {
		return nil
	}
	if id == "" {
		log.Warnf("[115] upload of %s did not say which file it made; the file it replaces is kept", file.GetName())
		return nil
	}
	if err := d.Remove(ctx, old); err != nil {
		return fmt.Errorf("uploaded %s, but the file it replaces could not be removed: %w", file.GetName(), err)
	}
	return nil
}

// upload uploads file into dstDir and returns the id of the file 115 holds for
// it.
func (d *Open115) upload(ctx context.Context, dstDir model.Obj, file model.FileStreamer, up driver.UpdateProgress) (string, error) {
	var err error
	sha1 := file.GetHash().GetHash(utils.SHA1)
	sha1128k := file.GetHash().GetHash(utils.SHA1_128K)

	// 检查是否是可重复读取的流
	_, isSeekable := file.(*stream.SeekableStream)

	// 如果有预计算的 hash（且文件大小已知），先尝试秒传并保留返回的 UploadInitResp（避免未秒传时重复调一次相同的 UploadInit）
	var resp *sdk.UploadInitResp
	if file.GetSize() >= 0 && len(sha1) == utils.SHA1.Width && len(sha1128k) == utils.SHA1_128K.Width {
		if err := d.waitAPI(ctx, "UploadInit"); err != nil {
			return "", err
		}
		resp, err = d.client.UploadInit(ctx, &sdk.UploadInitReq{
			FileName: file.GetName(),
			FileSize: file.GetSize(),
			Target:   dstDir.GetID(),
			FileID:   strings.ToUpper(sha1),
			PreID:    strings.ToUpper(sha1128k),
		})
		if err != nil {
			return "", err
		}
		if resp.Status == 2 {
			up(100)
			return resp.FileID, nil
		}
		// 秒传未命中（Status==1 需走 OSS 或 Status==6/7/8 需二步校验）：复用 resp，继续准备流
	}

	if isSeekable {
		// 可重复读取的流，使用 RangeRead 计算 hash，不缓存
		if len(sha1) != utils.SHA1.Width {
			sha1, err = stream.StreamHashFile(file, utils.SHA1, 100, &up)
			if err != nil {
				return "", err
			}
		}
		// 计算 sha1_128k（如果没有预计算）
		if len(sha1128k) != utils.SHA1_128K.Width {
			const PreHashSize int64 = 128 * utils.KB
			hashSize := PreHashSize
			if file.GetSize() < PreHashSize {
				hashSize = file.GetSize()
			}
			reader, err := file.RangeRead(http_range.Range{Start: 0, Length: hashSize})
			if err != nil {
				return "", err
			}
			sha1128k, err = utils.HashReader(utils.SHA1, reader)
			if err != nil {
				return "", err
			}
		}
	} else {
		// 不可重复读取的流（如 HTTP body）
		// 如果有预计算的 hash，上面已经尝试过秒传了
		if len(sha1) == utils.SHA1.Width && len(sha1128k) == utils.SHA1_128K.Width {
			// 秒传失败，需要缓存文件进行实际上传
			_, err = file.CacheFullAndWriter(&up, nil)
			if err != nil {
				return "", err
			}
		} else {
			// 没有预计算的 hash，缓存整个文件并计算
			if len(sha1) != utils.SHA1.Width {
				_, sha1, err = stream.CacheFullAndHash(file, &up, utils.SHA1)
				if err != nil {
					return "", err
				}
			} else if file.GetFile() == nil {
				// 有 SHA1 但没有缓存，需要缓存以支持后续 RangeRead
				_, err = file.CacheFullAndWriter(&up, nil)
				if err != nil {
					return "", err
				}
			}
			// 计算 sha1_128k
			const PreHashSize int64 = 128 * utils.KB
			hashSize := PreHashSize
			if file.GetSize() < PreHashSize {
				hashSize = file.GetSize()
			}
			reader, err := file.RangeRead(http_range.Range{Start: 0, Length: hashSize})
			if err != nil {
				return "", err
			}
			sha1128k, err = utils.HashReader(utils.SHA1, reader)
			if err != nil {
				return "", err
			}
		}
	}

	// 1. Init（仅在上方未发过预计算 hash 的 UploadInit 时调用，避免重复消耗 115 API 配额）
	if resp == nil {
		if err := d.waitAPI(ctx, "UploadInit"); err != nil {
			return "", err
		}
		resp, err = d.client.UploadInit(ctx, &sdk.UploadInitReq{
			FileName: file.GetName(),
			FileSize: file.GetSize(),
			Target:   dstDir.GetID(),
			FileID:   strings.ToUpper(sha1),
			PreID:    strings.ToUpper(sha1128k),
		})
		if err != nil {
			return "", err
		}
		if resp.Status == 2 {
			up(100)
			return resp.FileID, nil
		}
	}
	// 2. two way verify
	if utils.SliceContains([]int{6, 7, 8}, resp.Status) {
		signCheck := strings.Split(resp.SignCheck, "-") //"sign_check": "2392148-2392298" 取2392148-2392298之间的内容(包含2392148、2392298)的sha1
		if len(signCheck) != 2 {
			return "", fmt.Errorf("invalid 115 sign_check range %q", resp.SignCheck)
		}
		start, err := strconv.ParseInt(signCheck[0], 10, 64)
		if err != nil {
			return "", err
		}
		end, err := strconv.ParseInt(signCheck[1], 10, 64)
		if err != nil {
			return "", err
		}
		if start < 0 || end < start {
			return "", fmt.Errorf("invalid 115 sign_check bounds %d-%d", start, end)
		}
		signReader, err := file.RangeRead(http_range.Range{Start: start, Length: end - start + 1})
		if err != nil {
			return "", err
		}
		signVal, err := utils.HashReader(utils.SHA1, signReader)
		if err != nil {
			return "", err
		}
		if err := d.waitAPI(ctx, "UploadInit"); err != nil {
			return "", err
		}
		resp, err = d.client.UploadInit(ctx, &sdk.UploadInitReq{
			FileName: file.GetName(),
			FileSize: file.GetSize(),
			Target:   dstDir.GetID(),
			FileID:   strings.ToUpper(sha1),
			PreID:    strings.ToUpper(sha1128k),
			SignKey:  resp.SignKey,
			SignVal:  strings.ToUpper(signVal),
		})
		if err != nil {
			return "", err
		}
		if resp.Status == 2 {
			up(100)
			return resp.FileID, nil
		}
	}
	// 3. get upload token
	tokenResp, err := d.uploadToken(ctx)
	if err != nil {
		return "", err
	}
	// 4. upload
	return d.multpartUpload(ctx, file, up, tokenResp, resp)
}

func (d *Open115) OfflineDownload(ctx context.Context, uris []string, dstDir model.Obj) ([]string, error) {
	if err := d.waitAPI(ctx, "OfflineDownload"); err != nil {
		return nil, err
	}
	return d.client.AddOfflineTaskURIs(ctx, uris, dstDir.GetID())
}

func (d *Open115) OfflineDownloadWithDetails(ctx context.Context, uris []string, dstDir model.Obj) ([]string, []sdk.AddOfflineTaskURIsResp, string, error) {
	if err := d.waitAPI(ctx, "OfflineDownloadWithDetails"); err != nil {
		return nil, nil, "", err
	}
	var envelope sdk.Resp[[]sdk.AddOfflineTaskURIsResp]
	response, err := d.client.AuthRequestRaw(ctx, sdk.ApiAddOffline, http.MethodPost, nil, sdk.ReqWithForm(sdk.Form{
		"urls":       strings.Join(uris, "\n"),
		"wp_path_id": dstDir.GetID(),
	}))
	if response != nil {
		_ = json.Unmarshal(response.Bytes(), &envelope)
	}
	hashes := make([]string, 0, len(envelope.Data))
	for _, item := range envelope.Data {
		if item.State && item.InfoHash != "" {
			hashes = append(hashes, item.InfoHash)
		}
	}
	rawResponse := ""
	if response != nil {
		rawResponse = response.String()
	}
	return hashes, envelope.Data, rawResponse, err
}

func (d *Open115) DeleteOfflineTask(ctx context.Context, infoHash string, deleteFiles bool) error {
	if err := d.waitAPI(ctx, "DeleteOfflineTask"); err != nil {
		return err
	}
	return d.client.DeleteOfflineTask(ctx, infoHash, deleteFiles)
}

func (d *Open115) OfflineList(ctx context.Context) (*sdk.OfflineTaskListResp, error) {
	if err := d.waitAPI(ctx, "OfflineList"); err != nil {
		return nil, err
	}
	// 获取第一页
	resp, err := d.client.OfflineTaskList(ctx, 1)
	if err != nil {
		return nil, err
	}
	// 如果有多页，获取所有页面的任务
	if resp.PageCount > 1 {
		for page := 2; page <= resp.PageCount; page++ {
			if err := d.waitAPI(ctx, "OfflineList"); err != nil {
				return nil, err
			}
			pageResp, err := d.client.OfflineTaskList(ctx, int64(page))
			if err != nil {
				return nil, err
			}
			resp.Tasks = append(resp.Tasks, pageResp.Tasks...)
		}
	}
	return resp, nil
}

func (d *Open115) GetDetails(ctx context.Context) (*model.StorageDetails, error) {
	if err := d.waitAPI(ctx, "GetDetails"); err != nil {
		return nil, err
	}
	userInfo, err := d.client.UserInfo(ctx)
	if err != nil {
		return nil, err
	}
	total, err := ParseInt64(userInfo.RtSpaceInfo.AllTotal.Size)
	if err != nil {
		return nil, err
	}
	used, err := ParseInt64(userInfo.RtSpaceInfo.AllUse.Size)
	if err != nil {
		return nil, err
	}
	return &model.StorageDetails{
		DiskUsage: model.DiskUsage{
			TotalSpace: total,
			UsedSpace:  used,
		},
	}, nil
}

// func (d *Open115) GetArchiveMeta(ctx context.Context, obj model.Obj, args model.ArchiveArgs) (model.ArchiveMeta, error) {
// 	// TODO get archive file meta-info, return errs.NotImplement to use an internal archive tool, optional
// 	return nil, errs.NotImplement
// }

// func (d *Open115) ListArchive(ctx context.Context, obj model.Obj, args model.ArchiveInnerArgs) ([]model.Obj, error) {
// 	// TODO list args.InnerPath in the archive obj, return errs.NotImplement to use an internal archive tool, optional
// 	return nil, errs.NotImplement
// }

// func (d *Open115) Extract(ctx context.Context, obj model.Obj, args model.ArchiveInnerArgs) (*model.Link, error) {
// 	// TODO return link of file args.InnerPath in the archive obj, return errs.NotImplement to use an internal archive tool, optional
// 	return nil, errs.NotImplement
// }

// func (d *Open115) ArchiveDecompress(ctx context.Context, srcObj, dstDir model.Obj, args model.ArchiveDecompressArgs) ([]model.Obj, error) {
// 	// TODO extract args.InnerPath path in the archive srcObj to the dstDir location, optional
// 	// a folder with the same name as the archive file needs to be created to store the extracted results if args.PutIntoNewDir
// 	// return errs.NotImplement to use an internal archive tool
// 	return nil, errs.NotImplement
// }

//func (d *Template) Other(ctx context.Context, args model.OtherArgs) (interface{}, error) {
//	return nil, errs.NotSupport
//}

var _ driver.Driver = (*Open115)(nil)
