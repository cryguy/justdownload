package hfcache

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// layout writes a blob for testEtag and returns the repo with it.
func layout(t *testing.T) (Repo, string) {
	t.Helper()
	r, err := NewRepo(t.TempDir(), "model", "org/name")
	if err != nil {
		t.Fatal(err)
	}
	blob, err := r.BlobPath(testEtag)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(blob), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob, []byte("weights"), 0o666); err != nil {
		t.Fatal(err)
	}
	return r, blob
}

func TestLinkSymlink(t *testing.T) {
	r, blob := layout(t)
	var warned []string
	l := &Linker{OnNoSymlinks: func(dir string) { warned = append(warned, dir) }}
	ok, err := l.symlinksSupported(r.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		if len(warned) != 1 {
			t.Fatalf("no symlinks, and OnNoSymlinks called %d times", len(warned))
		}
		t.Skip("this OS refuses symlinks to this user; the fallback tests cover Link")
	}

	cases := []struct{ path, target string }{
		{"config.json", filepath.Join("..", "..", "blobs", testEtag)},
		{"a/b/c.json", filepath.Join("..", "..", "..", "..", "blobs", testEtag)},
	}
	for _, c := range cases {
		pointer, err := r.PointerPath(testCommit, c.path)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 { // the second Link replaces the first link
			if err := l.Link(blob, pointer, true); err != nil {
				t.Fatal(err)
			}
		}
		target, err := os.Readlink(pointer)
		if err != nil {
			t.Fatal(err)
		}
		if target != c.target {
			t.Errorf("%s links to %q, want %q", c.path, target, c.target)
		}
		assertFile(t, pointer, "weights")
	}
	assertFile(t, blob, "weights")
	if len(warned) != 0 {
		t.Errorf("OnNoSymlinks called with symlinks supported: %v", warned)
	}
	assertNoTemp(t, r.Dir())
}

func TestLinkMoveWithoutSymlinks(t *testing.T) {
	r, blob := layout(t)
	l := &Linker{DisableSymlinks: true}
	pointer, err := r.PointerPath(testCommit, "a/b/c.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Link(blob, pointer, true); err != nil {
		t.Fatal(err)
	}
	assertRegular(t, pointer, "weights")
	if _, err := os.Lstat(blob); !os.IsNotExist(err) {
		t.Errorf("a new blob was not moved: %v", err)
	}
	assertNoTemp(t, r.Dir())
}

func TestLinkCopyWithoutSymlinks(t *testing.T) {
	r, blob := layout(t)
	l := &Linker{DisableSymlinks: true}
	pointer, err := r.PointerPath(testCommit, "config.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(pointer), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pointer, []byte("old"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := l.Link(blob, pointer, false); err != nil {
		t.Fatal(err)
	}
	assertRegular(t, pointer, "weights")
	assertFile(t, blob, "weights")
	assertNoTemp(t, r.Dir())
}

func TestCommonPath(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "m", "blobs", "x")
	b := filepath.Join(root, "m", "snapshots", "c", "y")
	got, ok := commonPath(a, b)
	if !ok || got != filepath.Join(root, "m") {
		t.Fatalf("commonPath = %q, %v; want %q", got, ok, filepath.Join(root, "m"))
	}
	if isWindows {
		if _, ok := commonPath(`C:\a\b`, `D:\a\b`); ok {
			t.Error("commonPath across drives succeeded")
		}
		if got, ok := commonPath(`C:\Cache\a`, `c:\cache\b`); !ok || got != `C:\Cache` {
			t.Errorf("commonPath ignoring case = %q, %v", got, ok)
		}
	}
}

func TestSymlinkWarning(t *testing.T) {
	w := SymlinkWarning("/c")
	if !strings.HasPrefix(w, "`huggingface_hub` cache-system uses symlinks by default to efficiently store duplicated files but your machine does not support them in /c. Caching files will still work") {
		t.Errorf("warning starts %q", w)
	}
	if got := strings.Contains(w, "\nTo support symlinks on Windows"); got != isWindows {
		t.Errorf("Windows paragraph present = %v on windows = %v", got, isWindows)
	}
}

func TestCommit(t *testing.T) {
	r, _ := layout(t)
	partial, err := r.PartialPath("ab")
	if err != nil {
		t.Fatal(err)
	}
	blob, err := r.BlobPath("ab")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(partial, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Commit(partial, blob); err != nil {
		t.Fatal(err)
	}
	assertRegular(t, blob, "one")
	if _, err := os.Lstat(partial); !os.IsNotExist(err) {
		t.Errorf("partial still there: %v", err)
	}

	if err := os.WriteFile(partial, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Commit(partial, blob); err != nil {
		t.Fatal(err)
	}
	assertRegular(t, blob, "two")
	assertNoTemp(t, r.Dir())
}

func TestCommitReplacesSymlinkNotTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "shared")
	dst := filepath.Join(dir, "dst")
	partial := filepath.Join(dir, "p.partial")
	if err := os.WriteFile(target, []byte("shared"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, dst); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := os.WriteFile(partial, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Commit(partial, dst); err != nil {
		t.Fatal(err)
	}
	assertRegular(t, dst, "new")
	assertFile(t, target, "shared")
}

func assertRegular(t *testing.T, path, want string) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() {
		t.Fatalf("%s is %v, want a regular file", path, fi.Mode())
	}
	assertFile(t, path, want)
}

// assertNoTemp fails on a leftover temporary file: hf's *.tmp, a staged
// .new or .old, or a tmp_* mode probe.
func assertNoTemp(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		n := d.Name()
		if strings.HasSuffix(n, ".tmp") || strings.HasSuffix(n, ".new") || strings.HasSuffix(n, ".old") || strings.HasPrefix(n, "tmp") {
			t.Errorf("leftover temporary %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
