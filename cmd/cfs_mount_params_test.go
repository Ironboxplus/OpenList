package cmd

import (
	"slices"
	"testing"
)

// The options of `cfs mount` must reach rclone where mount/mount reads them:
// flat at the top level of the parameters (VFS options and mount options alike).
func TestCfsMountParamsCarryTheFlags(t *testing.T) {
	cfsFlags.cacheMode = "full"
	cfsFlags.uid, cfsFlags.gid, cfsFlags.umask = "1000", "1001", "002"
	cfsMountFlags.cacheMaxSize, cfsMountFlags.cacheMaxDirty = "20G", "50G"
	cfsMountFlags.dirCacheTime, cfsMountFlags.attrTimeout = "30m", "10s"
	cfsMountFlags.vfsReadAhead, cfsMountFlags.vfsWriteBack = "128M", "5s"
	cfsMountFlags.vfsFastFingerprint = true
	cfsMountFlags.allowOther = true

	p := cfsMountParams("/srv/mnt")
	want := map[string]any{
		"fs": cfsFsName, "mountPoint": "/srv/mnt",
		"vfs_cache_mode":       "full",
		"vfs_cache_max_size":   "20G",
		"vfs_cache_max_dirty":  "50G",
		"dir_cache_time":       "30m",
		"attr_timeout":         "10s",
		"vfs_read_ahead":       "128M",
		"vfs_write_back":       "5s",
		"vfs_fast_fingerprint": true,
		"uid":                  "1000", "gid": "1001", "umask": "002",
		"allow_other": true,
	}
	for k, v := range want {
		if got, ok := p[k]; !ok || got != v {
			t.Errorf("param %s = %v (present %v), want %v", k, got, ok, v)
		}
	}
	if _, ok := p["option"]; ok {
		t.Errorf("param option is present without -o: %v", p["option"])
	}

	// -o is repeatable and goes to rclone's mount option "option" ([]string).
	cfsMountFlags.extraOptions = []string{"FileSecurity=D:P(A;;FA;;;WD)", "uid=-1"}
	defer func() { cfsMountFlags.extraOptions = nil }()
	got, ok := cfsMountParams("/srv/mnt")["option"].([]string)
	if !ok || !slices.Equal(got, cfsMountFlags.extraOptions) {
		t.Errorf("param option = %v (a []string: %v), want %v", got, ok, cfsMountFlags.extraOptions)
	}
}
