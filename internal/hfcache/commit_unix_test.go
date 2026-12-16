//go:build unix

package hfcache

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The umask is per process: this test must not run in parallel with others.
func TestCommitTakesFolderMode(t *testing.T) {
	for _, c := range []struct {
		umask int
		want  os.FileMode
	}{{0o022, 0o644}, {0o002, 0o664}, {0o077, 0o600}} {
		old := syscall.Umask(c.umask)
		dir := t.TempDir()
		partial := filepath.Join(dir, "x.partial")
		dst := filepath.Join(dir, "x")
		if err := os.WriteFile(partial, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(partial, 0o600); err != nil {
			t.Fatal(err)
		}
		err := Commit(partial, dst)
		syscall.Umask(old)
		if err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != c.want {
			t.Errorf("umask %#o: committed file has mode %#o, want %#o", c.umask, got, c.want)
		}
	}
}
