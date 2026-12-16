package hfcache

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Linker puts blobs into snapshots the way hf's _create_symlink does: a
// relative symlink where the folder supports symlinks, otherwise the file
// itself, moved there when the blob is new and copied when it is not. The
// zero value is ready, and it is safe for concurrent use.
type Linker struct {
	// DisableSymlinks is HF_HUB_DISABLE_SYMLINKS: never link, move or copy.
	DisableSymlinks bool
	// OnNoSymlinks, if set, is called once per folder whose probe finds no
	// symlink support, with the resolved folder. hf then warns with
	// SymlinkWarning(dir), unless HF_HUB_DISABLE_SYMLINKS_WARNING is set.
	OnNoSymlinks func(dir string)

	mu     sync.Mutex
	probed map[string]bool
}

// Link makes pointer show the content of blob. newBlob says the blob was
// just downloaded and no snapshot uses it yet, so without symlinks it may be
// moved instead of copied. Without symlinks the pointer is published
// through a temporary file, since cache readers take no lock.
func (l *Linker) Link(blob, pointer string, newBlob bool) error {
	absSrc, err := filepath.Abs(blob)
	if err != nil {
		return err
	}
	absDst, err := filepath.Abs(pointer)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(absDst), 0o777); err != nil {
		return err
	}
	supported, err := l.supportedFor(absSrc, absDst)
	if err != nil {
		return err
	}
	if supported {
		done, err := linkSymlink(absSrc, absDst)
		if done || err != nil {
			return err
		}
	}
	return publish(absSrc, absDst, newBlob)
}

// linkSymlink returns done=false when the OS refused the link for want of
// permission, which happens when the two paths are on volumes that each
// support symlinks but not between them; the caller then copies.
func linkSymlink(absSrc, absDst string) (done bool, err error) {
	_ = os.Remove(absDst)
	target := absSrc
	// filepath.Rel fails only across volumes, where Python's relpath does.
	if rel, err := filepath.Rel(filepath.Dir(absDst), absSrc); err == nil {
		target = rel
	}
	err = os.Symlink(target, absDst)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrExist) {
		if isLinkTo(absDst, absSrc) {
			return true, nil
		}
		return true, err
	}
	if errors.Is(err, fs.ErrPermission) {
		return false, nil
	}
	return true, err
}

// isLinkTo reports whether link is a symlink to the same file as target: a
// concurrent writer linked it between the remove and the symlink.
func isLinkTo(link, target string) bool {
	fi, err := os.Lstat(link)
	if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		return false
	}
	a, err := os.Stat(link)
	if err != nil {
		return false
	}
	b, err := os.Stat(target)
	if err != nil {
		return false
	}
	return os.SameFile(a, b)
}

func publish(absSrc, absDst string, newBlob bool) error {
	tmp := absDst + "." + randomHex(16) + ".tmp"
	defer func() { _ = os.Remove(tmp) }()
	var err error
	if newBlob {
		err = moveFile(absSrc, tmp)
	} else {
		err = copyFile(absSrc, tmp)
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, absDst); err != nil {
		if newBlob {
			// tmp holds the only copy of the blob: put it back so a retry
			// need not download it again.
			if back := moveFile(tmp, absSrc); back != nil {
				return errors.Join(err, back)
			}
		}
		return err
	}
	return nil
}

// supportedFor is hf's choice of where to probe: the deepest folder the two
// paths share; across volumes, no probe (symlinks then work off Windows);
// the pointer's folder when the shared folder is not writable.
func (l *Linker) supportedFor(absSrc, absDst string) (bool, error) {
	common, ok := commonPath(absSrc, absDst)
	if !ok {
		return !isWindows && !l.DisableSymlinks, nil
	}
	supported, err := l.symlinksSupported(common)
	if err == nil {
		return supported, nil
	}
	if errors.Is(err, fs.ErrPermission) || isReadOnlyFS(err) {
		return l.symlinksSupported(filepath.Dir(absDst))
	}
	return false, err
}

// symlinksSupported probes dir once per Linker by making a relative symlink
// in a temporary folder there, as hf's are_symlinks_supported does.
func (l *Linker) symlinksSupported(dir string) (bool, error) {
	if l.DisableSymlinks {
		return false, nil
	}
	key := resolvePath(dir)
	l.mu.Lock()
	supported, ok := l.probed[key]
	l.mu.Unlock()
	if ok {
		return supported, nil
	}
	supported, err := probeSymlink(key)
	if err != nil {
		return false, err
	}
	l.mu.Lock()
	_, seen := l.probed[key]
	if l.probed == nil {
		l.probed = make(map[string]bool)
	}
	l.probed[key] = supported
	l.mu.Unlock()
	if !supported && !seen && l.OnNoSymlinks != nil {
		l.OnNoSymlinks(key)
	}
	return supported, nil
}

func probeSymlink(dir string) (bool, error) {
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return false, err
	}
	tmp, err := os.MkdirTemp(dir, "tmp")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	f, err := os.Create(filepath.Join(tmp, "dummy_file_src"))
	if err != nil {
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	return os.Symlink("dummy_file_src", filepath.Join(tmp, "dummy_file_dst")) == nil, nil
}

// resolvePath is Python's Path.resolve(): absolute, symlinks resolved as
// far as the path exists.
func resolvePath(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

// commonPath is Python's os.path.commonpath for two absolute paths; ok is
// false when they are on different volumes.
func commonPath(a, b string) (string, bool) {
	va, vb := filepath.VolumeName(a), filepath.VolumeName(b)
	if !sameName(va, vb) {
		return "", false
	}
	pa := strings.Split(strings.Trim(a[len(va):], string(filepath.Separator)), string(filepath.Separator))
	pb := strings.Split(strings.Trim(b[len(vb):], string(filepath.Separator)), string(filepath.Separator))
	n := 0
	for n < len(pa) && n < len(pb) && pa[n] != "" && sameName(pa[n], pb[n]) {
		n++
	}
	return va + string(filepath.Separator) + strings.Join(pa[:n], string(filepath.Separator)), true
}

func sameName(a, b string) bool {
	if isWindows {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// SymlinkWarning is the warning hf prints once for a folder without symlink
// support.
func SymlinkWarning(cacheDir string) string {
	msg := "`huggingface_hub` cache-system uses symlinks by default to" +
		" efficiently store duplicated files but your machine does not" +
		" support them in " + cacheDir + ". Caching files will still work" +
		" but in a degraded version that might require more space on" +
		" your disk. This warning can be disabled by setting the" +
		" `HF_HUB_DISABLE_SYMLINKS_WARNING` environment variable. For" +
		" more details, see" +
		" https://huggingface.co/docs/huggingface_hub/how-to-cache#limitations."
	if isWindows {
		msg += "\nTo support symlinks on Windows, you either need to" +
			" activate Developer Mode or to run Python as an" +
			" administrator. In order to activate developer mode," +
			" see this article:" +
			" https://docs.microsoft.com/en-us/windows/apps/get-started/enable-your-device-for-development"
	}
	return msg
}

// Commit moves a finished download from partial to dst (a blob, or a file
// in a local dir) the way hf's _chmod_and_move does. The partial must be
// closed: Windows refuses to rename an open file.
//
// The file first takes the mode a new file gets in the partial's folder,
// found by creating one there: the download was written with private
// permissions, and the process umask cannot be read without changing it.
// An existing dst is replaced, a symlink there included, never written
// through.
func Commit(partial, dst string) error {
	applyFolderMode(partial)
	if _, err := os.Lstat(dst); err == nil {
		return replaceNoMatterWhat(partial, dst)
	}
	return moveFile(partial, dst)
}

// applyFolderMode copies hf: a failure leaves the mode as it is, and hf
// only logs it.
func applyFolderMode(path string) {
	probe := filepath.Join(filepath.Dir(path), "tmp_"+uuid4())
	f, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE, 0o666)
	if err != nil {
		return
	}
	defer func() { _ = os.Remove(probe) }()
	fi, err := f.Stat()
	_ = f.Close()
	if err != nil {
		return
	}
	_ = os.Chmod(path, fi.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky))
}

// replaceNoMatterWhat replaces dst with src. Some mounts refuse a rename
// over an existing file; then the new file is staged next to dst, the old
// one moved aside, and put back if the last move fails. Unlike hf, a
// failure moves the staged file back to src instead of deleting it: it is
// a whole download.
func replaceNoMatterWhat(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil {
		return nil
	}
	dir, base := filepath.Dir(dst), filepath.Base(dst)
	staged := filepath.Join(dir, "."+base+"."+randomHex(4)+".new")
	backup := filepath.Join(dir, "."+base+"."+randomHex(4)+".old")
	unstage := func(err error) error {
		if back := moveFile(staged, src); back != nil {
			return errors.Join(err, back)
		}
		return err
	}
	if err := moveFile(src, staged); err != nil {
		return err
	}
	if err := os.Rename(dst, backup); err != nil {
		return unstage(err)
	}
	if moveErr := moveFile(staged, dst); moveErr != nil {
		if _, err := os.Lstat(dst); err == nil {
			if err := os.Remove(dst); err != nil {
				return unstage(fmt.Errorf("could not restore previous destination '%s' from '%s': %w", dst, backup, err))
			}
		}
		if err := os.Rename(backup, dst); err != nil {
			return unstage(fmt.Errorf("could not restore previous destination '%s' from '%s': %w", dst, backup, err))
		}
		return unstage(moveErr)
	}
	// hf only logs a backup it cannot remove, and leaves it.
	_ = os.Remove(backup)
	return nil
}

// moveFile is Python's shutil.move for a file with hf's copy function: a
// rename, or a copy with mode and times then a delete when the rename fails
// (across volumes). A failed copy is removed from dst, where shutil leaves
// it: dst may be a blob path, which must never hold half a file.
func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyFile(src, dst); err != nil {
		_ = os.Remove(dst)
		return err
	}
	if fi, err := os.Stat(src); err == nil {
		_ = os.Chmod(dst, fi.Mode().Perm())
		_ = os.Chtimes(dst, time.Time{}, fi.ModTime())
	}
	return os.Remove(src)
}

// copyFile is Python's shutil.copyfile: the content only.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func uuid4() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
