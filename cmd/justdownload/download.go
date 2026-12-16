package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cryguy/justdownload/internal/fetch"
	"github.com/cryguy/justdownload/internal/hfcache"
	"github.com/cryguy/justdownload/internal/hub"
)

var (
	commitHash = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sha256Hex  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// cliError is printed as is, like hf's CLIError.
type cliError struct{ msg string }

func (e *cliError) Error() string { return e.msg }

// valueError is a Python ValueError: hf prints "Invalid value. <msg>".
type valueError struct{ msg string }

func (e *valueError) Error() string { return "Invalid value. " + e.msg }

// localEntryNotFound is hf's LocalEntryNotFoundError, printed with its cause.
type localEntryNotFound struct {
	msg   string
	cause error
}

func (e *localEntryNotFound) Error() string {
	if e.cause != nil {
		return "Local entry not found. " + cliMessage(e.cause)
	}
	return "Local entry not found. " + e.msg
}

func (e *localEntryNotFound) Unwrap() error { return e.cause }

// offlineError is what hf's HTTP layer raises for any request in offline mode.
type offlineError struct{ url string }

func (e *offlineError) Error() string {
	return "Cannot reach " + e.url + ": offline mode is enabled. To disable it, please unset the `HF_HUB_OFFLINE` environment variable."
}

// fileError names the file a download error belongs to.
type fileError struct {
	path string
	err  error
}

func (e *fileError) Error() string { return e.err.Error() }
func (e *fileError) Unwrap() error { return e.err }

// cliMessage is what follows "Error: " for err.
func cliMessage(err error) string {
	var hubErr *hub.Error
	if errors.As(err, &hubErr) {
		return hubErr.CLIMessage()
	}
	var fe *fileError
	if errors.As(err, &fe) {
		switch {
		case errors.Is(fe.err, fetch.ErrStalled):
			return fmt.Sprintf("Download of '%s' stalled: no data arrived for %s. Every byte received so far is kept; run the same command again to continue.", fe.path, stallLimit)
		case errors.Is(fe.err, fetch.ErrDigest):
			return fmt.Sprintf("Download of '%s' failed its checksum twice. The file on disk was discarded.", fe.path)
		case errors.Is(fe.err, fetch.ErrSize):
			return fmt.Sprintf("Download of '%s' failed: %v", fe.path, fe.err)
		}
		return cliMessage(fe.err)
	}
	return err.Error()
}

const stallLimit = 10 * time.Minute

// dryRunInfo is hf's DryRunFileInfo.
type dryRunInfo struct {
	commit       string
	size         int64 // -1 when unknown
	filename     string
	cached       bool
	localPath    string
	willDownload bool
}

// downloader runs one invocation against the Hub and the cache.
type downloader struct {
	o        *options
	env      hub.Env
	hub      *hub.Client
	http     *http.Client
	p        *printer
	board    *board
	cacheDir string
	localDir string // "" for the cache
	repoType string
	repoID   string
	linker   *hfcache.Linker
	sleep    func(ctx context.Context, d time.Duration) error
	now      func() time.Time
}

func (d *downloader) offline() bool { return d.env.Offline }

// retry calls f until it succeeds, fails for good, or fails for stallLimit
// in a row.
func (d *downloader) retry(ctx context.Context, f func() error) error {
	start := d.now()
	backoff := time.Second
	for {
		err := f()
		if err == nil {
			return nil
		}
		temporary, after := hub.Temporary(err)
		if !temporary || d.now().Sub(start) >= stallLimit {
			return err
		}
		wait := backoff
		if after > 0 {
			wait = after
		}
		if err := d.sleep(ctx, wait); err != nil {
			return err
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func (d *downloader) resolve(ctx context.Context, revision, path string) (hub.FileMeta, error) {
	if d.offline() {
		return hub.FileMeta{}, &offlineError{d.hub.FileURL(d.repoType, d.repoID, revision, path)}
	}
	return d.hub.Resolve(ctx, d.repoType, d.repoID, revision, path)
}

func (d *downloader) resolveRetrying(ctx context.Context, revision, path string) (hub.FileMeta, error) {
	var meta hub.FileMeta
	err := d.retry(ctx, func() error {
		var err error
		meta, err = d.resolve(ctx, revision, path)
		return err
	})
	return meta, err
}

// raisedAtOnce reports the lookup errors hf raises without looking in the
// cache: the repo exists but the revision or file does not.
func raisedAtOnce(err error) bool {
	hubErr, ok := errors.AsType[*hub.Error](err)
	return ok && (hubErr.Kind == hub.KindEntryNotFound || hubErr.Kind == hub.KindRevisionNotFound)
}

// raiseHeadError is hf's _raise_on_head_call_error. A *hub.Error already
// prints the way hf wraps it.
func (d *downloader) raiseHeadError(err error) error {
	if d.o.force {
		if _, ok := errors.AsType[*offlineError](err); ok {
			return &valueError{"Cannot pass 'force_download=True' when offline mode is enabled."}
		}
		return &valueError{"Force download failed due to the above error."}
	}
	if _, ok := errors.AsType[*hub.Error](err); ok {
		return err
	}
	return &localEntryNotFound{cause: err}
}

// fileToCache is hf's _hf_hub_download_to_cache_dir with a resumable fetch.
func (d *downloader) fileToCache(ctx context.Context, repo hfcache.Repo, revision, filename string) (string, *dryRunInfo, error) {
	if commitHash.MatchString(revision) {
		pointer, err := repo.PointerPath(revision, filename)
		if err != nil {
			return "", nil, &valueError{err.Error()}
		}
		if size, ok := fileSize(pointer); ok {
			if d.o.dryRun {
				return "", &dryRunInfo{revision, size, filename, true, pointer, d.o.force}, nil
			}
			if !d.o.force {
				return pointer, nil, nil
			}
		}
	}

	meta, headErr := d.resolve(ctx, revision, filename)
	if headErr != nil {
		if raisedAtOnce(headErr) {
			return "", nil, headErr
		}
		if !d.o.force {
			commit := revision
			if !commitHash.MatchString(revision) {
				commit, _, _ = repo.ReadRef(revision)
			}
			if commit != "" {
				pointer, err := repo.PointerPath(commit, filename)
				if err == nil {
					if size, ok := fileSize(pointer); ok {
						if d.o.dryRun {
							return "", &dryRunInfo{commit, size, filename, true, pointer, false}, nil
						}
						return pointer, nil, nil
					}
				}
			}
			if temporary, _ := hub.Temporary(headErr); temporary {
				meta, headErr = d.resolveRetrying(ctx, revision, filename)
			}
		}
		if headErr != nil {
			return "", nil, d.raiseHeadError(headErr)
		}
	}

	blob, err := repo.BlobPath(meta.ETag)
	if err != nil {
		return "", nil, &valueError{err.Error()}
	}
	pointer, err := repo.PointerPath(meta.Commit, filename)
	if err != nil {
		return "", nil, &valueError{err.Error()}
	}
	if d.o.dryRun {
		_, pointerOK := fileSize(pointer)
		_, blobOK := fileSize(blob)
		cached := pointerOK || blobOK
		return "", &dryRunInfo{meta.Commit, meta.Size, filename, cached, pointer, d.o.force || !cached}, nil
	}
	if _, ok := fileSize(pointer); ok && !d.o.force {
		repo.WriteRef(revision, meta.Commit)
		return pointer, nil, nil
	}
	for _, dir := range []string{filepath.Dir(blob), filepath.Dir(pointer)} {
		if err := os.MkdirAll(dir, 0o777); err != nil {
			return "", nil, err
		}
	}
	hfcache.WriteCacheDirTag(d.cacheDir)
	if err := repo.WriteRef(revision, meta.Commit); err != nil {
		return "", nil, err
	}

	lockPath, err := repo.LockPath(meta.ETag)
	if err != nil {
		return "", nil, &valueError{err.Error()}
	}
	unlock, err := d.lock(ctx, lockPath)
	if err != nil {
		return "", nil, err
	}
	defer unlock()

	if _, ok := fileSize(pointer); ok && !d.o.force {
		return pointer, nil, nil
	}
	if _, ok := fileSize(blob); ok && !d.o.force {
		if err := d.link(blob, pointer, false); err != nil {
			return "", nil, err
		}
		return pointer, nil, nil
	}
	partial, err := repo.PartialPath(meta.ETag)
	if err != nil {
		return "", nil, &valueError{err.Error()}
	}
	if err := d.fetch(ctx, meta, filename, partial, blob); err != nil {
		return "", nil, err
	}
	if err := d.link(blob, pointer, true); err != nil {
		return "", nil, err
	}
	return pointer, nil, nil
}

// fileToLocalDir is hf's _hf_hub_download_to_local_dir with a resumable fetch.
func (d *downloader) fileToLocalDir(ctx context.Context, revision, filename string) (string, *dryRunInfo, error) {
	paths, err := hfcache.LocalPaths(d.localDir, filename)
	if err != nil {
		return "", nil, &valueError{err.Error()}
	}
	meta0, _ := hfcache.ReadLocalMeta(d.localDir, filename)
	if commitHash.MatchString(revision) && isFile(paths.FilePath) && meta0 != nil && meta0.Commit == revision {
		if d.o.dryRun {
			size, _ := fileSize(paths.FilePath)
			return "", &dryRunInfo{revision, size, filename, true, paths.FilePath, d.o.force}, nil
		}
		if !d.o.force {
			return paths.FilePath, nil, nil
		}
	}

	meta, headErr := d.resolve(ctx, revision, filename)
	if headErr != nil {
		if raisedAtOnce(headErr) {
			return "", nil, headErr
		}
		if isFile(paths.FilePath) {
			if d.o.dryRun || !d.o.force {
				d.p.log(fmt.Sprintf("Couldn't access the Hub to check for update but local file already exists. Defaulting to existing file. (error: %s)", cliMessage(headErr)))
			}
			if d.o.dryRun && meta0 != nil {
				size, _ := fileSize(paths.FilePath)
				return "", &dryRunInfo{meta0.Commit, size, filename, true, paths.FilePath, d.o.force}, nil
			}
			if !d.o.force {
				return paths.FilePath, nil, nil
			}
		} else if !d.o.force {
			if temporary, _ := hub.Temporary(headErr); temporary {
				meta, headErr = d.resolveRetrying(ctx, revision, filename)
			}
		}
		if headErr != nil {
			return "", nil, d.raiseHeadError(headErr)
		}
	}

	unlock, err := d.lock(ctx, paths.LockPath)
	if err != nil {
		return "", nil, err
	}
	defer unlock()

	local, _ := hfcache.ReadLocalMeta(d.localDir, filename)
	if !d.o.force && isFile(paths.FilePath) {
		if local != nil && local.Etag == meta.ETag {
			if d.o.dryRun {
				return "", &dryRunInfo{meta.Commit, meta.Size, filename, true, paths.FilePath, false}, nil
			}
			return paths.FilePath, nil, hfcache.WriteLocalMeta(d.localDir, filename, meta.Commit, meta.ETag)
		}
		if local == nil && sha256Hex.MatchString(meta.ETag) && fileSHA256(paths.FilePath) == meta.ETag {
			if d.o.dryRun {
				return "", &dryRunInfo{meta.Commit, meta.Size, filename, true, paths.FilePath, false}, nil
			}
			return paths.FilePath, nil, hfcache.WriteLocalMeta(d.localDir, filename, meta.Commit, meta.ETag)
		}
	}
	if !d.o.force {
		if cached := d.cachedPointer(meta.Commit, filename); cached != "" {
			if d.o.dryRun {
				return "", &dryRunInfo{meta.Commit, meta.Size, filename, true, paths.FilePath, false}, nil
			}
			if err := copyInto(cached, paths.FilePath); err != nil {
				return "", nil, err
			}
			return paths.FilePath, nil, hfcache.WriteLocalMeta(d.localDir, filename, meta.Commit, meta.ETag)
		}
	}
	if d.o.dryRun {
		return "", &dryRunInfo{meta.Commit, meta.Size, filename, isFile(paths.FilePath), paths.FilePath, true}, nil
	}
	if err := os.MkdirAll(filepath.Dir(paths.FilePath), 0o777); err != nil {
		return "", nil, err
	}
	if err := d.fetch(ctx, meta, filename, paths.PartialPath(meta.ETag), paths.FilePath); err != nil {
		return "", nil, err
	}
	return paths.FilePath, nil, hfcache.WriteLocalMeta(d.localDir, filename, meta.Commit, meta.ETag)
}

// cachedPointer is try_to_load_from_cache for one commit: the file's
// snapshot path if the cache already holds it.
func (d *downloader) cachedPointer(commit, filename string) string {
	repo, err := hfcache.NewRepo(d.cacheDir, d.repoType, d.repoID)
	if err != nil {
		return ""
	}
	pointer, err := repo.PointerPath(commit, filename)
	if err != nil {
		return ""
	}
	if isFile(pointer) {
		return pointer
	}
	return ""
}

// fetch downloads one file to partial, then moves it to dest.
func (d *downloader) fetch(ctx context.Context, meta hub.FileMeta, filename, partial, dest string) error {
	if err := os.MkdirAll(filepath.Dir(partial), 0o777); err != nil {
		return err
	}
	if meta.Size > 0 {
		d.checkDiskSpace(meta.Size, filepath.Dir(partial))
		d.checkDiskSpace(meta.Size, filepath.Dir(dest))
	}
	digest := fetch.Digest{}
	switch {
	case sha256Hex.MatchString(meta.ETag):
		digest = fetch.Digest{Algo: fetch.SHA256, Hex: meta.ETag}
	case commitHash.MatchString(meta.ETag):
		digest = fetch.Digest{Algo: fetch.GitSHA1, Hex: meta.ETag}
	}
	linker := &hubLinker{d: d, commit: meta.Commit, path: filename, etag: meta.ETag}
	linker.set(meta.Location)
	fp := d.board.add(filename, meta.Size)
	err := fetch.Download(ctx, fetch.File{Path: partial, Size: meta.Size, Digest: digest}, linker, fetch.Options{
		Connections: d.o.connections,
		StallLimit:  stallLimit,
		OnProgress:  fp.update,
	})
	if err != nil {
		fp.fail(err)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &fileError{filename, err}
	}
	if err := hfcache.Commit(partial, dest); err != nil {
		fp.fail(err)
		return err
	}
	fp.done()
	return nil
}

func (d *downloader) link(blob, pointer string, newBlob bool) error {
	return d.linker.Link(blob, pointer, newBlob)
}

func (d *downloader) lock(ctx context.Context, path string) (func() error, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return nil, err
	}
	return hfcache.Lock(ctx, path, func(waited time.Duration) {
		d.p.log(fmt.Sprintf("Still waiting to acquire lock on %s (elapsed: %.1f seconds)", path, waited.Seconds()))
	})
}

func (d *downloader) checkDiskSpace(size int64, dir string) {
	free, ok := freeSpace(dir)
	if !ok || free >= uint64(size) {
		return
	}
	d.p.log(fmt.Sprintf("Not enough free disk space to download the file. The expected file size is: %.2f MB. The target location %s only has %.2f MB free disk space.", float64(size)/1e6, dir, float64(free)/1e6))
}

// hubLinker hands fetch the file's CDN link and asks the Hub for a new one,
// pinned to the commit, when the CDN refuses it.
type hubLinker struct {
	d      *downloader
	commit string
	path   string
	etag   string

	mu  sync.Mutex
	cur fetch.Link
}

func (l *hubLinker) set(url string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cur = fetch.Link{URL: url, Header: l.d.hub.Header(url)}
}

func (l *hubLinker) Link(context.Context) (fetch.Link, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cur, nil
}

func (l *hubLinker) Refresh(ctx context.Context, _ fetch.Link) (fetch.Link, error) {
	meta, err := l.d.resolveRetrying(ctx, l.commit, l.path)
	if err != nil {
		return fetch.Link{}, err
	}
	if meta.ETag != l.etag {
		return fetch.Link{}, fmt.Errorf("'%s' changed on the Hub during the download (etag %s, now %s)", l.path, l.etag, meta.ETag)
	}
	l.set(meta.Location)
	return l.Link(ctx)
}

// snapshot is hf's snapshot_download.
func (d *downloader) snapshot(ctx context.Context, revision string, allow, ignore []string) (string, []dryRunInfo, error) {
	if d.o.maxWorkers < 1 {
		return "", nil, &valueError{"max_workers must be greater than 0"}
	}
	repo, err := hfcache.NewRepo(d.cacheDir, d.repoType, d.repoID)
	if err != nil {
		return "", nil, &valueError{err.Error()}
	}
	treeDir := repo.Dir()
	if d.localDir != "" {
		treeDir = filepath.Join(d.localDir, ".cache", "huggingface")
	}

	commit := ""
	if commitHash.MatchString(revision) {
		commit = revision
	}
	var entries []hub.Entry
	apiErr := d.listing(ctx, revision, &commit, treeDir, &entries)
	if apiErr != nil {
		if hubErr, ok := errors.AsType[*hub.Error](apiErr); ok && hubErr.Kind == hub.KindRevisionNotFound {
			return "", nil, apiErr
		}
		return d.snapshotFromDisk(repo, treeDir, revision, commit, allow, ignore, apiErr)
	}

	paths := make([]string, len(entries))
	for i, e := range entries {
		paths[i] = e.Path
	}
	files := filterFiles(paths, allow, ignore)
	if len(entries) > 0 && len(files) == 0 && (allow != nil || ignore != nil) {
		var parts []string
		if allow != nil {
			parts = append(parts, "allow_patterns="+pyRepr(allow))
		}
		if ignore != nil {
			parts = append(parts, "ignore_patterns="+pyRepr(ignore))
		}
		d.p.log("No files matched " + strings.Join(parts, ", ") + ".")
	}
	if !d.o.dryRun {
		if err := repo.WriteRef(revision, commit); err != nil {
			d.p.log(fmt.Sprintf("Ignored error while writing commit hash to %s: %v.", filepath.Join(repo.Dir(), "refs", revision), err))
		}
	}

	d.board.expect(len(files))
	results := make([]*dryRunInfo, len(files))
	errs := make([]error, len(files))
	work := make(chan int)
	var wg sync.WaitGroup
	for range min(d.o.maxWorkers, max(len(files), 1)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				var info *dryRunInfo
				var err error
				if d.localDir != "" {
					_, info, err = d.fileToLocalDir(ctx, commit, files[i])
				} else {
					_, info, err = d.fileToCache(ctx, repo, commit, files[i])
				}
				results[i], errs[i] = info, err
				d.board.fileFinished()
			}
		}()
	}
	for i := range files {
		if ctx.Err() != nil {
			break
		}
		work <- i
	}
	close(work)
	wg.Wait()
	if ctx.Err() != nil {
		return "", nil, ctx.Err()
	}
	for _, err := range errs {
		if err != nil {
			return "", nil, err
		}
	}
	if d.o.dryRun {
		infos := make([]dryRunInfo, len(results))
		for i, r := range results {
			infos[i] = *r
		}
		return "", infos, nil
	}
	if d.localDir != "" {
		real, err := filepath.EvalSymlinks(d.localDir)
		if err != nil {
			real = d.localDir
		}
		return real, nil, nil
	}
	return filepath.Join(repo.Dir(), "snapshots", commit), nil, nil
}

// listing finds the commit and the file list, from hf's tree cache when it
// has them, and writes the tree cache after asking the Hub.
func (d *downloader) listing(ctx context.Context, revision string, commit *string, treeDir string, entries *[]hub.Entry) error {
	if d.offline() {
		if *commit == "" {
			return &offlineError{d.hub.RevisionURL(d.repoType, d.repoID, revision)}
		}
		return &offlineError{d.hub.TreeURL(d.repoType, d.repoID, *commit)}
	}
	call := func(f func() error) error {
		err := f()
		if temporary, _ := hub.Temporary(err); err != nil && temporary {
			return d.retry(ctx, f)
		}
		return err
	}
	if *commit == "" {
		err := call(func() error {
			c, err := d.hub.RevisionCommit(ctx, d.repoType, d.repoID, revision)
			*commit = c
			return err
		})
		if err != nil {
			return err
		}
	}
	if cached, ok := readTreeCache(treeDir, *commit); ok {
		*entries = cached
		return nil
	}
	err := call(func() error {
		var err error
		*entries, err = d.hub.ListFiles(ctx, d.repoType, d.repoID, *commit)
		return err
	})
	if err != nil {
		return err
	}
	if !d.o.dryRun {
		writeTreeCache(treeDir, *commit, *entries)
	}
	return nil
}

// snapshotFromDisk is snapshot_download's answer when the Hub can't list
// the repo.
func (d *downloader) snapshotFromDisk(repo hfcache.Repo, treeDir, revision, commit string, allow, ignore []string, apiErr error) (string, []dryRunInfo, error) {
	if d.o.dryRun {
		return "", nil, &cliError{"Dry run cannot be performed as the repository cannot be accessed. Please check your internet connection or authentication token."}
	}
	if d.o.force {
		return "", nil, d.raiseHeadError(apiErr)
	}
	if commit == "" {
		commit, _, _ = repo.ReadRef(revision)
	}
	if commit != "" && d.localDir == "" {
		folder := filepath.Join(repo.Dir(), "snapshots", commit)
		if isDir(folder) {
			if err := incompleteSnapshot(treeDir, folder, d.repoID, revision, commit, allow, ignore, apiErr); err != nil {
				return "", nil, err
			}
			return folder, nil, nil
		}
	}
	if d.localDir != "" && dirHasEntries(d.localDir) {
		if commit != "" {
			if err := incompleteSnapshot(treeDir, d.localDir, d.repoID, revision, commit, allow, ignore, apiErr); err != nil {
				return "", nil, err
			}
		}
		d.p.log(fmt.Sprintf("Returning existing local_dir `%s` as remote repo cannot be accessed in `snapshot_download` (%s).", d.localDir, cliMessage(apiErr)))
		real, err := filepath.EvalSymlinks(d.localDir)
		if err != nil {
			real = d.localDir
		}
		return real, nil, nil
	}
	if _, ok := errors.AsType[*hub.Error](apiErr); ok {
		return "", nil, apiErr
	}
	return "", nil, &localEntryNotFound{cause: apiErr}
}

// incompleteSnapshot is hf's _raise_if_incomplete_snapshot: with the tree
// listing cached, every wanted file must be in base.
func incompleteSnapshot(treeDir, base, repoID, revision, commit string, allow, ignore []string, apiErr error) error {
	entries, ok := readTreeCache(treeDir, commit)
	if !ok {
		return nil
	}
	paths := make([]string, len(entries))
	for i, e := range entries {
		paths[i] = e.Path
	}
	var missing []string
	for _, p := range filterFiles(paths, allow, ignore) {
		if _, err := os.Stat(filepath.Join(base, filepath.FromSlash(p))); err != nil {
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sample := strings.Join(missing[:min(3, len(missing))], ", ")
	if len(missing) > 3 {
		sample += fmt.Sprintf(", ... (%d more)", len(missing)-3)
	}
	return &cliError{fmt.Sprintf("Local entry not found. The cached snapshot for '%s' (revision '%s', commit %s) is incomplete: %d file(s) are missing (%s). The Hub could not be reached (%s: %s). Re-run the download with network access to complete the snapshot.\nIncomplete snapshot available at: %s",
		repoID, revision, commit, len(missing), sample, pyClassName(apiErr), cliMessage(apiErr), base)}
}

// pyClassName is the hf exception class an error stands for, as hf names it
// in messages.
func pyClassName(err error) string {
	if _, ok := errors.AsType[*offlineError](err); ok {
		return "OfflineModeIsEnabled"
	}
	if hubErr, ok := errors.AsType[*hub.Error](err); ok {
		switch hubErr.Kind {
		case hub.KindRepoNotFound:
			return "RepositoryNotFoundError"
		case hub.KindGatedRepo:
			return "GatedRepoError"
		}
		return "HfHubHTTPError"
	}
	return "ConnectError"
}

func fileSize(path string) (int64, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	return info.Size(), true
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func dirHasEntries(path string) bool {
	entries, err := os.ReadDir(path)
	return err == nil && len(entries) > 0
}

func fileSHA256(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// copyInto copies src over dst through a temp file, so a reader never sees
// half a file.
func copyInto(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o777); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".justdownload-*.tmp")
	if err != nil {
		return err
	}
	_, err = io.Copy(tmp, in)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = hfcache.Commit(tmp.Name(), dst)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// pyRepr renders a list of strings as Python's repr does.
func pyRepr(xs []string) string {
	parts := make([]string, len(xs))
	for i, x := range xs {
		quote := "'"
		if strings.Contains(x, "'") && !strings.Contains(x, `"`) {
			quote = `"`
		}
		s := strings.ReplaceAll(x, `\`, `\\`)
		if quote == "'" {
			s = strings.ReplaceAll(s, "'", `\'`)
		}
		parts[i] = quote + s + quote
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func sortedDryRun(infos []dryRunInfo) []dryRunInfo {
	out := append([]dryRunInfo(nil), infos...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].filename < out[j].filename })
	return out
}
