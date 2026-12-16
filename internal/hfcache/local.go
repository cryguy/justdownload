package hfcache

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// LocalFilePaths are the files behind one repo file downloaded with
// --local-dir, as hf's get_local_download_paths names them. On Windows a
// path longer than hf's limit is in its \\?\ form, as hf has it.
type LocalFilePaths struct {
	// FilePath is where the file goes: <local dir>/<path>.
	FilePath string
	// LockPath is the file hf locks while it checks, writes or reads the
	// file and its metadata.
	LockPath string
	// MetadataPath holds the commit, etag and time of the download.
	MetadataPath string
}

// IncompletePath is the name hf 1.x downloads to and resumes by appending;
// hf 2.x adds a random part to it. justdownload never writes it.
func (p LocalFilePaths) IncompletePath(etag string) string {
	return extendedPath(p.downloadName(etag)+".incomplete", 255)
}

// PartialPath is where justdownload downloads the file with this etag: next
// to hf's name, under a suffix no hf version reads.
func (p LocalFilePaths) PartialPath(etag string) string {
	return extendedPath(p.downloadName(etag)+".partial", 255)
}

func (p LocalFilePaths) downloadName(etag string) string {
	sum := sha1.Sum([]byte(filepath.Base(p.MetadataPath)))
	return filepath.Join(filepath.Dir(p.MetadataPath), base64.URLEncoding.EncodeToString(sum[:])+"."+etag)
}

// LocalPaths returns the paths for path (the repo path, '/'-separated)
// under localDir, refusing a path that could escape it. Like hf it creates
// the folders they sit in, and <local dir>/.cache/huggingface with its
// CACHEDIR.TAG and a .gitignore of "*".
func LocalPaths(localDir, path string) (LocalFilePaths, error) {
	rel, err := relativeFilename(path)
	if err != nil {
		return LocalFilePaths{}, err
	}
	// hf holds the folder as a pathlib.Path, which drops "." parts and
	// doubled or trailing separators.
	localDir = filepath.Clean(localDir)
	hfDir, err := localHFDir(localDir)
	if err != nil {
		return LocalFilePaths{}, err
	}
	metadata := joinPython(filepath.Join(hfDir, "download"), rel) + ".metadata"
	p := LocalFilePaths{
		FilePath:     extendedPath(joinPython(localDir, rel), 247),
		LockPath:     extendedPath(strings.TrimSuffix(metadata, ".metadata")+".lock", 247),
		MetadataPath: extendedPath(metadata, 247),
	}
	if err := os.MkdirAll(filepath.Dir(p.FilePath), 0o777); err != nil {
		return LocalFilePaths{}, err
	}
	if err := os.MkdirAll(filepath.Dir(p.MetadataPath), 0o777); err != nil {
		return LocalFilePaths{}, err
	}
	return p, nil
}

// localHFDir is hf's _huggingface_dir. A failure to tag the folder or write
// its .gitignore is ignored, as hf ignores it.
func localHFDir(localDir string) (string, error) {
	dir := filepath.Join(localDir, ".cache", "huggingface")
	target := extendedPath(dir, 247)
	if err := os.MkdirAll(target, 0o777); err != nil {
		return "", err
	}
	_ = WriteCacheDirTag(target)
	gitignore := filepath.Join(target, ".gitignore")
	if _, err := os.Stat(gitignore); err == nil {
		return dir, nil
	}
	lockPath := filepath.Join(target, ".gitignore.lock")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if unlock, err := Lock(ctx, lockPath, nil); err == nil {
		_ = os.WriteFile(gitignore, []byte("*"), 0o666)
		_ = unlock()
	}
	_ = os.Remove(lockPath)
	return dir, nil
}

// LocalMeta is what hf records about a file downloaded to a local dir.
type LocalMeta struct {
	Commit string
	Etag   string
	// Timestamp is when the metadata was written, in Unix seconds.
	Timestamp float64
}

// ReadLocalMeta reads the metadata hf keeps for path under localDir, as
// hf's read_download_metadata does. It returns nil when there is none, when
// the file is missing, or when the file changed after the metadata was
// written (mtime more than 1 s past it). Metadata it cannot read or parse
// is deleted, as hf deletes it. The caller holds LockPath when it must not
// race a writer.
func ReadLocalMeta(localDir, path string) (*LocalMeta, error) {
	p, err := LocalPaths(localDir, path)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p.MetadataPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	meta, ok := parseLocalMeta(b)
	if err != nil || !ok {
		_ = os.Remove(p.MetadataPath)
		return nil, nil
	}
	fi, err := os.Stat(p.FilePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	mtime := float64(fi.ModTime().UnixNano()) / 1e9
	if mtime-1 <= meta.Timestamp {
		return meta, nil
	}
	return nil, nil
}

// parseLocalMeta reads three lines as Python's readline().strip() does:
// commit, etag, a float timestamp.
func parseLocalMeta(b []byte) (*LocalMeta, bool) {
	lines := strings.SplitN(pythonText(b), "\n", 4)
	for len(lines) < 3 {
		lines = append(lines, "")
	}
	ts, err := strconv.ParseFloat(strings.TrimSpace(lines[2]), 64)
	if err != nil {
		return nil, false
	}
	return &LocalMeta{
		Commit:    strings.TrimSpace(lines[0]),
		Etag:      strings.TrimSpace(lines[1]),
		Timestamp: ts,
	}, true
}

// WriteLocalMeta records that the file at path under localDir is etag at
// commit, as of now, as hf's write_download_metadata does. The caller holds
// LockPath.
func WriteLocalMeta(localDir, path, commit, etag string) error {
	p, err := LocalPaths(localDir, path)
	if err != nil {
		return err
	}
	return writeLocalMeta(p.MetadataPath, commit, etag, time.Now())
}

func writeLocalMeta(metadataPath, commit, etag string, now time.Time) error {
	content := commit + "\n" + etag + "\n" + pythonFloat(float64(now.UnixNano())/1e9) + "\n"
	return os.WriteFile(metadataPath, []byte(textLines(content)), 0o666)
}

// pythonFloat formats f as Python's str(float) does for a timestamp.
func pythonFloat(f float64) string {
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(s, ".eEn") {
		s += ".0"
	}
	return s
}
