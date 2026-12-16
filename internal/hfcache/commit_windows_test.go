package hfcache

import (
	"os"
	"path/filepath"
	"testing"
)

// An open file cannot be renamed over or moved aside on Windows: Commit
// fails, and the download stays where it was.
func TestCommitFailureKeepsPartial(t *testing.T) {
	dir := t.TempDir()
	partial := filepath.Join(dir, "x.partial")
	dst := filepath.Join(dir, "x")
	writeFile(t, partial, "new")
	writeFile(t, dst, "old")
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := Commit(partial, dst); err == nil {
		t.Fatal("Commit over an open file succeeded")
	}
	assertFile(t, partial, "new")
	assertFile(t, dst, "old")
	assertNoTemp(t, dir)
}
