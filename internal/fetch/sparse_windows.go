//go:build windows

package fetch

import (
	"os"

	"golang.org/x/sys/windows"
)

// setSparse marks f sparse. NTFS otherwise zero-fills from the end of the
// file's written data up to any write past it: writing near the end of a
// new 10 GB partial would first write 10 GB of zeros.
func setSparse(f *os.File) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ioErr error
	err = rc.Control(func(fd uintptr) {
		var n uint32
		ioErr = windows.DeviceIoControl(windows.Handle(fd), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &n, nil)
	})
	if err != nil {
		return err
	}
	return ioErr
}
