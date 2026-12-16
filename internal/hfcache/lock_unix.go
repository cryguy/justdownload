//go:build darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd || solaris

package hfcache

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// lockFileMode is the mode hf asks for, group-writable so users sharing a
// cache can wait on each other's locks; filelock sets it past the umask.
const lockFileMode = 0o664

// tryLock makes one attempt, as filelock's UnixFileLock does: create the
// file or open the one there, never through a symlink, and flock it without
// waiting. The file stays on release, so every waiter locks the same inode.
func tryLock(path string) (func() error, error) {
	const flags = unix.O_RDWR | unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open(path, flags|unix.O_CREAT|unix.O_EXCL, lockFileMode)
	created := err == nil
	if errors.Is(err, unix.EEXIST) || (errors.Is(err, unix.EACCES) && lexists(path)) {
		fd, err = unix.Open(path, flags, lockFileMode)
		if errors.Is(err, unix.ENOENT) {
			return nil, errBusy
		}
	}
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	if created {
		_ = unix.Fchmod(fd, lockFileMode)
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(fd)
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EACCES) {
			return nil, errBusy
		}
		return nil, &os.PathError{Op: "flock", Path: path, Err: err}
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, &os.PathError{Op: "fstat", Path: path, Err: err}
	}
	if st.Nlink == 0 {
		// A peer unlinked the file before our flock won: it excludes nobody.
		_ = unix.Close(fd)
		return nil, errBusy
	}
	return func() error {
		err := unix.Flock(fd, unix.LOCK_UN)
		if cerr := unix.Close(fd); err == nil {
			err = cerr
		}
		return err
	}, nil
}

func isReadOnlyFS(err error) bool { return errors.Is(err, unix.EROFS) }

func lexists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
