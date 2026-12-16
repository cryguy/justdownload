package hfcache

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestParityFixture writes a small cache and local dir for
// testdata/parity.py to read with hf itself. It runs only when
// HFCACHE_PARITY_DIR names an empty folder; testdata/parity.sh sets it.
func TestParityFixture(t *testing.T) {
	work := os.Getenv("HFCACHE_PARITY_DIR")
	if work == "" {
		t.Skip("HFCACHE_PARITY_DIR not set; run testdata/parity.sh")
	}
	const (
		repoID = "jd-test/parity"
		commit = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	)
	files := []struct {
		path    string
		content string
		lfs     bool
	}{
		{"config.json", "{\"model_type\": \"gpt2\"}\n", false},
		{"a/b/c.json", "{\"nested\": true}\n", true},
	}
	cacheRoot := filepath.Join(work, "cache")
	localDir := filepath.Join(work, "local")
	r, err := NewRepo(cacheRoot, "model", repoID)
	if err != nil {
		t.Fatal(err)
	}
	l := &Linker{DisableSymlinks: os.Getenv("HFCACHE_PARITY_DISABLE_SYMLINKS") == "1"}

	type entry struct {
		Path, Content, Etag, Pointer, Blob, Lock                       string
		LocalFile, LocalMeta, LocalLock, LocalIncomplete, LocalPartial string
	}
	var out []entry
	for _, f := range files {
		etag := gitBlobSHA1(f.content)
		if f.lfs {
			sum := sha256.Sum256([]byte(f.content))
			etag = hex.EncodeToString(sum[:])
		}
		e := entry{Path: f.path, Content: f.content, Etag: etag}
		if e.Blob, err = r.BlobPath(etag); err != nil {
			t.Fatal(err)
		}
		if e.Pointer, err = r.PointerPath(commit, f.path); err != nil {
			t.Fatal(err)
		}
		if e.Lock, err = r.LockPath(etag); err != nil {
			t.Fatal(err)
		}
		partial, err := r.PartialPath(etag)
		if err != nil {
			t.Fatal(err)
		}
		unlock, err := Lock(t.Context(), e.Lock, nil)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, partial, f.content)
		if err := Commit(partial, e.Blob); err != nil {
			t.Fatal(err)
		}
		if err := l.Link(e.Blob, e.Pointer, true); err != nil {
			t.Fatal(err)
		}
		if err := unlock(); err != nil {
			t.Fatal(err)
		}

		p, err := LocalPaths(localDir, f.path)
		if err != nil {
			t.Fatal(err)
		}
		e.LocalFile, e.LocalMeta, e.LocalLock = p.FilePath, p.MetadataPath, p.LockPath
		e.LocalIncomplete, e.LocalPartial = p.IncompletePath(etag), p.PartialPath(etag)
		writeFile(t, e.LocalPartial, f.content)
		if err := Commit(e.LocalPartial, p.FilePath); err != nil {
			t.Fatal(err)
		}
		if err := WriteLocalMeta(localDir, f.path, commit, etag); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := r.WriteRef("main", commit); err != nil {
		t.Fatal(err)
	}
	if err := WriteCacheDirTag(cacheRoot); err != nil {
		t.Fatal(err)
	}
	if err := r.MarkNoExist(commit, "missing.txt"); err != nil {
		t.Fatal(err)
	}
	// A download in progress for another file: hf must ignore it.
	stray, err := r.PartialPath(gitBlobSHA1("in progress"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, stray, "half")
	writeFile(t, stray+".state", "{}")

	manifest, err := json.MarshalIndent(map[string]any{
		"repo_id": repoID, "commit": commit, "cache": cacheRoot, "local_dir": localDir,
		"folder": r.Folder, "symlinks_disabled": l.DisableSymlinks, "files": out,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(work, "manifest.json"), string(manifest))
}

func gitBlobSHA1(content string) string {
	sum := sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(content), content)))
	return hex.EncodeToString(sum[:])
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
