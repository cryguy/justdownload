package main

import (
	"path/filepath"

	"golang.org/x/sys/windows"
)

// freeSpace is shutil.disk_usage(dir).free, trying dir and then its
// parents as hf does.
func freeSpace(dir string) (uint64, bool) {
	for {
		p, err := windows.UTF16PtrFromString(dir)
		if err == nil {
			var free uint64
			if windows.GetDiskFreeSpaceEx(p, &free, nil, nil) == nil {
				return free, true
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return 0, false
		}
		dir = parent
	}
}
