package hfcache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	testCommit = "0123456789abcdef0123456789abcdef01234567"
	testEtag   = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

func TestRepoFolderName(t *testing.T) {
	cases := []struct{ typ, id, want string }{
		{"model", "openai-community/gpt2", "models--openai-community--gpt2"},
		{"model", "gpt2", "models--gpt2"},
		{"dataset", "org/name", "datasets--org--name"},
		{"space", "org/name", "spaces--org--name"},
	}
	for _, c := range cases {
		if got := RepoFolderName(c.typ, c.id); got != c.want {
			t.Errorf("RepoFolderName(%q, %q) = %q, want %q", c.typ, c.id, got, c.want)
		}
	}
}

func TestNewRepoRefusesUnsafeIDs(t *testing.T) {
	for _, id := range []string{`org\..\x`, "c:x", "", "a\x00b"} {
		if _, err := NewRepo(t.TempDir(), "model", id); err == nil {
			t.Errorf("NewRepo accepted repo id %q", id)
		}
	}
	if _, err := NewRepo(t.TempDir(), "../x", "a"); err == nil {
		t.Error("NewRepo accepted repo type ../x")
	}
}

func TestLayoutPaths(t *testing.T) {
	root := t.TempDir()
	r, err := NewRepo(root, "model", "org/name")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "models--org--name")
	check := func(name, got, want string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	got, err := r.BlobPath(testEtag)
	check("BlobPath", got, filepath.Join(dir, "blobs", testEtag), err)
	got, err = r.PartialPath(testEtag)
	check("PartialPath", got, filepath.Join(dir, "blobs", testEtag+".partial"), err)
	got, err = r.LockPath(testEtag)
	check("LockPath", got, filepath.Join(root, ".locks", "models--org--name", testEtag+".lock"), err)
	got, err = r.PointerPath(testCommit, "config.json")
	check("PointerPath", got, filepath.Join(dir, "snapshots", testCommit, "config.json"), err)
	got, err = r.PointerPath(testCommit, "a/b/c.json")
	check("PointerPath nested", got, filepath.Join(dir, "snapshots", testCommit, "a", "b", "c.json"), err)

	for _, etag := range []string{"", "../x", "a/b", `a\b`, "a.b"} {
		if _, err := r.BlobPath(etag); err == nil {
			t.Errorf("BlobPath accepted etag %q", etag)
		}
		if _, err := r.LockPath(etag); err == nil {
			t.Errorf("LockPath accepted etag %q", etag)
		}
	}
}

func TestPointerPathRefusesEscapes(t *testing.T) {
	r, err := NewRepo(t.TempDir(), "model", "org/name")
	if err != nil {
		t.Fatal(err)
	}
	bad := []string{
		"../x", "a/../../x", `a\..\x`, "..",
		"/etc/passwd", `C:\Windows\x`, "D:x", `\\host\share\x`, `\x`, "a/C:x",
	}
	for _, p := range bad {
		if _, err := r.PointerPath(testCommit, p); err == nil {
			t.Errorf("PointerPath accepted %q", p)
		}
	}
	for _, c := range []string{"", "..", "a/b", "main/../x"} {
		if _, err := r.PointerPath(c, "x"); err == nil {
			t.Errorf("PointerPath accepted commit %q", c)
		}
	}
	for _, ok := range []string{"a..b", "..a/b", "a/.hidden", "dir/file.bin"} {
		if _, err := r.PointerPath(testCommit, ok); err != nil {
			t.Errorf("PointerPath refused %q: %v", ok, err)
		}
	}
}

func TestWriteRef(t *testing.T) {
	r, err := NewRepo(t.TempDir(), "model", "org/name")
	if err != nil {
		t.Fatal(err)
	}
	refs := filepath.Join(r.Dir(), "refs")

	if err := r.WriteRef(testCommit, testCommit); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(refs); !os.IsNotExist(err) {
		t.Fatalf("a commit revision wrote refs/: %v", err)
	}

	if err := r.WriteRef("main", testCommit); err != nil {
		t.Fatal(err)
	}
	ref := filepath.Join(refs, "main")
	assertFile(t, ref, testCommit)

	// An unchanged ref is left alone: a rewrite would be a new file with a
	// new mtime.
	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(ref, old, old); err != nil {
		t.Fatal(err)
	}
	if err := r.WriteRef("main", testCommit); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(ref); err != nil || !fi.ModTime().Equal(old) {
		t.Fatalf("unchanged ref was rewritten: %v %v", fi.ModTime(), err)
	}

	other := strings.Repeat("f", 40)
	if err := r.WriteRef("main", other); err != nil {
		t.Fatal(err)
	}
	assertFile(t, ref, other)
	got, ok, err := r.ReadRef("main")
	if err != nil || !ok || got != other {
		t.Fatalf("ReadRef(main) = %q, %v, %v", got, ok, err)
	}

	if err := r.WriteRef("refs/pr/1", testCommit); err != nil {
		t.Fatal(err)
	}
	assertFile(t, filepath.Join(refs, "refs", "pr", "1"), testCommit)

	entries, err := os.ReadDir(refs)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temporary file left in refs/: %s", e.Name())
		}
	}
}

func TestReadRefMissingAndEscapes(t *testing.T) {
	r, err := NewRepo(t.TempDir(), "model", "org/name")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := r.ReadRef("main"); ok || err != nil {
		t.Fatalf("ReadRef of a missing ref = %v, %v", ok, err)
	}
	for _, rev := range []string{"../../x", "..", ""} {
		if err := r.WriteRef(rev, testCommit); err == nil {
			t.Errorf("WriteRef accepted revision %q", rev)
		}
	}
}

func TestMarkNoExist(t *testing.T) {
	r, err := NewRepo(t.TempDir(), "model", "org/name")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := r.MarkNoExist(testCommit, "a/b/c.json"); err != nil {
			t.Fatal(err)
		}
	}
	assertFile(t, filepath.Join(r.Dir(), ".no_exist", testCommit, "a", "b", "c.json"), "")
	if err := r.MarkNoExist(testCommit, "../x"); err == nil {
		t.Error("MarkNoExist accepted ../x")
	}
}

func TestWriteCacheDirTag(t *testing.T) {
	dir := t.TempDir()
	if err := WriteCacheDirTag(dir); err != nil {
		t.Fatal(err)
	}
	want := "Signature: 8a477f597d28d172789f06886806bc55\n" +
		"# This file is a cache directory tag created by huggingface_hub.\n" +
		"# For information about cache directory tags, see:\n" +
		"#\thttps://bford.info/cachedir/\n"
	if isWindows {
		want = strings.ReplaceAll(want, "\n", "\r\n")
	}
	tag := filepath.Join(dir, "CACHEDIR.TAG")
	assertFile(t, tag, want)

	if err := os.WriteFile(tag, []byte("mine"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := WriteCacheDirTag(dir); err != nil {
		t.Fatal(err)
	}
	assertFile(t, tag, "mine")
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != want {
		t.Fatalf("%s holds %q, want %q", path, b, want)
	}
}
