package hfcache

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLocalPaths(t *testing.T) {
	dir := t.TempDir()
	p, err := LocalPaths(dir, "a/b/c.json")
	if err != nil {
		t.Fatal(err)
	}
	dl := filepath.Join(dir, ".cache", "huggingface", "download", "a", "b")
	want := LocalFilePaths{
		FilePath:     filepath.Join(dir, "a", "b", "c.json"),
		LockPath:     filepath.Join(dl, "c.json.lock"),
		MetadataPath: filepath.Join(dl, "c.json.metadata"),
	}
	if p != want {
		t.Fatalf("LocalPaths = %+v, want %+v", p, want)
	}
	// hf's _short_hash("c.json.metadata"), computed by hf 2.7.0.
	const short = "qwbNrFv71XhuVZ6Hw14_EB3PNsQ="
	if got := p.IncompletePath("e"); got != filepath.Join(dl, short+".e.incomplete") {
		t.Errorf("IncompletePath = %q", got)
	}
	if got := p.PartialPath("e"); got != filepath.Join(dl, short+".e.partial") {
		t.Errorf("PartialPath = %q", got)
	}
	for _, d := range []string{filepath.Dir(p.FilePath), dl} {
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			t.Errorf("folder %s not created: %v", d, err)
		}
	}
	hfDir := filepath.Join(dir, ".cache", "huggingface")
	assertFile(t, filepath.Join(hfDir, ".gitignore"), "*")
	if _, err := os.Stat(filepath.Join(hfDir, "CACHEDIR.TAG")); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(filepath.Join(hfDir, ".gitignore.lock")); !os.IsNotExist(err) {
		t.Errorf(".gitignore.lock left behind: %v", err)
	}

	for _, bad := range []string{"../x", "/x", `C:\x`} {
		if _, err := LocalPaths(dir, bad); err == nil {
			t.Errorf("LocalPaths accepted %q", bad)
		}
	}
}

func TestLocalMetaRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if m, err := ReadLocalMeta(dir, "f.bin"); m != nil || err != nil {
		t.Fatalf("no metadata: got %+v, %v", m, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f.bin"), []byte("x"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := WriteLocalMeta(dir, "f.bin", testCommit, testEtag); err != nil {
		t.Fatal(err)
	}
	p, err := LocalPaths(dir, "f.bin")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(p.MetadataPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	if len(lines) != 4 || lines[0] != testCommit || lines[1] != testEtag || lines[3] != "" {
		t.Fatalf("metadata file is %q", raw)
	}
	ts, err := strconv.ParseFloat(lines[2], 64)
	if err != nil {
		t.Fatal(err)
	}

	// The file's mtime decides, relative to the recorded time: up to 1 s
	// later still counts as unchanged (hf allows for coarse mtimes).
	at := func(sec float64) time.Time { return time.Unix(0, int64(sec*1e9)) }
	for _, c := range []struct {
		mtime float64
		fresh bool
	}{{ts - 100, true}, {ts + 0.5, true}, {ts + 2, false}} {
		if err := os.Chtimes(p.FilePath, at(c.mtime), at(c.mtime)); err != nil {
			t.Fatal(err)
		}
		m, err := ReadLocalMeta(dir, "f.bin")
		if err != nil {
			t.Fatal(err)
		}
		if (m != nil) != c.fresh {
			t.Fatalf("mtime %+.1f s from metadata: got %+v, want fresh=%v", c.mtime-ts, m, c.fresh)
		}
		if m != nil && (m.Commit != testCommit || m.Etag != testEtag || m.Timestamp != ts) {
			t.Fatalf("read back %+v", m)
		}
	}

	if err := os.Remove(p.FilePath); err != nil {
		t.Fatal(err)
	}
	if m, err := ReadLocalMeta(dir, "f.bin"); m != nil || err != nil {
		t.Fatalf("file gone: got %+v, %v", m, err)
	}
}

func TestLocalMetaCorruptIsDeleted(t *testing.T) {
	dir := t.TempDir()
	p, err := LocalPaths(dir, "f.bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.FilePath, []byte("x"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.MetadataPath, []byte(testCommit+"\n"+testEtag+"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	if m, err := ReadLocalMeta(dir, "f.bin"); m != nil || err != nil {
		t.Fatalf("corrupt metadata: got %+v, %v", m, err)
	}
	if _, err := os.Stat(p.MetadataPath); !os.IsNotExist(err) {
		t.Errorf("corrupt metadata not deleted: %v", err)
	}
}

func TestLocalMetaFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m")
	if err := writeLocalMeta(path, "c", "e", time.Unix(1765884123, 0)); err != nil {
		t.Fatal(err)
	}
	assertFile(t, path, textLines("c\ne\n1765884123.0\n"))
	// Python's str(float), checked against hf 2.7.0's interpreter.
	for f, want := range map[float64]string{1765884123: "1765884123.0", 1765884123.25: "1765884123.25"} {
		if got := pythonFloat(f); got != want {
			t.Errorf("pythonFloat(%v) = %q, want %q", f, got, want)
		}
	}
}
