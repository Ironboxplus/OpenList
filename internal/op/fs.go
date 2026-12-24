package op

import (
	"context"
	"net/url"
	stdpath "path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/singleflight"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/OpenListTeam/go-cache"
	"github.com/bmatcuk/doublestar/v4"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"golang.org/x/time/rate"
)

var listG singleflight.Group[[]model.Obj]

const recentWriteConsistencyWindow = time.Minute

// recentWriteCache bridges a short write-after-read consistency window for
// drivers that return an authoritative object from Put/Move/Rename. Entries are
// bound to the stable identity of the parent directory, not its path, so a
// stale child cannot be rebound to a newly-created same-name directory after
// the original parent is moved, renamed, or removed. (AList bfa46d22)
var recentWriteCache = cache.NewMemCache(cache.WithShards[model.Obj](64))

func recentWriteIdentityKey(storage *model.Storage, parentID, name string) (string, bool) {
	if storage == nil || parentID == "" || name == "" {
		return "", false
	}
	// Storage ID plus MountPath isolates both concurrent mounts and a newly
	// created storage that reuses a recently removed mount path. NUL cannot
	// occur in provider object names or IDs, so it is an unambiguous separator.
	return strconv.FormatUint(uint64(storage.ID), 10) + "\x00" + storage.MountPath + "\x00" + parentID + "\x00" + name, true
}

// recentWriteLiveUntil records, per storage, until when the bridge may hold an
// entry (unix nanoseconds). Entries expire on their own, so this is only ever
// moved forward and never has to be cleaned up with them: a stale "live" costs
// one lookup, an empty bridge costs nothing. Without it every missed Get would
// first resolve the parent directory, which on a storage whose listing cache
// has expired is an extra driver List (on 115 through its single rate gate).
var recentWriteLiveUntil sync.Map // storage identity -> *atomic.Int64

func recentWriteStorageKey(s *model.Storage) string {
	return strconv.FormatUint(uint64(s.ID), 10) + "\x00" + s.MountPath
}

func markRecentWriteLive(storage driver.Driver) {
	k := recentWriteStorageKey(storage.GetStorage())
	v, ok := recentWriteLiveUntil.Load(k)
	if !ok {
		v, _ = recentWriteLiveUntil.LoadOrStore(k, new(atomic.Int64))
	}
	until := time.Now().Add(recentWriteConsistencyWindow).UnixNano()
	if c := v.(*atomic.Int64); c.Load() < until {
		c.Store(until)
	}
}

func recentWriteLive(storage driver.Driver) bool {
	v, ok := recentWriteLiveUntil.Load(recentWriteStorageKey(storage.GetStorage()))
	return ok && v.(*atomic.Int64).Load() > time.Now().UnixNano()
}

// recentWriteParent resolves dirPath only when the storage has live entries;
// otherwise there is nothing to delete or rebind and the lookup is skipped.
func recentWriteParent(ctx context.Context, storage driver.Driver, dirPath string) model.Obj {
	if !recentWriteLive(storage) {
		return nil
	}
	parent, _ := GetUnwrap(ctx, storage, dirPath)
	return parent
}

func recentWriteKey(storage driver.Driver, parent model.Obj, name string) (string, bool) {
	if parent == nil {
		return "", false
	}
	return recentWriteIdentityKey(storage.GetStorage(), parent.GetID(), name)
}

func setRecentWrite(storage driver.Driver, parent model.Obj, obj model.Obj) {
	if obj == nil || obj.GetID() == "" {
		return
	}
	key, ok := recentWriteKey(storage, parent, obj.GetName())
	if !ok {
		return
	}
	markRecentWriteLive(storage)
	recentWriteCache.Set(key, obj, cache.WithEx[model.Obj](recentWriteConsistencyWindow))
}

func delRecentWrite(storage driver.Driver, parent model.Obj, name string) {
	key, ok := recentWriteKey(storage, parent, name)
	if ok {
		recentWriteCache.Del(key)
	}
}

func getRecentWrite(ctx context.Context, storage driver.Driver, dirPath, name string) (model.Obj, bool) {
	if !recentWriteLive(storage) {
		return nil, false
	}
	parent, err := GetUnwrap(ctx, storage, dirPath)
	if err != nil {
		return nil, false
	}
	key, ok := recentWriteKey(storage, parent, name)
	if !ok {
		return nil, false
	}
	return recentWriteCache.Get(key)
}

// List files in storage, not contains virtual file
func List(ctx context.Context, storage driver.Driver, path string, args model.ListArgs) ([]model.Obj, error) {
	return list(ctx, storage, path, args, nil)
}

// ListIn lists dir, a directory the caller already resolved at path, without
// looking it up again — the listing counterpart of PutInDir.
func ListIn(ctx context.Context, storage driver.Driver, dir model.Obj, path string, args model.ListArgs) ([]model.Obj, error) {
	return listIn(ctx, storage, path, dir, args, nil)
}

func list(ctx context.Context, storage driver.Driver, path string, args model.ListArgs, resultValidator func([]model.Obj) error) ([]model.Obj, error) {
	return listIn(ctx, storage, path, nil, args, resultValidator)
}

// listIn is list with the directory object, when known; nil looks it up.
func listIn(ctx context.Context, storage driver.Driver, path string, known model.Obj, args model.ListArgs, resultValidator func([]model.Obj) error) ([]model.Obj, error) {
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return nil, errors.WithMessagef(errs.StorageNotInit, "storage status: %s", StorageStatus(storage))
	}
	path = utils.FixAndCleanPath(path)
	log.Debugf("op.List %s", path)
	key := Key(storage, path)
	if !args.Refresh {
		if dirCache, exists := Cache.dirCache.Get(key); exists {
			log.Debugf("use cache when list %s", path)
			objs := dirCache.GetSortedObjects(storage)
			if resultValidator != nil {
				if err := resultValidator(objs); err == nil {
					return objs, nil
				}
			} else {
				return objs, nil
			}
		}
	}

	flightKey := key
	if base, ok := ctx.Value(conf.ThumbnailBaseURLKey).(*url.URL); ok && storage.Config().NoCache {
		flightKey += ":" + strconv.Quote(base.String())
	}
	objs, err, _ := listG.Do(flightKey, func() ([]model.Obj, error) {
		dir := known
		if dir == nil {
			var err error
			if dir, err = GetUnwrap(ctx, storage, path); err != nil {
				return nil, errors.WithMessage(err, "failed get dir")
			}
		}
		log.Debugf("list dir: %+v", dir)
		if !dir.IsDir() {
			return nil, errors.WithStack(errs.NotFolder)
		}
		files, err := storage.List(ctx, dir, args)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to list objs")
		}
		// warp obj name
		wrapObjsName(storage, files)
		// sort objs
		if storage.Config().LocalSort {
			model.SortFiles(files, storage.GetStorage().OrderBy, storage.GetStorage().OrderDirection)
		}
		model.ExtractFolder(files, storage.GetStorage().ExtractFolder)

		if !args.SkipHook {
			// call hooks
			go func(reqPath string, files []model.Obj) {
				HandleObjsUpdateHook(context.WithoutCancel(ctx), reqPath, files)
			}(utils.GetFullPath(storage.GetStorage().MountPath, path), files)
		}

		if !storage.Config().NoCache {
			if len(files) > 0 {
				log.Debugf("set cache: %s => %+v", key, files)

				ttl := storage.GetStorage().CacheExpiration

				customCachePolicies := storage.GetStorage().CustomCachePolicies
				if len(customCachePolicies) > 0 {
					for configPolicy := range strings.SplitSeq(customCachePolicies, "\n") {
						pattern, ttlstr, ok := strings.Cut(strings.TrimSpace(configPolicy), ":")
						if !ok {
							log.Warnf("Malformed custom cache policy entry: %s in storage %s for path %s. Expected format: pattern:ttl", configPolicy, storage.GetStorage().MountPath, path)
							continue
						}
						if match, err1 := doublestar.Match(pattern, path); err1 != nil {
							log.Warnf("Invalid glob pattern in custom cache policy: %s, error: %v", pattern, err1)
							continue
						} else if !match {
							continue
						}

						if configTtl, err1 := strconv.ParseInt(ttlstr, 10, 64); err1 == nil {
							ttl = int(configTtl)
							break
						}
					}
				}

				duration := time.Minute * time.Duration(ttl)
				Cache.dirCache.SetWithTTL(key, newDirectoryCache(files), duration)
			} else {
				log.Debugf("del cache: %s", key)
				Cache.deleteDirectoryTree(key)
			}
		}
		return files, nil
	})
	if err != nil {
		return nil, err
	}
	if resultValidator != nil {
		if err := resultValidator(objs); err != nil {
			return nil, err
		}
	}
	return objs, nil
}

// folderOnlyGetter is implemented by drivers whose driver.Get only resolves
// folders (e.g. 115_open's GetFolderInfoByPath) and always defers file paths
// with errs.NotImplement. Callers known to look up files use GetFile to skip
// that guaranteed-wasted API call.
type folderOnlyGetter interface {
	FolderOnlyGet() bool
}

// Get object from list of files
func Get(ctx context.Context, storage driver.Driver, path string, excludeTempObj ...bool) (model.Obj, error) {
	return getObj(ctx, storage, path, utils.IsBool(excludeTempObj...), false)
}

// GetFile looks up a file object at path. Like Get, it checks dirCache first
// and falls back to listing the parent directory, but it skips driver.Getter
// on drivers that declare FolderOnlyGet() so missing or cold file lookups do
// not spend a folder-only API call before listing.
func GetFile(ctx context.Context, storage driver.Driver, path string, excludeTempObj ...bool) (model.Obj, error) {
	return getObj(ctx, storage, path, utils.IsBool(excludeTempObj...), true)
}

func getObj(ctx context.Context, storage driver.Driver, path string, excludeTemp, fileOnly bool) (model.Obj, error) {
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return nil, errors.WithMessagef(errs.StorageNotInit, "storage status: %s", StorageStatus(storage))
	}
	path = utils.FixAndCleanPath(path)
	log.Debugf("op.Get %s", path)

	// is root folder
	if path == "/" {
		if getRooter, ok := storage.(driver.GetRooter); ok {
			rootObj, err := getRooter.GetRoot(ctx)
			if err != nil {
				return nil, errors.WithMessage(err, "failed get root obj")
			}
			return rootObj, nil
		}
		switch r := storage.(type) {
		case driver.IRootId:
			return &model.Object{
				ID:       r.GetRootId(),
				Name:     RootName,
				Modified: storage.GetStorage().Modified,
				IsFolder: true,
				Mask:     model.Locked,
				HashInfo: utils.NewHashInfo(nil, ""),
			}, nil
		case driver.IRootPath:
			return &model.Object{
				Path:     r.GetRootPath(),
				Name:     RootName,
				Modified: storage.GetStorage().Modified,
				Mask:     model.Locked,
				IsFolder: true,
				HashInfo: utils.NewHashInfo(nil, ""),
			}, nil
		}
		return nil, errors.New("please implement GetRooter or IRootPath or IRootId interface")
	}

	// try get from cache first
	dir, name := stdpath.Split(path)
	dirCache, dirCacheExists := Cache.dirCache.Get(Key(storage, dir))
	refreshList := false
	if dirCacheExists {
		files := dirCache.GetSortedObjects(storage)
		for _, f := range files {
			if f.GetName() == name {
				if excludeTemp && model.ObjHasMask(f, model.Temp) {
					refreshList = true
					break
				}
				return f, nil
			}
		}
	}

	// get the obj directly without list so that we can reduce the io.
	if g, ok := storage.(driver.Getter); ok {
		skipGetter := false
		if fileOnly {
			if fg, ok := storage.(folderOnlyGetter); ok && fg.FolderOnlyGet() {
				skipGetter = true
			}
		}
		if !skipGetter {
			obj, err := g.Get(ctx, path)
			if err == nil {
				return obj, nil
			}
			if !errs.IsNotImplementError(err) && !errs.IsNotSupportError(err) {
				return nil, errors.WithMessage(err, "failed to get obj")
			}
		}
	}

	if !dirCacheExists || refreshList {
		var obj model.Obj
		_, err := list(ctx, storage, dir, model.ListArgs{Refresh: refreshList}, func(objs []model.Obj) error {
			for _, f := range objs {
				if f.GetName() == name {
					if excludeTemp && model.ObjHasMask(f, model.Temp) {
						return errs.ObjectNotFound
					}
					obj = f
					return nil
				}
			}
			return nil
		})
		if obj != nil {
			return obj, nil
		}
		if err != nil && !errs.IsObjectNotFound(err) && !errors.Is(err, errs.NotFolder) {
			return nil, errors.WithMessage(err, "failed to get obj")
		}
	}
	if obj, ok := getRecentWrite(ctx, storage, dir, name); ok {
		log.Debugf("use recent write when get %s", path)
		return obj, nil
	}
	log.Debugf("cant find obj with name: %s", name)
	return nil, errors.WithStack(errs.ObjectNotFound)
}

func GetUnwrap(ctx context.Context, storage driver.Driver, path string) (model.Obj, error) {
	obj, err := Get(ctx, storage, path, true)
	if err != nil {
		return nil, err
	}
	return model.UnwrapObjName(obj), err
}

var linkG = singleflight.Group[*objWithLink]{}

// linkStillFor reports whether a cached link, made for cached, is still the link
// of the file at path now. The cache is keyed by path, and another node can
// replace the file at a path while the link (of a cloud drive, hours) is cached.
// It is checked against what is known without a call to the drive: the cached
// listing of the parent folder when the storage has one (a storage that lists
// slowly is not asked per read; without a listing in the cache the link is used
// as it is), and for a storage without a cache, whose Get reads the drive anyway
// (local, smb, cfs, ...), the object Get returns. Like rclone's VFS, which drops
// what it cached when the fingerprint of the remote object no longer matches
// (vfs/vfscache/item.go _checkObject).
func linkStillFor(ctx context.Context, storage driver.Driver, path string, cached model.Obj) bool {
	if cached == nil {
		return true
	}
	if storage.Config().NoCache {
		cur, err := GetUnwrap(ctx, storage, path)
		return err == nil && sameFile(cur, cached)
	}
	dir, name := stdpath.Split(utils.FixAndCleanPath(path))
	dc, ok := Cache.dirCache.Get(Key(storage, dir))
	if !ok {
		return true
	}
	for _, f := range dc.GetSortedObjects(storage) {
		if f.GetName() != name {
			continue
		}
		// A placeholder of a file being uploaded has no identity yet.
		return model.ObjHasMask(f, model.Temp) || sameFile(model.UnwrapObjName(f), cached)
	}
	return false
}

// sameFile reports whether a and b can be the same version of a file: the same
// size, no hash both have that differs, and the same id when both have one,
// otherwise the same modification time.
func sameFile(a, b model.Obj) bool {
	if a.GetSize() != b.GetSize() {
		return false
	}
	for _, ht := range []*utils.HashType{utils.SHA1, utils.MD5} {
		ha, hb := a.GetHash().GetHash(ht), b.GetHash().GetHash(ht)
		if ha != "" && hb != "" && !strings.EqualFold(ha, hb) {
			return false
		}
	}
	if a.GetID() != "" && b.GetID() != "" {
		return a.GetID() == b.GetID()
	}
	return a.ModTime().Equal(b.ModTime())
}

// Link get link, if is an url. should have an expiry time
func Link(ctx context.Context, storage driver.Driver, path string, args model.LinkArgs) (*model.Link, model.Obj, error) {
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return nil, nil, errors.WithMessagef(errs.StorageNotInit, "storage status: %s", StorageStatus(storage))
	}

	mode := storage.Config().LinkCacheMode
	if mode == -1 {
		mode = storage.(driver.LinkCacheModeResolver).ResolveLinkCacheMode(path)
	}
	typeKey := "proxy/" + args.Type
	if args.Redirect {
		typeKey = "redirect/" + args.Type
	}
	if mode&driver.LinkCacheIP != 0 {
		typeKey += "/" + args.IP
	}
	if mode&driver.LinkCacheUA != 0 {
		typeKey += "/" + args.Header.Get("User-Agent")
	}
	key := Key(storage, path)
	if ol, exists := Cache.linkCache.GetType(key, typeKey); exists {
		if linkStillFor(ctx, storage, path, ol.obj) && ol.acquire() {
			return ol.link, ol.obj, nil
		}
		// SyncClosers 已关闭（文件句柄已关闭），或该路径上的文件已被替换，删除缓存条目，重新获取
		Cache.linkCache.DeleteKey(key)
	}

	fn := func() (*objWithLink, error) {
		file, err := GetUnwrap(ctx, storage, path)
		if err != nil {
			return nil, errors.WithMessage(err, "failed to get file")
		}
		if file.IsDir() {
			return nil, errors.WithStack(errs.NotFile)
		}

		link, err := storage.Link(ctx, file, args)
		if err != nil {
			return nil, errors.Wrapf(err, "failed get link")
		}

		// A storage that limits the connections per file has every connection to
		// the file counted by the download gate, whoever opens it (stream.FileGate).
		if link.Gate == nil && driver.DownloadConnectionsPerFile(storage) > 0 {
			link.Gate = stream.DownloadGate.ConnGate(
				stdpath.Join(storage.GetStorage().MountPath, path),
				func() int { return driver.DownloadConnectionsPerFile(storage) })
		}

		// Set up link refresher for automatic refresh on expiry during long downloads
		// This enables all download scenarios to handle link expiration gracefully
		if link.Refresher == nil {
			storageCopy := storage
			pathCopy := path
			argsCopy := args
			link.Refresher = func(refreshCtx context.Context) (*model.Link, model.Obj, error) {
				log.Infof("Refreshing download link for: %s", pathCopy)
				// Get fresh link directly from storage, bypassing cache
				file, err := GetUnwrap(refreshCtx, storageCopy, pathCopy)
				if err != nil {
					return nil, nil, errors.WithMessage(err, "failed to get file for refresh")
				}
				newLink, err := storageCopy.Link(refreshCtx, file, argsCopy)
				if err != nil {
					return nil, nil, errors.Wrapf(err, "failed to refresh link")
				}
				return newLink, file, nil
			}
		}

		ol, err := admitLink(link, file)
		if err != nil {
			return nil, err
		}
		if ol.policy.expiration != nil {
			Cache.linkCache.SetTypeWithTTL(key, typeKey, ol, *ol.policy.expiration)
		} else if ol.policy.requireReference || link.SyncClosers.Length() > 0 {
			// 链接持有需要释放的资源（文件句柄等），缓存与其生命周期绑定
			Cache.linkCache.SetTypeWithExpirable(key, typeKey, ol, &link.SyncClosers)
		} else {
			// 不需要引用计数（如云盘链接无过期时间），使用默认 TTL，多客户端复用
			Cache.linkCache.SetType(key, typeKey, ol)
		}
		return ol, nil
	}
	for {
		ol, err, _ := linkG.Do(key+"/"+typeKey, fn)
		if err != nil {
			return nil, nil, err
		}
		if ol.acquire() {
			return ol.link, ol.obj, nil
		}
	}
}

// Other api
func Other(ctx context.Context, storage driver.Driver, args model.FsOtherArgs) (any, error) {
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return nil, errors.WithMessagef(errs.StorageNotInit, "storage status: %s", StorageStatus(storage))
	}
	o, ok := storage.(driver.Other)
	if !ok {
		return nil, errs.NotImplement
	}
	obj, err := GetUnwrap(ctx, storage, args.Path)
	if err != nil {
		return nil, errors.WithMessagef(err, "failed to get obj")
	}
	return o.Other(ctx, model.OtherArgs{
		Obj:    obj,
		Method: args.Method,
		Data:   args.Data,
	})
}

var mkdirG singleflight.Group[any]

func MakeDir(ctx context.Context, storage driver.Driver, path string) error {
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", StorageStatus(storage))
	}
	path = utils.FixAndCleanPath(path)
	key := Key(storage, path)
	_, err, _ := mkdirG.Do(key, func() (any, error) {
		// check if dir exists
		f, err := Get(ctx, storage, path)
		if err == nil {
			if f.IsDir() {
				return nil, nil
			}
			return nil, errors.New("file exists")
		}
		if !errs.IsObjectNotFound(err) {
			return nil, errors.WithMessage(err, "failed to check if dir exists")
		}
		parentPath, dirName := stdpath.Split(path)
		if err = MakeDir(ctx, storage, parentPath); err != nil {
			return nil, errors.WithMessagef(err, "failed to make parent dir [%s]", parentPath)
		}
		parentDir, err := GetUnwrap(ctx, storage, parentPath)
		if err != nil {
			if errs.IsObjectNotFound(err) {
				// Retry once after a short delay (handles cloud storage API sync delay)
				log.Debugf("[op] parent dir [%s] not found immediately after creation, retrying...", parentPath)
				time.Sleep(100 * time.Millisecond)
				parentDir, err = GetUnwrap(ctx, storage, parentPath)
			}
			if err != nil {
				return nil, errors.WithMessagef(err, "failed to get parent dir [%s]", parentPath)
			}
		}
		if !parentDir.IsDir() {
			return nil, errs.NotFolder
		}
		if _, err := makeDirIn(ctx, storage, parentDir, parentPath, dirName); err != nil && !errs.IsObjectAlreadyExists(err) {
			return nil, err
		}
		return nil, nil
	})
	return err
}

// MakeDirIn creates dirName in parentDir, a directory the caller already
// resolved at parentPath, and returns what the driver made — the counterpart
// of PutInDir. It looks nothing up: the caller knows dirName isn't there, and
// a driver that refuses a duplicate name returns an error. The result is nil
// for a driver that doesn't report the new directory.
func MakeDirIn(ctx context.Context, storage driver.Driver, parentDir model.Obj, parentPath, dirName string) (model.Obj, error) {
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return nil, errors.WithMessagef(errs.StorageNotInit, "storage status: %s", StorageStatus(storage))
	}
	return makeDirIn(ctx, storage, parentDir, utils.FixAndCleanPath(parentPath), dirName)
}

func makeDirIn(ctx context.Context, storage driver.Driver, parentDir model.Obj, parentPath, dirName string) (model.Obj, error) {
	if model.ObjHasMask(parentDir, model.NoWrite) {
		return nil, errors.WithStack(errs.PermissionDenied)
	}
	var (
		newObj model.Obj
		err    error
	)
	switch s := storage.(type) {
	case driver.MkdirResult:
		newObj, err = s.MakeDir(ctx, parentDir, dirName)
	case driver.Mkdir:
		err = s.MakeDir(ctx, parentDir, dirName)
	default:
		return nil, errs.NotImplement
	}
	// An existing directory is still one the parent's cached listing should
	// have, so the cache is updated for it too; the error goes back to the
	// caller, which decides whether that's fine.
	if err != nil && !errs.IsObjectAlreadyExists(err) {
		return nil, errors.WithStack(err)
	}
	if storage.Config().NoCache {
		return newObj, err
	}
	if dirCache, exist := Cache.dirCache.Get(Key(storage, parentPath)); exist {
		cached := newObj
		if cached == nil {
			t := time.Now()
			cached = &model.Object{
				Name:     dirName,
				IsFolder: true,
				Modified: t,
				Ctime:    t,
				Mask:     model.Temp,
				HashInfo: utils.NewHashInfo(nil, ""),
			}
		}
		dirCache.UpdateObject("", wrapObjName(storage, cached))
	}
	return newObj, err
}

func Move(ctx context.Context, storage driver.Driver, srcPath, dstDirPath string) error {
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", StorageStatus(storage))
	}
	srcPath = utils.FixAndCleanPath(srcPath)
	if utils.PathEqual(srcPath, "/") {
		return errors.New("move root folder is not allowed")
	}
	srcDirPath := stdpath.Dir(srcPath)
	dstDirPath = utils.FixAndCleanPath(dstDirPath)
	if dstDirPath == srcDirPath {
		return errors.New("move in place")
	}
	srcRawObj, err := Get(ctx, storage, srcPath, true)
	if err != nil {
		return errors.WithMessage(err, "failed to get src object")
	}
	if model.ObjHasMask(srcRawObj, model.NoMove) {
		return errors.WithStack(errs.PermissionDenied)
	}
	srcObj := model.UnwrapObjName(srcRawObj)
	dstDir, err := GetUnwrap(ctx, storage, dstDirPath)
	if err != nil {
		return errors.WithMessage(err, "failed to get dst dir")
	}
	if model.ObjHasMask(dstDir, model.NoWrite) {
		return errors.WithStack(errs.PermissionDenied)
	}

	var newObj model.Obj
	switch s := storage.(type) {
	case driver.MoveResult:
		newObj, err = s.Move(ctx, srcObj, dstDir)
	case driver.Move:
		err = s.Move(ctx, srcObj, dstDir)
	default:
		err = errs.NotImplement
	}
	if err != nil {
		return errors.WithStack(err)
	}

	delRecentWrite(storage, recentWriteParent(ctx, storage, srcDirPath), srcRawObj.GetName())
	if newObj != nil {
		setRecentWrite(storage, dstDir, wrapObjName(storage, newObj))
	}
	srcKey := Key(storage, srcDirPath)
	dstKey := Key(storage, dstDirPath)
	if !srcRawObj.IsDir() {
		Cache.linkCache.DeleteKey(stdpath.Join(srcKey, srcRawObj.GetName()))
		Cache.linkCache.DeleteKey(stdpath.Join(dstKey, srcRawObj.GetName()))
	}
	if !storage.Config().NoCache {
		if cache, exist := Cache.dirCache.Get(srcKey); exist {
			if srcRawObj.IsDir() {
				Cache.deleteDirectoryTree(stdpath.Join(srcKey, srcRawObj.GetName()))
			}
			cache.RemoveObject(srcRawObj.GetName())
		}
		if cache, exist := Cache.dirCache.Get(dstKey); exist {
			if newObj == nil {
				newObj = &model.ObjWrapMask{Obj: srcRawObj, Mask: model.Temp}
			} else {
				newObj = wrapObjName(storage, newObj)
			}
			cache.UpdateObject(srcRawObj.GetName(), newObj)
		}
	}

	NotifyWritePath(storage, stdpath.Join(dstDirPath, srcObj.GetName()))
	if ctx.Value(conf.SkipHookKey) != nil || !needHandleObjsUpdateHook() {
		return nil
	}
	if !srcObj.IsDir() {
		go objsUpdateHook(context.WithoutCancel(ctx), storage, dstDirPath, false)
	} else {
		go objsUpdateHook(context.WithoutCancel(ctx), storage, stdpath.Join(dstDirPath, srcObj.GetName()), true)
	}
	return nil
}

func Rename(ctx context.Context, storage driver.Driver, srcPath, dstName string) error {
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", StorageStatus(storage))
	}
	srcPath = utils.FixAndCleanPath(srcPath)
	if utils.PathEqual(srcPath, "/") {
		return errors.New("rename root folder is not allowed")
	}
	srcRawObj, err := Get(ctx, storage, srcPath, true)
	if err != nil {
		return errors.WithMessage(err, "failed to get src object")
	}
	if model.ObjHasMask(srcRawObj, model.NoRename) {
		return errors.WithStack(errs.PermissionDenied)
	}
	oldName := srcRawObj.GetName()
	srcObj := model.UnwrapObjName(srcRawObj)

	var newObj model.Obj
	switch s := storage.(type) {
	case driver.RenameResult:
		newObj, err = s.Rename(ctx, srcObj, dstName)
	case driver.Rename:
		err = s.Rename(ctx, srcObj, dstName)
	default:
		return errs.NotImplement
	}
	if err != nil {
		return errors.WithStack(err)
	}

	// Rename has to resolve the parent to record the new name; Get(srcPath) above
	// just listed it, so this is a dir-cache hit unless the storage has NoCache.
	if srcDir := recentWriteParent(ctx, storage, stdpath.Dir(srcPath)); srcDir != nil {
		delRecentWrite(storage, srcDir, oldName)
	}
	if newObj != nil && newObj.GetID() != "" {
		if srcDir, _ := GetUnwrap(ctx, storage, stdpath.Dir(srcPath)); srcDir != nil {
			setRecentWrite(storage, srcDir, wrapObjName(storage, newObj))
		}
	}
	dirKey := Key(storage, stdpath.Dir(srcPath))
	if !srcRawObj.IsDir() {
		Cache.linkCache.DeleteKey(stdpath.Join(dirKey, oldName))
		Cache.linkCache.DeleteKey(stdpath.Join(dirKey, dstName))
	}
	if !storage.Config().NoCache {
		if cache, exist := Cache.dirCache.Get(dirKey); exist {
			if srcRawObj.IsDir() {
				Cache.deleteDirectoryTree(stdpath.Join(dirKey, oldName))
			}
			if newObj == nil {
				newObj = &model.ObjWrapMask{Obj: &model.ObjWrapName{Name: dstName, Obj: srcObj}, Mask: model.Temp}
			}
			newObj = wrapObjName(storage, newObj)
			cache.UpdateObject(oldName, newObj)
		}
	}

	dstDirPath := stdpath.Dir(srcPath)
	NotifyWritePath(storage, stdpath.Join(dstDirPath, dstName))
	if ctx.Value(conf.SkipHookKey) != nil || !needHandleObjsUpdateHook() {
		return nil
	}
	if !srcObj.IsDir() {
		go objsUpdateHook(context.WithoutCancel(ctx), storage, dstDirPath, false)
	} else {
		go objsUpdateHook(context.WithoutCancel(ctx), storage, stdpath.Join(dstDirPath, dstName), true)
	}
	return nil
}

// Copy Just copy file[s] in a storage
func Copy(ctx context.Context, storage driver.Driver, srcPath, dstDirPath string) error {
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", StorageStatus(storage))
	}
	srcPath = utils.FixAndCleanPath(srcPath)
	dstDirPath = utils.FixAndCleanPath(dstDirPath)
	if dstDirPath == stdpath.Dir(srcPath) {
		return errors.WithStack(errs.NotImplement)
	}
	srcRawObj, err := Get(ctx, storage, srcPath, true)
	if err != nil {
		return errors.WithMessage(err, "failed to get src object")
	}
	// if model.ObjHasMask(srcRawObj, model.NoCopy) {
	// 	return errors.WithStack(errs.PermissionDenied)
	// }
	srcObj := model.UnwrapObjName(srcRawObj)
	dstDir, err := GetUnwrap(ctx, storage, dstDirPath)
	if err != nil {
		return errors.WithMessage(err, "failed to get dst dir")
	}
	if model.ObjHasMask(dstDir, model.NoWrite) {
		return errors.WithStack(errs.PermissionDenied)
	}

	var newObj model.Obj
	switch s := storage.(type) {
	case driver.CopyResult:
		newObj, err = s.Copy(ctx, srcObj, dstDir)
	case driver.Copy:
		err = s.Copy(ctx, srcObj, dstDir)
	default:
		err = errs.NotImplement
	}
	if err != nil {
		return errors.WithStack(err)
	}

	dstKey := Key(storage, dstDirPath)
	if !srcRawObj.IsDir() {
		Cache.linkCache.DeleteKey(stdpath.Join(dstKey, srcRawObj.GetName()))
	}
	if !storage.Config().NoCache {
		if cache, exist := Cache.dirCache.Get(dstKey); exist {
			if newObj == nil {
				newObj = &model.ObjWrapMask{Obj: srcRawObj, Mask: model.Temp}
			} else {
				newObj = wrapObjName(storage, newObj)
			}
			cache.UpdateObject(srcRawObj.GetName(), newObj)
		}
	}

	NotifyWritePath(storage, stdpath.Join(dstDirPath, srcObj.GetName()))
	if ctx.Value(conf.SkipHookKey) != nil || !needHandleObjsUpdateHook() {
		return nil
	}
	if !srcObj.IsDir() {
		go objsUpdateHook(context.WithoutCancel(ctx), storage, dstDirPath, false)
	} else {
		go objsUpdateHook(context.WithoutCancel(ctx), storage, stdpath.Join(dstDirPath, srcObj.GetName()), true)
	}
	return nil
}

func Remove(ctx context.Context, storage driver.Driver, path string) error {
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", StorageStatus(storage))
	}
	path = utils.FixAndCleanPath(path)
	if utils.PathEqual(path, "/") {
		return errors.New("delete root folder is not allowed")
	}
	rawObj, err := Get(ctx, storage, path, true)
	if err != nil {
		// if object not found, it's ok
		if errs.IsObjectNotFound(err) {
			log.Debugf("%s have been removed", path)
			return nil
		}
		return errors.WithMessage(err, "failed to get object")
	}
	if model.ObjHasMask(rawObj, model.NoRemove) {
		return errors.WithStack(errs.PermissionDenied)
	}
	dirPath := stdpath.Dir(path)

	switch s := storage.(type) {
	case driver.Remove:
		err = s.Remove(ctx, model.UnwrapObjName(rawObj))
		if err == nil {
			delRecentWrite(storage, recentWriteParent(ctx, storage, dirPath), rawObj.GetName())
			Cache.removeDirectoryObject(storage, dirPath, rawObj)
		}
	default:
		return errs.NotImplement
	}
	return errors.WithStack(err)
}

func Put(ctx context.Context, storage driver.Driver, dstDirPath string, file model.FileStreamer, up driver.UpdateProgress) error {
	defer func() {
		if err := file.Close(); err != nil {
			log.Errorf("failed to close file streamer, %v", err)
		}
	}()
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", StorageStatus(storage))
	}
	// UrlTree PUT
	if storage.Config().OnlyIndices {
		var link string
		dstDirPath, link = urlTreeSplitLineFormPath(stdpath.Join(dstDirPath, file.GetName()))
		file = &stream.FileStream{Obj: &model.Object{Name: link}, Closers: utils.Closers{file}}
	}
	// if file exist and size = 0, delete it
	dstDirPath = utils.FixAndCleanPath(dstDirPath)
	dstPath := stdpath.Join(dstDirPath, file.GetName())
	tempName := file.GetName() + ".openlist_to_delete"
	tempPath := stdpath.Join(dstDirPath, tempName)
	fi, err := GetUnwrap(ctx, storage, dstPath)
	if err == nil {
		if fi.GetSize() == 0 {
			err = Remove(ctx, storage, dstPath)
			if err != nil {
				return errors.WithMessagef(err, "while uploading, failed remove existing file which size = 0")
			}
		} else if storage.Config().NoOverwriteUpload && ctx.Value(conf.SkipNoOverwriteKey) == nil {
			// try to rename old obj
			err = Rename(ctx, storage, dstPath, tempName)
			if err != nil {
				return err
			}
		} else {
			file.SetExist(fi)
		}
	}
	err = MakeDir(ctx, storage, dstDirPath)
	if err != nil && !errs.IsObjectAlreadyExists(err) {
		return errors.WithMessagef(err, "failed to make dir [%s]", dstDirPath)
	}
	parentDir, err := GetUnwrap(ctx, storage, dstDirPath)
	// this should not happen
	if err != nil {
		return errors.WithMessagef(err, "failed to get dir [%s]", dstDirPath)
	}
	if model.ObjHasMask(parentDir, model.NoWrite) {
		return errors.WithStack(errs.PermissionDenied)
	}
	err = PutInDir(ctx, storage, parentDir, dstDirPath, file, up)
	log.Debugf("put file [%s] done", file.GetName())
	if storage.Config().NoOverwriteUpload && fi != nil && fi.GetSize() > 0 {
		if err != nil {
			// upload failed, recover old obj
			err := Rename(ctx, storage, tempPath, file.GetName())
			if err != nil {
				log.Errorf("failed recover old obj: %+v", err)
			}
		} else {
			// upload success, remove old obj
			err = Remove(ctx, storage, tempPath)
		}
	}
	return errors.WithStack(err)
}

// PutInDir uploads file into parentDir, which the caller has already resolved
// (dstDirPath is parentDir's path inside storage). Unlike Put it looks nothing
// up: no existence check on the target, no MakeDir, no parent Get. It is for a
// caller that knows the target does not exist and holds the directory object;
// the caller also owns closing file.
func PutInDir(ctx context.Context, storage driver.Driver, parentDir model.Obj, dstDirPath string, file model.FileStreamer, up driver.UpdateProgress) error {
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", StorageStatus(storage))
	}
	if model.ObjHasMask(parentDir, model.NoWrite) {
		return errors.WithStack(errs.PermissionDenied)
	}
	dstDirPath = utils.FixAndCleanPath(dstDirPath)
	dstPath := stdpath.Join(dstDirPath, file.GetName())
	// if up is nil, set a default to prevent panic
	if up == nil {
		up = func(p float64) {}
	}

	// 如果小于0，则通过缓存获取完整大小，可能发生于流式上传
	if file.GetSize() < 0 {
		log.Warnf("file size < 0, try to get full size from cache")
		file.CacheFullAndWriter(nil, nil)
	}

	var (
		newObj model.Obj
		err    error
	)
	switch s := storage.(type) {
	case driver.PutResult:
		newObj, err = s.Put(ctx, parentDir, file, up)
	case driver.Put:
		err = s.Put(ctx, parentDir, file, up)
	default:
		return errs.NotImplement
	}
	if err == nil {
		Cache.linkCache.DeleteKey(Key(storage, dstPath))
		if newObj != nil {
			setRecentWrite(storage, parentDir, wrapObjName(storage, newObj))
		}
		if !storage.Config().NoCache {
			if cache, exist := Cache.dirCache.Get(Key(storage, dstDirPath)); exist {
				if newObj == nil {
					newObj = &model.Object{
						Name:     file.GetName(),
						Size:     file.GetSize(),
						Modified: file.ModTime(),
						Ctime:    file.CreateTime(),
						Mask:     model.Temp,
						HashInfo: utils.NewHashInfo(nil, ""),
					}
				}
				newObj = wrapObjName(storage, newObj)
				cache.UpdateObject(newObj.GetName(), newObj)
			}
		}

		NotifyWritePath(storage, dstPath)
		if ctx.Value(conf.SkipHookKey) == nil && needHandleObjsUpdateHook() {
			go objsUpdateHook(context.WithoutCancel(ctx), storage, dstDirPath, false)
		}
	}
	return err
}

func PutURL(ctx context.Context, storage driver.Driver, dstDirPath, dstName, url string) error {
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", StorageStatus(storage))
	}
	dstDirPath = utils.FixAndCleanPath(dstDirPath)
	dstPath := stdpath.Join(dstDirPath, dstName)

	if _, err := Get(ctx, storage, dstPath); err == nil {
		return errors.WithStack(errs.ObjectAlreadyExists)
	}
	err := MakeDir(ctx, storage, dstDirPath)
	if err != nil {
		return errors.WithMessagef(err, "failed to make dir [%s]", dstDirPath)
	}
	dstDir, err := GetUnwrap(ctx, storage, dstDirPath)
	if err != nil {
		return errors.WithMessagef(err, "failed to get dir [%s]", dstDirPath)
	}
	if model.ObjHasMask(dstDir, model.NoWrite) {
		return errors.WithStack(errs.PermissionDenied)
	}
	var newObj model.Obj
	switch s := storage.(type) {
	case driver.PutURLResult:
		newObj, err = s.PutURL(ctx, dstDir, dstName, url)
	case driver.PutURL:
		err = s.PutURL(ctx, dstDir, dstName, url)
	default:
		return errors.WithStack(errs.NotImplement)
	}
	if err == nil {
		Cache.linkCache.DeleteKey(Key(storage, dstPath))
		if !storage.Config().NoCache {
			if cache, exist := Cache.dirCache.Get(Key(storage, dstDirPath)); exist {
				if newObj == nil {
					t := time.Now()
					newObj = &model.Object{
						Name:     dstName,
						Modified: t,
						Ctime:    t,
						Mask:     model.Temp,
						HashInfo: utils.NewHashInfo(nil, ""),
					}
				}
				newObj = wrapObjName(storage, newObj)
				cache.UpdateObject(newObj.GetName(), newObj)
			}

			if ctx.Value(conf.SkipHookKey) == nil && needHandleObjsUpdateHook() {
				go objsUpdateHook(context.WithoutCancel(ctx), storage, dstDirPath, false)
			}
		}
		NotifyWritePath(storage, dstPath)
	}
	log.Debugf("put url [%s](%s) done", dstName, url)
	return errors.WithStack(err)
}

func GetDirectUploadTools(storage driver.Driver) []string {
	du, ok := storage.(driver.DirectUploader)
	if !ok {
		return nil
	}
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return nil
	}
	return du.GetDirectUploadTools()
}

func GetDirectUploadInfo(ctx context.Context, tool string, storage driver.Driver, dstDirPath, dstName string, fileSize int64, overwrite bool) (any, error) {
	du, ok := storage.(driver.DirectUploader)
	if !ok {
		return nil, errors.WithStack(errs.NotImplement)
	}
	if storage.Config().CheckStatus && StorageStatus(storage) != WORK {
		return nil, errors.WithMessagef(errs.StorageNotInit, "storage status: %s", StorageStatus(storage))
	}
	dstDirPath = utils.FixAndCleanPath(dstDirPath)
	dstPath := stdpath.Join(dstDirPath, dstName)
	var err error
	if !overwrite {
		_, err = Get(ctx, storage, dstPath)
		if err == nil {
			return nil, errors.WithStack(errs.ObjectAlreadyExists)
		}
		if !errs.IsObjectNotFound(err) {
			return nil, errors.WithMessage(err, "failed to check if object exists")
		}
	}
	err = MakeDir(ctx, storage, dstDirPath)
	if err != nil {
		return nil, errors.WithMessagef(err, "failed to make dir [%s]", dstDirPath)
	}
	dstDir, err := GetUnwrap(ctx, storage, dstDirPath)
	if err != nil {
		return nil, errors.WithMessagef(err, "failed to get dir [%s]", dstDirPath)
	}
	info, err := du.GetDirectUploadInfo(ctx, tool, dstDir, dstName, fileSize)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	return info, nil
}

func objsUpdateHook(ctx context.Context, storage driver.Driver, dirPath string, recursive bool) {
	files, err := List(ctx, storage, dirPath, model.ListArgs{SkipHook: true})
	if err != nil {
		return
	}
	if !recursive {
		HandleObjsUpdateHook(ctx, utils.GetFullPath(storage.GetStorage().MountPath, dirPath), files)
		return
	}
	var limiter *rate.Limiter
	if l, _ := GetSettingItemByKey(conf.HandleHookRateLimit); l != nil {
		if f, e := strconv.ParseFloat(l.Value, 64); e == nil && f > .0 {
			limiter = rate.NewLimiter(rate.Limit(f), 1)
		}
	}
	recursivelyObjsUpdateHook(ctx, storage, dirPath, files, limiter)
}
func recursivelyObjsUpdateHook(ctx context.Context, storage driver.Driver, dirPath string, files []model.Obj, limiter *rate.Limiter) {
	HandleObjsUpdateHook(ctx, utils.GetFullPath(storage.GetStorage().MountPath, dirPath), files)
	for _, f := range files {
		if utils.IsCanceled(ctx) {
			return
		}
		if !f.IsDir() {
			continue
		}
		dstPath := stdpath.Join(dirPath, f.GetName())
		if limiter != nil {
			if err := limiter.Wait(ctx); err != nil {
				return
			}
		}
		files, err := List(ctx, storage, dstPath, model.ListArgs{SkipHook: true})
		if err == nil {
			recursivelyObjsUpdateHook(ctx, storage, dstPath, files, limiter)
		}
	}
}

func needHandleObjsUpdateHook() bool {
	if len(objsUpdateHooks) < 1 {
		return false
	}
	needHandle, _ := GetSettingItemByKey(conf.HandleHookAfterWriting)
	return needHandle != nil && (needHandle.Value == "true" || needHandle.Value == "1")
}

func wrapObjsName(storage driver.Driver, objs []model.Obj) {
	if _, ok := storage.(driver.Getter); !ok {
		model.WrapObjsName(objs)
	}
}
func wrapObjName(storage driver.Driver, obj model.Obj) model.Obj {
	if _, ok := storage.(driver.Getter); !ok {
		return model.WrapObjName(obj)
	}
	return obj
}
