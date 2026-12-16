//go:build windows

package fetch

import (
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// C6: a partial for a 10 GiB file with 1 MiB written at its end takes about
// 1 MiB of disk, not 10 GiB of zero-fill.
func TestPartialIsSparse(t *testing.T) {
	const size = 10 << 30
	path := filepath.Join(t.TempDir(), "big.partial")
	f, err := openPartial(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	// Checked before the write: on a file that is not sparse, the write
	// below would zero-fill 10 GiB of this machine's disk.
	attrs, err := windows.GetFileAttributes(p)
	if err != nil {
		t.Fatal(err)
	}
	if attrs&windows.FILE_ATTRIBUTE_SPARSE_FILE == 0 {
		t.Fatalf("the partial is not sparse (attributes %#x)", attrs)
	}

	chunk := make([]byte, 1<<20)
	for i := range chunk {
		chunk[i] = byte(i)
	}
	if _, err := f.WriteAt(chunk, size-int64(len(chunk))); err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != size {
		t.Fatalf("size %d, want %d", info.Size(), size)
	}
	if used := allocated(t, p); used >= 64<<20 {
		t.Fatalf("the partial takes %d bytes of disk, want under 64 MiB", used)
	}
}

// allocated returns the bytes of disk a file takes (GetCompressedFileSizeW,
// which counts a sparse file's allocated ranges only).
func allocated(t *testing.T, path *uint16) int64 {
	t.Helper()
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetCompressedFileSizeW")
	var high uint32
	low, _, callErr := proc.Call(uintptr(unsafe.Pointer(path)), uintptr(unsafe.Pointer(&high)))
	if uint32(low) == 0xFFFFFFFF && callErr != windows.ERROR_SUCCESS {
		t.Fatalf("GetCompressedFileSizeW: %v", callErr)
	}
	return int64(high)<<32 | int64(uint32(low))
}
