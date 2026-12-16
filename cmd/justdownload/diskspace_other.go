//go:build !windows

package main

import (
	"path/filepath"

	"golang.org/x/sys/unix"
)

// freeSpace is shutil.disk_usage(dir).free, trying dir and then its
// parents as hf does.
func freeSpace(dir string) (uint64, bool) {
	for {
		var st unix.Statfs_t
		if unix.Statfs(dir, &st) == nil {
			return uint64(st.Bavail) * uint64(st.Bsize), true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return 0, false
		}
		dir = parent
	}
}
