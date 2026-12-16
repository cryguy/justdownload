// Package hfcache writes the Hugging Face cache and --local-dir layouts the
// way huggingface_hub 2.7.0 does, so hf, transformers and `hf cache` read
// what justdownload wrote as already downloaded, and takes hf's lock files
// with the same kind of lock hf (Python filelock) takes.
//
// Cache layout, under a cache root (HF_HUB_CACHE):
//
//	CACHEDIR.TAG
//	.locks/<folder>/<etag>.lock
//	<folder>/blobs/<etag>             the file, named by its etag
//	<folder>/blobs/<etag>.partial     ours, while downloading
//	<folder>/snapshots/<commit>/<path> a relative symlink to the blob
//	<folder>/refs/<revision>          the commit a branch or tag points to
//	<folder>/.no_exist/<commit>/<path> an empty marker for a missing file
//
// where <folder> is RepoFolderName. hf 1.x appends to any
// blobs/<etag>.incomplete it finds, so the partial is named so no hf version
// reads it.
package hfcache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const cacheDirTagContent = "Signature: 8a477f597d28d172789f06886806bc55\n" +
	"# This file is a cache directory tag created by huggingface_hub.\n" +
	"# For information about cache directory tags, see:\n" +
	"#\thttps://bford.info/cachedir/\n"

// safeComponent is hf's check on the commits and etags the server returns
// before it uses them as file names: they cannot leave their folder.
var safeComponent = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// RepoFolderName is the folder a repo gets in the cache:
// models--org--name, datasets--org--name, spaces--org--name.
func RepoFolderName(repoType, repoID string) string {
	return repoType + "s--" + strings.ReplaceAll(repoID, "/", "--")
}

// Repo is one repo's folder inside a cache root.
type Repo struct {
	// Root is the cache root, HF_HUB_CACHE.
	Root string
	// Folder is RepoFolderName of the repo.
	Folder string
}

// NewRepo returns the repo's place in the cache at root. It refuses a repo
// type or id that would not make a single folder name.
func NewRepo(root, repoType, repoID string) (Repo, error) {
	if repoType == "" || repoID == "" {
		return Repo{}, fmt.Errorf("hfcache: empty repo type or id")
	}
	folder := RepoFolderName(repoType, repoID)
	if strings.ContainsAny(folder, `/\:`+"\x00") {
		return Repo{}, fmt.Errorf("hfcache: repo %q of type %q cannot be a cache folder", repoID, repoType)
	}
	return Repo{Root: root, Folder: folder}, nil
}

// Dir is the repo's folder, hf's storage_folder.
func (r Repo) Dir() string {
	return filepath.Join(r.Root, r.Folder)
}

// BlobPath is where the file with this etag lives.
func (r Repo) BlobPath(etag string) (string, error) {
	if err := checkEtag(etag); err != nil {
		return "", err
	}
	return filepath.Join(r.Dir(), "blobs", etag), nil
}

// PartialPath is where the file with this etag is downloaded to.
func (r Repo) PartialPath(etag string) (string, error) {
	blob, err := r.BlobPath(etag)
	if err != nil {
		return "", err
	}
	return blob + ".partial", nil
}

// LockPath is the file hf locks while it writes the blob with this etag.
func (r Repo) LockPath(etag string) (string, error) {
	if err := checkEtag(etag); err != nil {
		return "", err
	}
	return filepath.Join(r.Root, ".locks", r.Folder, etag+".lock"), nil
}

// PointerPath is where the file at path (the repo path, '/'-separated)
// appears in the snapshot of commit. It refuses a path hf refuses: a '..'
// segment, or an absolute, drive or UNC path under either OS's rules.
func (r Repo) PointerPath(commit, path string) (string, error) {
	if err := checkCommit(commit); err != nil {
		return "", err
	}
	rel, err := relativeFilename(path)
	if err != nil {
		return "", err
	}
	snapshots := filepath.Join(r.Dir(), "snapshots")
	pointer := joinPython(joinPython(snapshots, commit), rel)
	if !strictlyInside(snapshots, pointer) {
		return "", fmt.Errorf("hfcache: invalid pointer path: cannot create pointer path in snapshot folder for commit %q and file %q", commit, path)
	}
	return pointer, nil
}

// WriteRef records that revision (a branch or tag) points at commit. Like
// hf it does nothing when revision is the commit itself, writes only when
// the ref is missing or different, so a read-only cache that is already
// right is never written, and replaces the ref through a temporary file so
// a reader never sees half a ref.
func (r Repo) WriteRef(revision, commit string) error {
	if revision == commit {
		return nil
	}
	if err := checkCommit(commit); err != nil {
		return err
	}
	ref, err := r.refPath(revision)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(ref), 0o777); err != nil {
		return err
	}
	if got, err := os.ReadFile(ref); err == nil && pythonText(got) == commit {
		return nil
	}
	tmp := filepath.Join(filepath.Dir(ref), filepath.Base(ref)+"."+randomHex(4)+".tmp")
	if err := os.WriteFile(tmp, []byte(commit), 0o666); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, ref); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ReadRef returns the commit recorded for revision, as hf reads it: the
// whole file, nothing trimmed. ok is false when no ref is recorded.
func (r Repo) ReadRef(revision string) (commit string, ok bool, err error) {
	ref, err := r.refPath(revision)
	if err != nil {
		return "", false, err
	}
	b, err := os.ReadFile(ref)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return pythonText(b), true, nil
}

// MarkNoExist records that path does not exist at commit, as hf does when
// the Hub answers 404 for a file. hf ignores a failure here (it logs it) and
// then records the ref with WriteRef.
func (r Repo) MarkNoExist(commit, path string) error {
	if err := checkCommit(commit); err != nil {
		return err
	}
	rel, err := relativeFilename(path)
	if err != nil {
		return err
	}
	marker := joinPython(filepath.Join(r.Dir(), ".no_exist", commit), rel)
	if _, err := os.Stat(marker); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(marker), 0o777); err != nil {
		return err
	}
	f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE, 0o666)
	if err != nil {
		return err
	}
	return f.Close()
}

// WriteCacheDirTag writes CACHEDIR.TAG into dir unless one is there, with
// hf's content and line endings, so backup tools skip the cache. hf ignores
// a failure here.
func WriteCacheDirTag(dir string) error {
	tag := filepath.Join(dir, "CACHEDIR.TAG")
	if _, err := os.Stat(tag); err == nil {
		return nil
	}
	return os.WriteFile(tag, []byte(textLines(cacheDirTagContent)), 0o666)
}

func (r Repo) refPath(revision string) (string, error) {
	refs := filepath.Join(r.Dir(), "refs")
	ref := joinPython(refs, filepath.FromSlash(revision))
	if revision == "" || !strictlyInside(refs, ref) {
		return "", fmt.Errorf("hfcache: invalid revision %q", revision)
	}
	return ref, nil
}

func checkEtag(etag string) error {
	if !safeComponent.MatchString(etag) {
		return fmt.Errorf("hfcache: invalid etag %q", etag)
	}
	return nil
}

func checkCommit(commit string) error {
	if !safeComponent.MatchString(commit) {
		return fmt.Errorf("hfcache: invalid commit hash %q", commit)
	}
	return nil
}

// ValidateFilename refuses a repo path that could escape the folder it is
// joined onto, under POSIX and Windows rules both, as hf's
// _validate_relative_filename does: a '..' segment ('/' or '\' separated),
// an absolute path, a drive ("C:\x", "D:x") or a UNC path.
func ValidateFilename(path string) error {
	for _, seg := range strings.Split(strings.ReplaceAll(path, `\`, "/"), "/") {
		if seg == ".." {
			return fmt.Errorf("invalid filename '%s': cannot contain a '..' path segment. Please ask the repository owner to rename this file", path)
		}
	}
	if strings.HasPrefix(path, "/") {
		return anchoredError(path)
	}
	for _, part := range strings.Split(path, "/") {
		if windowsAnchored(part) {
			return anchoredError(path)
		}
	}
	return nil
}

func anchoredError(path string) error {
	return fmt.Errorf("invalid filename '%s': cannot be an absolute, drive-relative or UNC path. Please ask the repository owner to rename this file", path)
}

// windowsAnchored reports whether PureWindowsPath(part) has a drive or a
// root: it starts with a separator, or its second character is a colon
// (Python's ntpath takes any first character as a drive).
func windowsAnchored(part string) bool {
	if part == "" {
		return false
	}
	if part[0] == '\\' || part[0] == '/' {
		return true
	}
	r := []rune(part)
	return len(r) >= 2 && r[1] == ':'
}

// relativeFilename validates path and turns its '/' into the OS separator,
// as hf's os.path.join(*filename.split("/")) does.
func relativeFilename(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("hfcache: empty filename")
	}
	if err := ValidateFilename(path); err != nil {
		return "", err
	}
	parts := strings.Split(path, "/")
	rel := parts[0]
	for _, p := range parts[1:] {
		rel = joinPython(rel, p)
	}
	return rel, nil
}

// joinPython joins like Python's os.path.join for two relative-safe parts:
// no cleaning, and no doubled separator.
func joinPython(a, b string) string {
	if a == "" || os.IsPathSeparator(a[len(a)-1]) {
		return a + b
	}
	return a + string(filepath.Separator) + b
}

// strictlyInside reports whether path, made absolute, lies below dir.
func strictlyInside(dir, path string) bool {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absDir, absPath)
	if err != nil || rel == "." {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// pythonText decodes file bytes the way Python's text mode reads them:
// "\r\n" and "\r" become "\n".
func pythonText(b []byte) string {
	s := strings.ReplaceAll(string(b), "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}
