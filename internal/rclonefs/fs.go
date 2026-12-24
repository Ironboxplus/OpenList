// Package rclonefs exposes an OpenList mount path as an rclone backend, so
// rclone's sync, copy, bisync and check engines can run against any storage
// OpenList has mounted — in-process, with OpenList's own credentials, caches
// and per-storage rate limiters.
//
// Everything goes through internal/fs and internal/op by mount path; no
// driver is touched. The one place that needs care is Put: see NewPutStream.
package rclonefs

import (
	"context"
	"fmt"
	"io"
	stdpath "path"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	olfs "github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/pkg/errors"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

type rememberedDir struct {
	obj       model.Obj
	storageID uint
}

// Fs is an OpenList mount path seen as an rclone remote.
type Fs struct {
	root     string
	features *fs.Features
	// dirs maps a directory's full path to the object a driver needs as the
	// parent of a Put. It lives as long as the Fs (one job), unlike op's dir
	// cache which expires mid-job, and unlike op.Get which, on drivers with a
	// Getter, never caches the directory at all. Without it every uploaded
	// file costs two or three directory lookups on top of the upload.
	dirs  sync.Map // full path -> rememberedDir
	dirMu sync.Mutex
	// gone maps the full path of a directory this Fs removed or moved away to
	// the ID it had there, so that a listing which still shows it (a drive
	// that is slow to reflect a delete) isn't taken for the directory itself.
	gone sync.Map
	// knownMu guards made and listed.
	knownMu sync.Mutex
	// made holds the directories this Fs made itself. Nothing was in them
	// before, so a directory made below one goes in without listing it first
	// (one writer per tree: if another got there first the driver says the name
	// is taken, and the path is resolved the checked way).
	made map[string]struct{}
	// listed holds, for each directory that was there already, what one fresh
	// listing of it showed, by name: the next sibling to make looks there
	// instead of listing a parent of thousands of entries again.
	listed map[string]map[string][]model.Obj
	// observer, when set, is told about every finished Put on this Fs.
	observer func(Upload)
}

var (
	_ fs.Fs     = (*Fs)(nil)
	_ fs.Object = (*Object)(nil)
)

// NewFs returns an rclone Fs rooted at the OpenList mount path root. The root
// does not have to exist yet; rclone creates it on the first write.
func NewFs(ctx context.Context, root string, opts ...Option) (*Fs, error) {
	f := &Fs{
		root:   utils.FixAndCleanPath(root),
		made:   map[string]struct{}{},
		listed: map[string]map[string][]model.Obj{},
	}
	for _, o := range opts {
		o(f)
	}
	f.features = (&fs.Features{
		CanHaveEmptyDirectories: true,
	}).Fill(ctx, f)
	return f, nil
}

func (f *Fs) Name() string           { return "openlist" }
func (f *Fs) Root() string           { return f.root }
func (f *Fs) String() string         { return "openlist:" + f.root }
func (f *Fs) Features() *fs.Features { return f.features }
func (f *Fs) Hashes() hash.Set       { return hash.NewHashSet(hash.SHA1, hash.MD5) }
func (f *Fs) fullPath(remote string) string {
	return stdpath.Join(f.root, remote)
}

// Precision reports that modification times can't be set. Cloud drives like
// 115 keep their own upload time, so comparing mtimes would re-upload every
// file on every run; with this rclone compares size and hash instead.
func (f *Fs) Precision() time.Duration { return fs.ModTimeNotSupported }

// isNotFound covers both a missing object and a path no storage is mounted
// under — to rclone, either is "not there".
func isNotFound(err error) bool {
	return errs.IsObjectNotFound(err) || errors.Is(err, errs.StorageNotFound)
}

func (f *Fs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	full := f.fullPath(dir)
	key := utils.FixAndCleanPath(full)
	var storageID uint
	listArgs := &olfs.ListArgs{NoLog: true, Refresh: true, StorageID: &storageID}
	wasKnown := false
	if v, ok := f.dirs.Load(key); ok {
		rd := v.(rememberedDir)
		listArgs.KnownDir = rd.obj
		listArgs.KnownStorageID = rd.storageID
		wasKnown = true
	}
	// Fresh from the drive, as every rclone backend lists (caching is the VFS
	// layer's business, above the Fs): op's dir cache lives for the storage's
	// cache expiration and doesn't see what other processes wrote meanwhile, so
	// a cfs volume over this Fs would miss another node's new lease files and
	// log segments. Going through olfs.List preserves virtual mount entries,
	// ReqPath, and readability filters while KnownDir avoids a redundant Get.
	objs, err := olfs.List(ctx, full, listArgs)
	if err != nil && isNotFound(err) && wasKnown {
		f.forgetDir(full)
		storageID = 0
		objs, err = olfs.List(ctx, full, &olfs.ListArgs{NoLog: true, Refresh: true, StorageID: &storageID})
	}
	if err != nil {
		if isNotFound(err) {
			// Removed behind this Fs's back: nothing may be put in it now.
			f.forgetDir(full)
			return nil, fs.ErrorDirNotFound
		}
		if errors.Is(err, errs.NotFolder) {
			return nil, fs.ErrorIsFile
		}
		return nil, err
	}
	entries := make(fs.DirEntries, 0, len(objs))
	for _, obj := range objs {
		remote := stdpath.Join(dir, obj.GetName())
		if obj.IsDir() {
			if storageID != 0 {
				childFull := stdpath.Join(full, obj.GetName())
				f.rememberDir(childFull, storageID, obj)
			}
			entries = append(entries, fs.NewDir(remote, obj.ModTime()))
			continue
		}
		entries = append(entries, f.newObject(remote, obj))
	}
	return entries, nil
}

func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	full := f.fullPath(remote)
	var (
		obj model.Obj
		err error
	)
	if storage, actualPath, serr := op.GetStorageAndActualPath(full); serr == nil && actualPath != "/" {
		obj, err = op.GetFile(ctx, storage, actualPath)
	} else {
		obj, err = olfs.Get(ctx, full, &olfs.GetArgs{NoLog: true})
	}
	if err != nil {
		if isNotFound(err) {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}
	if obj.IsDir() {
		return nil, fs.ErrorIsDir
	}
	return f.newObject(remote, obj), nil
}

func (f *Fs) newObject(remote string, obj model.Obj) *Object {
	return &Object{
		fs:      f,
		remote:  remote,
		size:    obj.GetSize(),
		modTime: obj.ModTime(),
		hashes:  obj.GetHash(),
	}
}

// rememberDir records dir for Put and List. Virtual objects (a mount point
// seen from its parent) carry no driver ID, so they can't be a Put/List parent;
// nor can a directory this Fs removed that a cache or the drive still shows.
func (f *Fs) rememberDir(full string, storageID uint, obj model.Obj) {
	if !obj.IsDir() || model.ObjHasMask(obj, model.Virtual) || storageID == 0 || f.isGone(full, obj) {
		return
	}
	f.dirs.Store(utils.FixAndCleanPath(full), rememberedDir{
		obj:       model.UnwrapObjName(obj),
		storageID: storageID,
	})
}

// buryDir records that dir, which forgetDir returned for full, is no longer
// there, and evicts any concurrent List re-insertion of the same dead ID.
func (f *Fs) buryDir(full string, dir model.Obj) {
	if dir != nil && dir.GetID() != "" {
		key := utils.FixAndCleanPath(full)
		f.gone.Store(key, dir.GetID())
		if v, ok := f.dirs.Load(key); ok && v.(rememberedDir).obj.GetID() == dir.GetID() {
			f.dirs.Delete(key)
		}
	}
}

// isGone reports whether obj, listed at full, is a directory this Fs removed
// or moved away from there.
func (f *Fs) isGone(full string, obj model.Obj) bool {
	id, ok := f.gone.Load(utils.FixAndCleanPath(full))
	return ok && obj.GetID() != "" && obj.GetID() == id.(string)
}

// within reports whether p is full or below it.
func within(p, full string) bool {
	return p == full || strings.HasPrefix(p, strings.TrimSuffix(full, "/")+"/")
}

// forgetDir drops dir and everything remembered below it, and returns what
// was remembered for dir itself, if anything. What was listed of its parent
// may be out of date too.
func (f *Fs) forgetDir(full string) model.Obj {
	full = utils.FixAndCleanPath(full)
	var dir model.Obj
	f.dirs.Range(func(k, v any) bool {
		if p := k.(string); within(p, full) {
			if p == full {
				dir = v.(rememberedDir).obj
			}
			f.dirs.Delete(k)
		}
		return true
	})
	f.knownMu.Lock()
	defer f.knownMu.Unlock()
	for p := range f.made {
		if within(p, full) {
			delete(f.made, p)
		}
	}
	for p := range f.listed {
		if within(p, full) {
			delete(f.listed, p)
		}
	}
	delete(f.listed, stdpath.Dir(full))
	return dir
}

func (f *Fs) isMade(key string) bool {
	f.knownMu.Lock()
	defer f.knownMu.Unlock()
	_, ok := f.made[key]
	return ok
}

func (f *Fs) markMade(key string) {
	f.knownMu.Lock()
	defer f.knownMu.Unlock()
	f.made[key] = struct{}{}
}

func (f *Fs) forgetListing(key string) {
	f.knownMu.Lock()
	defer f.knownMu.Unlock()
	delete(f.listed, key)
}

// listParent returns what is in the directory parent at parentKey by name,
// from the one fresh listing this Fs took of it, or takes it now. Fresh, not
// op's dir cache: a directory deleted since it was cached must not be handed
// out as the parent of new files.
func (f *Fs) listParent(ctx context.Context, storage driver.Driver, parent model.Obj, parentKey, parentActual string) (map[string][]model.Obj, error) {
	f.knownMu.Lock()
	byName, ok := f.listed[parentKey]
	f.knownMu.Unlock()
	if ok {
		return byName, nil
	}
	objs, err := op.ListIn(ctx, storage, parent, parentActual, model.ListArgs{Refresh: true})
	if err != nil {
		return nil, err
	}
	byName = make(map[string][]model.Obj, len(objs))
	for _, o := range objs {
		byName[o.GetName()] = append(byName[o.GetName()], o)
	}
	f.knownMu.Lock()
	f.listed[parentKey] = byName
	f.knownMu.Unlock()
	return byName, nil
}

// Put is only called by rclone for a destination that does not exist, so it
// goes straight to the driver; Object.Update takes the checked path.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	return f.upload(ctx, in, src, false)
}

func (f *Fs) upload(ctx context.Context, in io.Reader, src fs.ObjectInfo, exists bool) (fs.Object, error) {
	remote := src.Remote()
	obj, read, err := f.put(ctx, in, src, exists)
	if f.observer != nil {
		f.observer(Upload{Remote: remote, Size: src.Size(), SourceRead: read, Err: err})
	}
	if err != nil {
		return nil, err
	}
	return obj, nil
}

func (f *Fs) put(ctx context.Context, in io.Reader, src fs.ObjectInfo, exists bool) (*Object, int64, error) {
	remote := src.Remote()
	full := f.fullPath(remote)
	dir, name := stdpath.Split(full)
	file, read, err := newPutStream(ctx, in, src, name)
	if err != nil {
		return nil, 0, err
	}
	storage, actualDir, err := op.GetStorageAndActualPath(dir)
	if err != nil {
		_ = file.Close()
		return nil, 0, errors.WithMessage(err, "failed get storage")
	}
	if storage.Config().NoUpload {
		_ = file.Close()
		return nil, 0, errors.WithStack(errs.UploadNotSupported)
	}
	// Remember what we already know about the content before the stream is
	// closed: a driver that doesn't return the new object leaves only a
	// hashless placeholder in the dir cache.
	known := file.GetHash()
	if !exists {
		if parent, err := f.ensureDirFor(ctx, dir, storage, actualDir); err == nil {
			defer func() {
				if err := file.Close(); err != nil {
					fs.Logf(f, "close upload stream: %v", err)
				}
			}()
			if err := op.PutInDir(ctx, storage, parent, actualDir, file, nil); err != nil {
				// An upload that failed after landing on the drive would leave op's
				// dirCache stale without the new file, causing a retry's NewObject
				// lookup to miss and duplicate it on drives like 115.
				op.Cache.DeleteDirectory(storage, utils.FixAndCleanPath(actualDir))
				// The directory may be what failed (removed behind this
				// Fs's back): the next Put resolves it afresh, and if it is
				// gone, not to the same one.
				f.dropFailedDir(ctx, storage, dir, actualDir, parent, err)
				return nil, read.Load(), err
			}
			// Everything about the new object is already known; asking the
			// drive for it again would cost another lookup per file.
			return &Object{fs: f, remote: remote, size: src.Size(), modTime: src.ModTime(ctx), hashes: known}, read.Load(), nil
		}
	}
	if err := op.Put(ctx, storage, actualDir, file, nil); err != nil {
		return nil, read.Load(), err
	}
	o, err := f.NewObject(ctx, remote)
	if err != nil {
		return nil, read.Load(), fmt.Errorf("uploaded %s but can't find it: %w", full, err)
	}
	obj := o.(*Object)
	if obj.hashes.GetHash(utils.SHA1) == "" && obj.hashes.GetHash(utils.MD5) == "" {
		obj.hashes = known
	}
	return obj, read.Load(), nil
}

// ensureDir makes sure the directory at full exists and returns its object,
// from dirs when it is there. Transfers run in parallel and all miss at the
// start of a job, as does rclone's own Mkdir, so the miss path is serialised:
// the first caller resolves the directory, the rest find it in dirs.
//
// A miss is resolved the way rclone's lib/dircache does it: the parent comes
// from dirs (or is resolved the same way), one fresh listing of the parent
// says whether the directory is there, and if not it is made in the parent,
// whose object the driver needs anyway. A new directory costs a listing and a
// MakeDir; op.MakeDir would look the path and its parent up two or three
// times more, every one a rate-limit slot on drives like 115.
func (f *Fs) ensureDir(ctx context.Context, full string) (model.Obj, error) {
	key := utils.FixAndCleanPath(full)
	storage, actualDir, err := op.GetStorageAndActualPath(key)
	if err != nil {
		return nil, errors.WithMessage(err, "failed get storage")
	}
	return f.ensureDirFor(ctx, key, storage, actualDir)
}

func (f *Fs) ensureDirFor(ctx context.Context, full string, storage driver.Driver, actualDir string) (model.Obj, error) {
	key := utils.FixAndCleanPath(full)
	wantID := storage.GetStorage().ID
	if v, ok := f.dirs.Load(key); ok {
		if rd := v.(rememberedDir); rd.storageID == wantID {
			return rd.obj, nil
		}
	}
	f.dirMu.Lock()
	defer f.dirMu.Unlock()
	return f.ensureDirLocked(ctx, key, storage, actualDir)
}

func (f *Fs) ensureDirLocked(ctx context.Context, key string, storage driver.Driver, actualDir string) (model.Obj, error) {
	wantID := storage.GetStorage().ID
	if v, ok := f.dirs.Load(key); ok {
		if rd := v.(rememberedDir); rd.storageID == wantID {
			return rd.obj, nil
		}
	}
	obj, ok, err := f.makeInParent(ctx, storage, key, actualDir)
	if err != nil && (errors.Is(err, errs.NotFolder) || errors.Is(err, errs.PermissionDenied) || ctx.Err() != nil) {
		return nil, err
	}
	if !ok || err != nil {
		// The root of a storage, a parent on another storage, or something
		// the parent's listing or the driver objected to (a parent deleted
		// behind this Fs's back, a name another writer just took): resolve
		// the path the checked way, with nothing remembered below the parent.
		if err != nil {
			fs.Debugf(f, "resolve %s in its parent: %v; looking the path up instead", key, err)
		}
		if obj, err = f.makeChecked(ctx, storage, actualDir); err != nil {
			return nil, err
		}
		// The checked lookup found the directory at key: whoever put it there,
		// it isn't the one this Fs removed, even if a drive whose IDs are paths
		// gives it the same ID.
		f.gone.Delete(key)
	}
	f.rememberDir(key, wantID, obj)
	return obj, nil
}

// makeInParent finds or makes the directory at key in its parent. ok is false
// when key can't be resolved that way: it is the root of its storage, or its
// parent is on another storage (a mount point).
func (f *Fs) makeInParent(ctx context.Context, storage driver.Driver, key, actualDir string) (obj model.Obj, ok bool, err error) {
	if actualDir == "/" {
		return nil, false, nil
	}
	parentKey, name := stdpath.Dir(key), stdpath.Base(key)
	parentStorage, parentActual, err := op.GetStorageAndActualPath(parentKey)
	if err != nil || parentStorage.GetStorage() != storage.GetStorage() {
		return nil, false, nil
	}
	parent, err := f.ensureDirLocked(ctx, parentKey, storage, parentActual)
	if err != nil {
		return nil, true, err
	}
	// A directory this Fs made holds nothing yet; any other is listed, once.
	if !f.isMade(parentKey) {
		byName, err := f.listParent(ctx, storage, parent, parentKey, parentActual)
		if err != nil {
			return nil, true, f.parentFailed(ctx, storage, parentKey, parentActual, parent, err)
		}
		var file model.Obj
		for _, o := range byName[name] {
			if f.isGone(key, o) {
				continue
			}
			if o.IsDir() {
				return model.UnwrapObjName(o), true, nil
			}
			file = o
		}
		if file != nil {
			return nil, true, errors.WithStack(errs.NotFolder)
		}
	}
	if obj, err = op.MakeDirIn(ctx, storage, parent, parentActual, name); err != nil {
		return nil, true, f.parentFailed(ctx, storage, parentKey, parentActual, parent, err)
	}
	// Made just now: whatever was removed from here before, this is not it,
	// even on a drive whose IDs are paths.
	f.gone.Delete(key)
	if obj == nil {
		// The driver doesn't report what it made.
		if obj, err = op.GetUnwrap(ctx, storage, actualDir); err != nil {
			return nil, true, err
		}
	}
	f.markMade(key)
	return obj, true, nil
}

// parentFailed is told that listing the remembered directory parent, or
// making a directory in it, failed with err, and returns err. For a name
// another writer took, only what was listed of the parent is out of date.
// Otherwise the parent may have been removed behind this Fs's back, so it is
// forgotten, and if it is gone, its ID isn't taken from a listing again.
func (f *Fs) parentFailed(ctx context.Context, storage driver.Driver, parentKey, parentActual string, parent model.Obj, err error) error {
	if errs.IsObjectAlreadyExists(err) {
		f.forgetListing(parentKey)
		return err
	}
	f.dropFailedDir(ctx, storage, parentKey, parentActual, parent, err)
	return err
}

// dropFailedDir forgets dir, at full (actual on its storage), which an
// operation in it failed with err for, unless err is ObjectNotFound and dir is
// still there: drivers also say that when a new file can't be found after the
// upload, which is no reason to stop using the directory. If dir is gone, its
// ID isn't taken from a listing again.
func (f *Fs) dropFailedDir(ctx context.Context, storage driver.Driver, full, actual string, dir model.Obj, err error) {
	if !errs.IsObjectNotFound(err) {
		f.forgetDir(full)
		return
	}
	// Not from op's dir cache, which may still show it.
	op.Cache.DeleteDirectory(storage, stdpath.Dir(utils.FixAndCleanPath(actual)))
	cur, getErr := op.GetUnwrap(ctx, storage, actual)
	switch {
	case getErr == nil && cur.IsDir() && cur.GetID() == dir.GetID():
		return
	case getErr == nil || errs.IsObjectNotFound(getErr):
		f.forgetDir(full)
		f.buryDir(full, dir)
	default:
		f.forgetDir(full)
	}
}

// makeChecked makes the directory with op.MakeDir, which looks the path and
// its parents up first, and returns it.
func (f *Fs) makeChecked(ctx context.Context, storage driver.Driver, actualDir string) (model.Obj, error) {
	if err := op.MakeDir(ctx, storage, actualDir); err != nil && !errs.IsObjectAlreadyExists(err) {
		return nil, err
	}
	obj, err := op.GetUnwrap(ctx, storage, actualDir)
	if err != nil {
		return nil, err
	}
	if !obj.IsDir() {
		return nil, errors.WithStack(errs.NotFolder)
	}
	return obj, nil
}

func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	_, err := f.ensureDir(ctx, f.fullPath(dir))
	return err
}

func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	entries, err := f.List(ctx, dir)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fs.ErrorDirectoryNotEmpty
	}
	full := f.fullPath(dir)
	known := f.forgetDir(full)
	if err := olfs.Remove(ctx, full); err != nil {
		return err
	}
	f.buryDir(full, known)
	return nil
}
