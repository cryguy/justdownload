package hfcache

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// isReadOnlyFS is false: Windows reports a read-only volume as access denied.
func isReadOnlyFS(error) bool { return false }

// tryLock makes one attempt, as filelock's WindowsFileLock does: open or
// create the file for read and write, shared for read and write but not for
// delete, never through a reparse point, and lock byte 0 without waiting.
// Release deletes the file; a holder's open handle (no delete sharing) makes
// that fail, which is ignored, so the file never vanishes under a holder.
func tryLock(path string) (func() error, error) {
	if fi, err := os.Lstat(path); err == nil && (fi.IsDir() || fi.Mode().Perm()&0o200 == 0) {
		return nil, &os.PathError{Op: "open", Path: path, Err: windows.ERROR_ACCESS_DENIED}
	}
	name, err := windows.UTF16PtrFromString(extendedPath(path, 255))
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name,
		windows.GENERIC_READ|windows.GENERIC_WRITE|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	switch {
	case errors.Is(err, windows.ERROR_SHARING_VIOLATION):
		return nil, errBusy
	case errors.Is(err, windows.ERROR_ACCESS_DENIED):
		// Also what a file pending deletion answers, for a moment.
		return nil, fmt.Errorf("%w: %w", errRetry, &os.PathError{Op: "open", Path: path, Err: err})
	case err != nil:
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		_ = windows.CloseHandle(h)
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("hfcache: lock file is a reparse point (symlink/junction): %s", path)
	}
	err = windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
	if err != nil {
		_ = windows.CloseHandle(h)
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, errBusy
		}
		return nil, &os.PathError{Op: "lock", Path: path, Err: err}
	}
	return func() error {
		err := windows.UnlockFileEx(h, 0, 1, 0, new(windows.Overlapped))
		if errors.Is(err, windows.ERROR_NOT_LOCKED) {
			err = nil
		}
		if cerr := windows.CloseHandle(h); err == nil {
			err = cerr
		}
		_ = windows.DeleteFile(name)
		return err
	}, nil
}
