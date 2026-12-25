package op

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/generic_sync"
	"github.com/OpenListTeam/OpenList/v4/pkg/singleflight"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
)

// Although the driver type is stored,
// there is a storage in each driver,
// so it should actually be a storage, just wrapped by the driver
var storagesMap generic_sync.MapOf[string, driver.Driver]

// storageLiveStatus holds transient status overrides (such as RELOADING or a
// Drop error) keyed by live driver instance so readers never race with
// mutations of driver.GetStorage().Status while the driver is in storagesMap.
var storageLiveStatus sync.Map

// storageOpLocks serializes lifecycle mutations (Enable, Disable, Update,
// Delete) per storage ID so concurrent callers cannot double-Drop or interleave.
var storageOpLocks sync.Map

func lockStorageOp(id uint) func() {
	v, _ := storageOpLocks.LoadOrStore(id, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func setStorageLiveStatus(d driver.Driver, status string) {
	if d != nil {
		storageLiveStatus.Store(d, status)
	}
}

func clearStorageLiveStatus(d driver.Driver) {
	if d != nil {
		storageLiveStatus.Delete(d)
	}
}

func formatStorageErr(storageDriver driver.Driver, err error) string {
	if err == nil {
		return ""
	}
	if IsUseOnlineAPI(storageDriver) {
		return utils.SanitizeHTML(err.Error())
	}
	return err.Error()
}

// StorageStatus returns the current observable status of a live driver,
// consulting any thread-safe transient override (e.g. RELOADING) first.
func StorageStatus(d driver.Driver) string {
	if d == nil {
		return ""
	}
	if v, ok := storageLiveStatus.Load(d); ok {
		return v.(string)
	}
	if st := d.GetStorage(); st != nil {
		return st.Status
	}
	return ""
}

func GetAllStorages() []driver.Driver {
	return storagesMap.Values()
}

func HasStorage(mountPath string) bool {
	return storagesMap.Has(utils.FixAndCleanPath(mountPath))
}

func GetStorageByMountPath(mountPath string) (driver.Driver, error) {
	mountPath = utils.FixAndCleanPath(mountPath)
	storageDriver, ok := storagesMap.Load(mountPath)
	if !ok {
		return nil, errors.Errorf("no mount path for an storage is: %s", mountPath)
	}
	return storageDriver, nil
}

// CreateStorage Save the storage to database so storage can get an id
// then instantiate corresponding driver and save it in memory
func CreateStorage(ctx context.Context, storage model.Storage) (uint, error) {
	storage.Modified = time.Now()
	storage.MountPath = utils.FixAndCleanPath(storage.MountPath)
	var err error
	// check driver first
	driverName := storage.Driver
	driverNew, err := GetDriver(driverName)
	if err != nil {
		return 0, errors.WithMessage(err, "failed get driver new")
	}
	storageDriver := driverNew()
	// insert storage to database
	err = db.CreateStorage(&storage)
	if err != nil {
		return storage.ID, errors.WithMessage(err, "failed create storage in database")
	}
	// already has an id
	err = initStorage(ctx, storage, storageDriver)
	go callStorageHooks("add", storageDriver)
	if err != nil {
		return storage.ID, errors.Wrap(err, "failed init storage but storage is already created")
	}
	log.Debugf("storage %+v is created", storageDriver)
	return storage.ID, nil
}

// LoadStorage load exist storage in db to memory
func LoadStorage(ctx context.Context, storage model.Storage) error {
	storage.MountPath = utils.FixAndCleanPath(storage.MountPath)
	// check driver first
	driverName := storage.Driver
	driverNew, err := GetDriver(driverName)
	if err != nil {
		return errors.WithMessage(err, "failed get driver new")
	}
	storageDriver := driverNew()

	err = initStorage(ctx, storage, storageDriver)
	go callStorageHooks("add", storageDriver)
	log.Debugf("storage %+v is created", storageDriver)
	return err
}

func getCurrentGoroutineStack() string {
	buf := make([]byte, 1<<16)
	n := runtime.Stack(buf, false)
	return string(buf[:n])
}

// initStorage initialize the driver and store to storagesMap
func initStorage(ctx context.Context, storage model.Storage, storageDriver driver.Driver) (err error) {
	storageDriver.SetStorage(storage)
	driverStorage := storageDriver.GetStorage()
	defer func() {
		if err := recover(); err != nil {
			errInfo := fmt.Sprintf("[panic] err: %v\nstack: %s\n", err, getCurrentGoroutineStack())
			log.Errorf("panic init storage: %s", errInfo)
			driverStorage.SetStatus(errInfo)
			clearStorageLiveStatus(storageDriver)
			MustSaveDriverStorage(storageDriver)
			storagesMap.Store(driverStorage.MountPath, storageDriver)
		}
	}()
	// Unmarshal Addition
	err = utils.Json.UnmarshalFromString(driverStorage.Addition, storageDriver.GetAddition())
	if err == nil {
		if ref, ok := storageDriver.(driver.Reference); ok {
			if strings.HasPrefix(driverStorage.Remark, "ref:/") {
				refMountPath := driverStorage.Remark
				i := strings.Index(refMountPath, "\n")
				if i > 0 {
					refMountPath = refMountPath[4:i]
				} else {
					refMountPath = refMountPath[4:]
				}
				var refStorage driver.Driver
				refStorage, err = GetStorageByMountPath(refMountPath)
				if err != nil {
					err = fmt.Errorf("ref: %w", err)
				} else {
					err = ref.InitReference(refStorage)
					if err != nil && errs.IsNotSupportError(err) {
						err = fmt.Errorf("ref: storage is not %s", storageDriver.Config().Name)
					}
				}
			}
		}
	}
	if err == nil {
		err = storageDriver.Init(ctx)
	}
	if err != nil {
		if IsUseOnlineAPI(storageDriver) {
			driverStorage.SetStatus(utils.SanitizeHTML(err.Error()))
		} else {
			driverStorage.SetStatus(err.Error())
		}
		err = errors.Wrap(err, "failed init storage")
	} else {
		driverStorage.SetStatus(WORK)
	}
	// Clear any transient RELOADING override only after final status is written
	// on driverStorage, so readers never observe a stale "work" flash or race
	// while Drop/Init is running.
	clearStorageLiveStatus(storageDriver)
	// Put it in the map last: whoever finds it there must see the final status,
	// not the one stored in the database by the previous run.
	storagesMap.Store(driverStorage.MountPath, storageDriver)
	MustSaveDriverStorage(storageDriver)
	return err
}

func IsUseOnlineAPI(storageDriver driver.Driver) bool {
	v := reflect.ValueOf(storageDriver.GetAddition())
	if v.Kind() == reflect.Ptr {
		v = v.Elem()
	}
	if !v.IsValid() || v.Kind() != reflect.Struct {
		return false
	}
	field_v := v.FieldByName("UseOnlineAPI")
	if !field_v.IsValid() {
		return false
	}
	if field_v.Kind() != reflect.Bool {
		return false
	}
	return field_v.Bool()
}

func EnableStorage(ctx context.Context, id uint) error {
	unlock := lockStorageOp(id)
	defer unlock()
	storage, err := db.GetStorageById(id)
	if err != nil {
		return errors.WithMessage(err, "failed get storage")
	}
	if !storage.Disabled {
		return errors.Errorf("this storage have enabled")
	}
	storage.Disabled = false
	storage.SetStatus(RELOADING)
	err = db.UpdateStorage(storage)
	if err != nil {
		return errors.WithMessage(err, "failed update storage in db")
	}
	err = LoadStorage(ctx, *storage)
	if err != nil {
		return errors.WithMessage(err, "failed load storage")
	}
	return nil
}

func DisableStorage(ctx context.Context, id uint) error {
	unlock := lockStorageOp(id)
	defer unlock()
	storage, err := db.GetStorageById(id)
	if err != nil {
		return errors.WithMessage(err, "failed get storage")
	}
	if storage.Disabled {
		return errors.Errorf("this storage have disabled")
	}
	storageDriver, err := GetStorageByMountPath(storage.MountPath)
	if err != nil {
		return errors.WithMessage(err, "failed get storage driver")
	}
	setStorageLiveStatus(storageDriver, RELOADING)
	_ = db.UpdateStorageStatus(storage.ID, RELOADING)
	// drop the storage in the driver
	if err := storageDriver.Drop(ctx); err != nil {
		errStatus := formatStorageErr(storageDriver, err)
		setStorageLiveStatus(storageDriver, errStatus)
		_ = db.UpdateStorageStatus(storage.ID, errStatus)
		go callStorageHooks("update", storageDriver)
		return errors.Wrap(err, "failed drop storage")
	}
	// delete the storage in the memory before clearing the transient live status
	// override so a dropped driver can never briefly flash "work" again.
	storage.Disabled = true
	storage.SetStatus(DISABLED)
	err = db.UpdateStorage(storage)
	if err != nil {
		errStatus := formatStorageErr(storageDriver, err)
		setStorageLiveStatus(storageDriver, errStatus)
		return errors.WithMessage(err, "failed update storage in db")
	}
	storagesMap.Delete(storage.MountPath)
	clearStorageLiveStatus(storageDriver)
	go callStorageHooks("del", storageDriver)
	return nil
}

// UpdateStorage update storage
// get old storage first
// drop the storage then reinitialize
func UpdateStorage(ctx context.Context, storage model.Storage) error {
	unlock := lockStorageOp(storage.ID)
	defer unlock()
	oldStorage, err := db.GetStorageById(storage.ID)
	if err != nil {
		return errors.WithMessage(err, "failed get old storage")
	}
	if oldStorage.Driver != storage.Driver {
		return errors.Errorf("driver cannot be changed")
	}
	storage.Modified = time.Now()
	storage.MountPath = utils.FixAndCleanPath(storage.MountPath)

	// Previously disabled storages have no live driver to drop.
	if oldStorage.Disabled {
		if storage.Disabled {
			storage.SetStatus(DISABLED)
			callStoragePreSaveHooks(storage)
			if err := db.UpdateStorage(&storage); err != nil {
				return errors.WithMessage(err, "failed update storage in database")
			}
			return nil
		}
		storage.SetStatus(RELOADING)
		callStoragePreSaveHooks(storage)
		if err := db.UpdateStorage(&storage); err != nil {
			return errors.WithMessage(err, "failed update storage in database")
		}
		return LoadStorage(ctx, storage)
	}

	storageDriver, err := GetStorageByMountPath(oldStorage.MountPath)
	if err != nil {
		return errors.WithMessage(err, "failed get storage driver")
	}
	// Mark the live driver and DB reloading before Drop without altering
	// MountPath in DB or storagesMap yet, so a failed Drop never orphans the mount.
	setStorageLiveStatus(storageDriver, RELOADING)
	_ = db.UpdateStorageStatus(oldStorage.ID, RELOADING)
	// Storage settings may change which objects are exposed at the same mount
	// path, so cached entries must be discarded before reinitializing the driver.
	Cache.DeleteDirectoryTree(storageDriver, "/")
	Cache.InvalidateStorageDetails(storageDriver)

	if err := storageDriver.Drop(ctx); err != nil {
		errStatus := formatStorageErr(storageDriver, err)
		setStorageLiveStatus(storageDriver, errStatus)
		_ = db.UpdateStorageStatus(oldStorage.ID, errStatus)
		go callStorageHooks("update", storageDriver)
		return errors.Wrapf(err, "failed drop storage")
	}

	if storage.Disabled {
		storagesMap.Delete(oldStorage.MountPath)
		clearStorageLiveStatus(storageDriver)
		storage.SetStatus(DISABLED)
		callStoragePreSaveHooks(storage)
		if err := db.UpdateStorage(&storage); err != nil {
			return errors.WithMessage(err, "failed update storage in database")
		}
		go callStorageHooks("del", storageDriver)
		return nil
	}

	storage.SetStatus(RELOADING)
	callStoragePreSaveHooks(storage)
	if err := db.UpdateStorage(&storage); err != nil {
		errStatus := formatStorageErr(storageDriver, err)
		setStorageLiveStatus(storageDriver, errStatus)
		_ = db.UpdateStorageStatus(oldStorage.ID, errStatus)
		return errors.WithMessage(err, "failed update storage in database")
	}
	if oldStorage.MountPath != storage.MountPath {
		storagesMap.Delete(oldStorage.MountPath)
	}
	// Keep RELOADING in storageLiveStatus throughout initStorage; initStorage
	// clears it once the final status has been recorded on driverStorage.
	err = initStorage(ctx, storage, storageDriver)
	go callStorageHooks("update", storageDriver)
	log.Debugf("storage %+v is update", storageDriver)
	return err
}

func DeleteStorageById(ctx context.Context, id uint) error {
	unlock := lockStorageOp(id)
	defer unlock()
	storage, err := db.GetStorageById(id)
	if err != nil {
		return errors.WithMessage(err, "failed get storage")
	}
	var dropErr error = nil
	if !storage.Disabled {
		storageDriver, err := GetStorageByMountPath(storage.MountPath)
		if err != nil {
			return errors.WithMessage(err, "failed get storage driver")
		}
		setStorageLiveStatus(storageDriver, RELOADING)
		_ = db.UpdateStorageStatus(storage.ID, RELOADING)
		// drop the storage in the driver
		if err := storageDriver.Drop(ctx); err != nil {
			dropErr = errors.Wrapf(err, "failed drop storage")
		}
		// delete the storage in the memory before clearing live status
		storagesMap.Delete(storage.MountPath)
		clearStorageLiveStatus(storageDriver)
		Cache.DeleteDirectoryTree(storageDriver, "/")
		Cache.InvalidateStorageDetails(storageDriver)
		go callStorageHooks("del", storageDriver)
	}
	// delete the storage in the database
	if err := db.DeleteStorageById(id); err != nil {
		return errors.WithMessage(err, "failed delete storage in database")
	}
	return dropErr
}

// MustSaveDriverStorage call from specific driver
func MustSaveDriverStorage(driver driver.Driver) {
	err := saveDriverStorage(driver)
	if err != nil {
		log.Errorf("failed save driver storage: %s", err)
	}
}

// Retrying is required because several drivers persist rotating credentials
// here (115 Open, PikPak, OneDrive...). The server invalidates the previous
// token as soon as a new one is issued, so a lost write leaves the storage with
// a permanently unusable token once the process restarts.
const (
	storageSaveAttempts  = 5
	storageSaveBaseDelay = 200 * time.Millisecond
)

func isTransientDBError(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database table is locked")
}

func updateStorageWithRetry(storage *model.Storage) error {
	var err error
	delay := storageSaveBaseDelay
	for attempt := 0; attempt < storageSaveAttempts; attempt++ {
		if err = db.UpdateStorage(storage); err == nil {
			return nil
		}
		if !isTransientDBError(err) {
			return err
		}
		if attempt < storageSaveAttempts-1 {
			time.Sleep(delay)
			delay *= 2
		}
	}
	return err
}

func saveDriverStorage(driver driver.Driver) error {
	storage := driver.GetStorage()
	if storage == nil || storage.ID == 0 {
		return errors.New("refuse to save ephemeral storage without database id")
	}
	if StorageStatus(driver) == RELOADING {
		return nil
	}
	addition := driver.GetAddition()
	str, err := utils.Json.MarshalToString(addition)
	if err != nil {
		return errors.Wrap(err, "error while marshal addition")
	}
	storage.Addition = str
	callStoragePreSaveHooks(*storage)
	err = updateStorageWithRetry(storage)
	if err != nil {
		return errors.WithMessage(err, "failed update storage in database")
	}
	// A driver persisting its own state is the canonical "token refreshed /
	// rotated" moment. Fire the storage hook so listeners (e.g. cluster sync)
	// can propagate the fresh credentials to peer nodes. Cluster sync dedups by
	// content hash, so unchanged saves cause no churn.
	go callStorageHooks("update", driver)
	return nil
}

// getStoragesByPath get storage by longest match path, contains balance storage.
// for example, there is /a/b,/a/c,/a/d/e,/a/d/e.balance
// getStoragesByPath(/a/d/e/f) => /a/d/e,/a/d/e.balance
func getStoragesByPath(path string) []driver.Driver {
	storages := make([]driver.Driver, 0)
	curSlashCount := 0
	storagesMap.Range(func(mountPath string, value driver.Driver) bool {
		mountPath = utils.GetActualMountPath(mountPath)
		// is this path
		if utils.IsSubPath(mountPath, path) {
			slashCount := strings.Count(utils.PathAddSeparatorSuffix(mountPath), "/")
			// not the longest match
			if slashCount > curSlashCount {
				storages = storages[:0]
				curSlashCount = slashCount
			}
			if slashCount == curSlashCount {
				storages = append(storages, value)
			}
		}
		return true
	})
	// make sure the order is the same for same input
	sort.Slice(storages, func(i, j int) bool {
		return storages[i].GetStorage().MountPath < storages[j].GetStorage().MountPath
	})
	return storages
}

// GetStorageVirtualFilesByPath Obtain the virtual file generated by the storage according to the path
// for example, there are: /a/b,/a/c,/a/d/e,/a/b.balance1,/av
// GetStorageVirtualFilesByPath(/a) => b,c,d
func GetStorageVirtualFilesByPath(prefix string) []model.Obj {
	return getStorageVirtualFilesByPath(prefix, nil, "")
}

func GetStorageVirtualFilesWithDetailsByPath(ctx context.Context, prefix string, hideDetails, refresh bool, filterByName string) []model.Obj {
	if hideDetails {
		return getStorageVirtualFilesByPath(prefix, nil, filterByName)
	}
	return getStorageVirtualFilesByPath(prefix, func(d driver.Driver, obj model.Obj) model.Obj {
		if _, ok := obj.(*model.ObjStorageDetails); ok {
			return obj
		}
		ret := &model.ObjStorageDetails{
			Obj:            obj,
			StorageDetails: nil,
		}
		resultChan := make(chan *model.StorageDetails, 1)
		go func(dri driver.Driver) {
			details, err := GetStorageDetails(ctx, dri, refresh)
			if err != nil {
				if !errors.Is(err, errs.NotImplement) && !errors.Is(err, errs.StorageNotInit) {
					log.Errorf("failed get %s storage details: %+v", dri.GetStorage().MountPath, err)
				}
			}
			resultChan <- details
		}(d)
		select {
		case r := <-resultChan:
			if r != nil {
				ret.StorageDetails = r
			}
		case <-time.After(time.Second):
		}
		return ret
	}, filterByName)
}

func getStorageVirtualFilesByPath(prefix string, rootCallback func(driver.Driver, model.Obj) model.Obj, filterByName string) []model.Obj {
	files := make([]model.Obj, 0)
	storages := storagesMap.Values()
	sort.Slice(storages, func(i, j int) bool {
		if storages[i].GetStorage().Order == storages[j].GetStorage().Order {
			return storages[i].GetStorage().MountPath < storages[j].GetStorage().MountPath
		}
		return storages[i].GetStorage().Order < storages[j].GetStorage().Order
	})

	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	set := make(map[string]int)
	type rootJob struct {
		idx int
		drv driver.Driver
	}
	var rootJobs []rootJob
	for _, v := range storages {
		// Exclude prefix itself and non prefix
		p, found := strings.CutPrefix(utils.GetActualMountPath(v.GetStorage().MountPath), prefix)
		if !found || p == "" {
			continue
		}
		name, _, found := strings.Cut(p, "/")
		if filterByName != "" && name != filterByName {
			continue
		}

		if idx, ok := set[name]; ok {
			if !found {
				if o, ok := files[idx].(*model.Object); ok {
					o.Mask = model.Locked | model.Virtual
				}
				if rootCallback != nil {
					rootJobs = append(rootJobs, rootJob{idx: idx, drv: v})
				}
			}
			continue
		}
		set[name] = len(files)
		obj := &model.Object{
			Name:     name,
			Modified: v.GetStorage().Modified,
			IsFolder: true,
			HashInfo: utils.NewHashInfo(nil, ""),
		}
		if !found {
			idx := len(files)
			obj.Mask = model.Locked | model.Virtual
			files = append(files, obj)
			if rootCallback != nil {
				rootJobs = append(rootJobs, rootJob{idx: idx, drv: v})
			}
		} else {
			obj.Mask = model.ReadOnly | model.Virtual
			files = append(files, obj)
		}
	}
	if rootCallback != nil && len(rootJobs) > 0 {
		// Deduplicate per-index callbacks so .balance mounts never race writing files[idx].
		seenIdx := make(map[int]struct{}, len(rootJobs))
		var wg sync.WaitGroup
		for _, job := range rootJobs {
			if _, dup := seenIdx[job.idx]; dup {
				continue
			}
			seenIdx[job.idx] = struct{}{}
			wg.Add(1)
			go func(idx int, drv driver.Driver) {
				defer wg.Done()
				files[idx] = rootCallback(drv, files[idx])
			}(job.idx, job.drv)
		}
		wg.Wait()
	}
	return files
}

var balanceMap generic_sync.MapOf[string, int]

// GetBalancedStorage get storage by path
func GetBalancedStorage(path string) driver.Driver {
	path = utils.FixAndCleanPath(path)
	storages := getStoragesByPath(path)
	storageNum := len(storages)
	switch storageNum {
	case 0:
		return nil
	case 1:
		return storages[0]
	default:
		virtualPath := utils.GetActualMountPath(storages[0].GetStorage().MountPath)
		i, _ := balanceMap.LoadOrStore(virtualPath, 0)
		i = (i + 1) % storageNum
		balanceMap.Store(virtualPath, i)
		return storages[i]
	}
}

var detailsG singleflight.Group[*model.StorageDetails]

func GetStorageDetails(ctx context.Context, storage driver.Driver, refresh ...bool) (*model.StorageDetails, error) {
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return nil, errors.WithMessagef(errs.StorageNotInit, "storage status: %s", storage.GetStorage().Status)
	}
	wd, ok := storage.(driver.WithDetails)
	if !ok {
		return nil, errs.NotImplement
	}
	if !utils.IsBool(refresh...) {
		if ret, ok := Cache.GetStorageDetails(storage); ok {
			return ret, nil
		}
	}
	details, err, _ := detailsG.Do(storage.GetStorage().MountPath, func() (*model.StorageDetails, error) {
		ret, err := wd.GetDetails(ctx)
		if err != nil {
			return nil, err
		}
		// Label the details with the storage's driver type so the UI can show
		// which kind of storage the current mount is.
		ret.DriverName = storage.Config().Name
		ret.MountPath = utils.GetActualMountPath(storage.GetStorage().MountPath)
		Cache.SetStorageDetails(storage, ret)
		return ret, nil
	})
	return details, err
}
