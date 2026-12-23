package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	cfsrclone "github.com/Ironboxplus/cfs/frontend/rclone"
	cfsdrv "github.com/OpenListTeam/OpenList/v4/drivers/cfs"
	"github.com/OpenListTeam/OpenList/v4/internal/bootstrap"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/rclone/rclone/cmd/mountlib"
	_ "github.com/rclone/rclone/cmd/serve/webdav"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/fs/rc"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

// A cfs volume has exactly one writer, so the mount and the WebDAV server
// below run inside the one process that also serves the web UI and the
// storage: they take the volume of the cfs storage the server loaded (the same
// instance, not a second one) and put rclone's VFS in front of it.

var cfsFlags struct {
	cacheMode string
	addr      string
	user      string
	pass      string
	readOnly  bool
	// Ownership and permissions the VFS reports (rclone's uid, gid, umask);
	// empty keeps rclone's default (the process's own).
	uid   string
	gid   string
	umask string
}

// cfsOwnership puts the --uid, --gid and --umask that were given into the
// parameters of a serve/start call (rclone's names of the VFS options).
func cfsOwnership(p rc.Params) {
	for k, v := range map[string]string{"uid": cfsFlags.uid, "gid": cfsFlags.gid, "umask": cfsFlags.umask} {
		if v != "" {
			p[k] = v
		}
	}
}

func cfsOwnershipFlags(c *cobra.Command) {
	f := c.Flags()
	f.StringVar(&cfsFlags.uid, "uid", "", "uid reported for all files (default: that of this process)")
	f.StringVar(&cfsFlags.gid, "gid", "", "gid reported for all files (default: that of this process)")
	f.StringVar(&cfsFlags.umask, "umask", "", "octal permission bits to clear from 0777 (dirs) and 0666 (files), e.g. 002 (default: umask of this process)")
}

// cfsFsName is the name the shared volume goes by in rclone's fs cache.
const cfsFsName = "openlist-cfs"

var cfsCmd = &cobra.Command{
	Use:   "cfs",
	Short: "Mount or serve a cfs storage",
	Long: `Mount or serve a cfs storage (small files packed on another storage).

The server itself is started too: the volume has a single writer, so the web
UI, WebDAV of OpenList and the mount all work on the one instance in this
process.`,
}

var cfsMountCmd = &cobra.Command{
	Use:   "mount <storage-mount-path> <mount-point>",
	Short: "Mount a cfs storage as a drive or directory",
	Long: `Mount a cfs storage with rclone's VFS (WinFsp on Windows, FUSE elsewhere).

Linux builds have the mount built in (rclone's pure Go FUSE mount, no cgo; the
kernel needs FUSE, and fusermount3 or fusermount must be installed). The
Windows amd64 builds are built with the cmount tag ("go build -tags cmount",
no cgo needed) and need WinFsp (https://winfsp.dev) installed; on Windows the
mount point is a drive letter (X:) or a not yet existing directory. macOS
needs a build with the cmount tag and cgo.`,
	Args: cobra.ExactArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		if _, fn := mountlib.ResolveMountMethod(""); fn == nil {
			fmt.Fprintln(os.Stderr, "this openlist binary was built without mount support; rebuild with -tags cmount (Windows: needs the cmount tag and WinFsp installed, no cgo; Linux builds have it built in)")
			os.Exit(2)
		}
		runCfs(args[0], func(ctx context.Context) (func(), error) {
			out, err := rc.Calls.Get("mount/mount").Fn(ctx, cfsMountParams(args[1]))
			if err != nil {
				return nil, fmt.Errorf("mount %s: %w", args[1], err)
			}
			_ = out
			fmt.Printf("mounted %s at %s\n", args[0], args[1])
			return func() {
				_, err := rc.Calls.Get("mount/unmount").Fn(context.Background(), rc.Params{"mountPoint": args[1]})
				if err != nil {
					log.Warnf("unmount %s: %v", args[1], err)
				}
			}, nil
		})
	},
}

// cfsMountFlags are the options of `cfs mount` besides those it shares with
// the servers.
var cfsMountFlags struct {
	cacheMaxSize       string
	cacheMaxDirty      string
	dirCacheTime       string
	attrTimeout        string
	vfsReadAhead       string
	vfsWriteBack       string
	vfsFastFingerprint bool
	allowOther         bool
	extraOptions       []string
}

// cfsMountParams are the parameters of rc mount/mount. rclone reads VFS and
// mount options either flat at the top level, named as their CLI flags without
// "--" and with "_" for "-", or inside the "vfsOpt" and "mountOpt" objects
// (cmd/mountlib/rc.go mountRc, fs/rc ParseOptions); they are passed flat here.
func cfsMountParams(mountPoint string) rc.Params {
	p := rc.Params{
		"fs": cfsFsName, "mountPoint": mountPoint,
		"vfs_cache_mode":       cfsFlags.cacheMode,
		"vfs_cache_max_size":   cfsMountFlags.cacheMaxSize,
		"vfs_cache_max_dirty":  cfsMountFlags.cacheMaxDirty,
		"vfs_fast_fingerprint": cfsMountFlags.vfsFastFingerprint,
		"allow_other":          cfsMountFlags.allowOther,
		"mountOpt":             rc.Params{"VolumeName": "cfs"},
	}
	for k, v := range map[string]string{
		"dir_cache_time": cfsMountFlags.dirCacheTime,
		"attr_timeout":   cfsMountFlags.attrTimeout,
		"vfs_read_ahead": cfsMountFlags.vfsReadAhead,
		"vfs_write_back": cfsMountFlags.vfsWriteBack,
	} {
		if v != "" {
			p[k] = v
		}
	}
	cfsOwnership(p)
	if len(cfsMountFlags.extraOptions) > 0 {
		p["option"] = cfsMountFlags.extraOptions
	}
	return p
}

var cfsWebdavCmd = &cobra.Command{
	Use:   "webdav <storage-mount-path>",
	Short: "Serve a cfs storage over WebDAV with rclone's VFS (the same layer a mount uses)",
	Long: `Serve a cfs storage over WebDAV through rclone's VFS. It is the same VFS
layer a mount puts in front of the volume, without needing WinFsp or FUSE,
and is what the cfs black-box tests use when no mount driver is installed.`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		runCfs(args[0], func(ctx context.Context) (func(), error) {
			p := rc.Params{
				"type": "webdav", "fs": cfsFsName, "addr": cfsFlags.addr,
				"vfs_cache_mode": cfsFlags.cacheMode,
				"read_only":      cfsFlags.readOnly,
			}
			cfsOwnership(p)
			if cfsFlags.user != "" {
				p["user"], p["pass"] = cfsFlags.user, cfsFlags.pass
			}
			out, err := rc.Calls.Get("serve/start").Fn(ctx, p)
			if err != nil {
				return nil, fmt.Errorf("serve webdav: %w", err)
			}
			fmt.Printf("webdav of %s on %v\n", args[0], out["addr"])
			id, _ := out["id"].(string)
			return func() {
				if _, err := rc.Calls.Get("serve/stop").Fn(context.Background(), rc.Params{"id": id}); err != nil {
					log.Warnf("stop webdav: %v", err)
				}
			}, nil
		})
	},
}

// runCfs starts the server, waits for the cfs storage mounted at mountPath to
// have its volume open, runs attach with the volume registered in rclone's fs
// cache under cfsFsName, and tears everything down on SIGINT/SIGTERM.
func runCfs(mountPath string, attach func(ctx context.Context) (detach func(), err error)) {
	bootstrap.Init()
	defer bootstrap.Release()
	bootstrap.Start()

	key := cfsdrv.ShareKey(mountPath)
	var sh *cfsrclone.Shared
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if sh = cfsrclone.Lookup(key); sh != nil {
			break
		}
	}
	if sh == nil {
		log.Fatalf("no cfs storage is loaded at %s (does it exist, is it enabled, did it start?)", utils.FixAndCleanPath(mountPath))
	}
	ctx := context.Background()
	f, err := sh.NewFs(ctx, "cfs", "")
	if err != nil {
		log.Fatalf("cfs: %v", err)
	}
	cache.Put(cfsFsName, f)
	detach, err := attach(ctx)
	if err != nil {
		_ = f.(fs.Shutdowner).Shutdown(ctx)
		_ = sh.Release(ctx)
		log.Fatalf("%v", err)
	}
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	detach()
	cache.Clear()
	if err := f.(fs.Shutdowner).Shutdown(ctx); err != nil {
		log.Warnf("cfs: flush: %v", err)
	}
	_ = sh.Release(ctx)
	bootstrap.Shutdown(1 * time.Second)
}

// cfsServeCmd is a variable so that platform-specific files can add servers.
var cfsServeCmd = &cobra.Command{Use: "serve", Short: "Serve a cfs storage"}

func init() {
	RootCmd.AddCommand(cfsCmd)
	cfsCmd.AddCommand(cfsMountCmd, cfsServeCmd)
	cfsServeCmd.AddCommand(cfsWebdavCmd)
	for _, c := range []*cobra.Command{cfsMountCmd, cfsWebdavCmd} {
		c.Flags().StringVar(&cfsFlags.cacheMode, "vfs-cache-mode", "writes", "VFS cache mode: off, minimal, writes, full")
	}
	mf := cfsMountCmd.Flags()
	mf.StringVar(&cfsMountFlags.cacheMaxSize, "vfs-cache-max-size", "10G", "upper bound of the VFS cache on local disk")
	mf.StringVar(&cfsMountFlags.cacheMaxDirty, "vfs-cache-max-dirty", "0", "upper bound of the files not uploaded yet: a write that would go over it waits until the uploads have made room (0: off)")
	mf.StringVar(&cfsMountFlags.dirCacheTime, "dir-cache-time", "30m", "time to cache directory entries in rclone's VFS (reduces redundant Stat/List calls from Explorer/SMB)")
	mf.StringVar(&cfsMountFlags.attrTimeout, "attr-timeout", "10s", "time the kernel caches file/dir attributes before re-validating with the VFS")
	mf.StringVar(&cfsMountFlags.vfsReadAhead, "vfs-read-ahead", "128M", "extra data to read ahead during sequential reads in full VFS cache mode")
	mf.StringVar(&cfsMountFlags.vfsWriteBack, "vfs-write-back", "5s", "time to wait after last close before uploading a dirty file from the VFS cache")
	mf.BoolVar(&cfsMountFlags.vfsFastFingerprint, "vfs-fast-fingerprint", true, "use fast size+modtime fingerprinting in rclone's VFS instead of reading full files")
	mf.BoolVar(&cfsMountFlags.allowOther, "allow-other", false, "let other users access the mount (FUSE allow_other; needs user_allow_other in /etc/fuse.conf unless root), e.g. for a Samba share of it")
	mf.StringArrayVarP(&cfsMountFlags.extraOptions, "option", "o", nil, "extra FUSE or WinFsp mount option, repeatable; e.g. on Windows -o FileSecurity=D:P(A;;FA;;;WD) lets other users (an SMB share of the drive) write")
	cfsOwnershipFlags(cfsMountCmd)
	cfsWebdavCmd.Flags().StringVar(&cfsFlags.addr, "addr", "127.0.0.1:8085", "address to serve on")
	cfsWebdavCmd.Flags().StringVar(&cfsFlags.user, "user", "", "WebDAV user (none: anonymous)")
	cfsWebdavCmd.Flags().StringVar(&cfsFlags.pass, "pass", "", "WebDAV password")
	cfsWebdavCmd.Flags().BoolVar(&cfsFlags.readOnly, "read-only", false, "serve read-only")
	cfsOwnershipFlags(cfsWebdavCmd)
}
