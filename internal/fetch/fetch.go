// Package fetch downloads one file over many HTTP connections into a partial
// file, and never loses a byte it wrote: a state file next to the partial
// lists the finished byte ranges, and the next run fetches only the rest.
package fetch

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	defaultConnections = 16
	defaultMinSplit    = 10 << 20
	defaultStallLimit  = 10 * time.Minute
	defaultIdleLimit   = 60 * time.Second
	defaultSaveEvery   = 5 * time.Second
)

var (
	// ErrStalled means no connection received a byte for Options.StallLimit.
	// The partial file and its state stay for the next run.
	ErrStalled = errors.New("fetch: stalled")
	// ErrDigest means the downloaded bytes missed the file's digest twice in
	// a row.
	ErrDigest = errors.New("fetch: digest mismatch")
	// ErrSize means the server's size for the file is not File.Size.
	ErrSize = errors.New("fetch: size mismatch")
)

// Link is where the file's bytes are right now.
type Link struct {
	URL    string
	Header http.Header // sent on every request
}

// Linker hands out the file's link and replaces it when it stops working.
type Linker interface {
	Link(ctx context.Context) (Link, error)
	// Refresh is called with the link that was refused (401, 403, 404 or 410).
	// It returns a fresh link, or an error that ends this file's download.
	// Calls never overlap within one download.
	Refresh(ctx context.Context, refused Link) (Link, error)
}

// Algo is a digest algorithm.
type Algo int

const (
	None    Algo = iota // no check
	SHA256              // sha256 of the content
	GitSHA1             // git's blob id: sha1("blob <size>\x00" + content)
)

// Digest is what the file's bytes must hash to.
type Digest struct {
	Algo Algo
	Hex  string
}

// File is one file to download.
type File struct {
	Path   string // the partial file; its state file is Path + ".state"
	Size   int64  // -1 when unknown
	Digest Digest
}

// Options tunes a download. Zero values take the defaults.
type Options struct {
	// Client sends every request. It should speak HTTP/1.1 only: over HTTP/2
	// all connections to a host share one TCP connection, which is no faster
	// and stalls together. Nil means such a client.
	Client      *http.Client
	Connections int           // default 16
	MinSplit    int64         // default 10 MiB
	StallLimit  time.Duration // default 10m
	IdleLimit   time.Duration // default 60s
	SaveEvery   time.Duration // default 5s
	Clock       Clock         // default: the real clock
	// OnProgress is called from a goroutine of its own, one call at a time,
	// and never after Download returns.
	OnProgress func(Progress)

	afterWrite func(off int64, n int) // tests: after each write has joined the finished ranges
}

func (o Options) withDefaults() Options {
	if o.Client == nil {
		o.Client = defaultClient()
	}
	if o.Connections <= 0 {
		o.Connections = defaultConnections
	}
	if o.MinSplit <= 0 {
		o.MinSplit = defaultMinSplit
	}
	if o.StallLimit <= 0 {
		o.StallLimit = defaultStallLimit
	}
	if o.IdleLimit <= 0 {
		o.IdleLimit = defaultIdleLimit
	}
	if o.SaveEvery <= 0 {
		o.SaveEvery = defaultSaveEvery
	}
	if o.Clock == nil {
		o.Clock = realClock{}
	}
	return o
}

var defaultClient = sync.OnceValue(newDefaultClient)

func newDefaultClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	var p http.Protocols
	p.SetHTTP1(true)
	t.Protocols = &p
	// Once DefaultTransport has sent a request, its TLS config offers "h2"
	// and a clone copies that: the CDN then picks HTTP/2 and closes the
	// connection on our HTTP/1.1 request. A nil config offers only what
	// Protocols allows.
	t.TLSClientConfig = nil
	t.MaxIdleConnsPerHost = 2 * defaultConnections
	return &http.Client{Transport: t}
}

// Download returns nil when File.Path holds the whole file, its digest
// checked, and the state file is gone. Every handle on File.Path is closed
// by then, so the caller can rename it (Windows refuses to rename open files).
//
// It retries for as long as any connection receives bytes. On ctx's end it
// saves the state and returns ctx.Err(); on ErrStalled, ErrSize, a refused
// link or a Linker error (returned unchanged) the partial and its state stay
// for the next run.
func Download(ctx context.Context, f File, l Linker, o Options) error {
	if err := checkFile(f); err != nil {
		return err
	}
	d := &download{
		f:         f,
		linker:    l,
		o:         o.withDefaults(),
		statePath: f.Path + ".state",
		size:      f.Size,
		total:     f.Size,
	}
	if d.o.OnProgress != nil {
		d.progress = newReporter(d.o.Clock, d.o.OnProgress, d.snapshot)
		defer d.progress.stop()
	}
	return d.run(ctx)
}

func checkFile(f File) error {
	if f.Path == "" {
		return errors.New("fetch: no path for the partial file")
	}
	if f.Size < -1 {
		return fmt.Errorf("fetch: size %d", f.Size)
	}
	want := 0
	switch f.Digest.Algo {
	case None:
		return nil
	case SHA256:
		want = sha256.Size * 2
	case GitSHA1:
		want = sha1.Size * 2
	default:
		return fmt.Errorf("fetch: unknown digest algorithm %d", f.Digest.Algo)
	}
	if _, err := hex.DecodeString(f.Digest.Hex); err != nil || len(f.Digest.Hex) != want {
		return fmt.Errorf("fetch: digest %q is not %d hex digits", f.Digest.Hex, want)
	}
	return nil
}

type download struct {
	f         File
	linker    Linker
	o         Options
	statePath string
	size      int64 // File.Size
	file      *os.File
	links     *links
	progress  *reporter
	single    bool // the server ignores Range: one connection, from byte 0; set between phases only

	mu        sync.Mutex
	total     int64  // the size as known now; learnt from Content-Length when File.Size is -1
	done      ranges // written, not necessarily synced; unused when the size is unknown
	doneBytes int64
	resumed   int64
	plan      *plan
	lastByte  time.Time
	active    int
	waiting   int
	lastErr   error
	verifying bool
}

func (d *download) snapshot() Progress {
	d.mu.Lock()
	defer d.mu.Unlock()
	p := Progress{Size: d.total, Done: d.doneBytes, Resumed: d.resumed, Active: d.active, Verifying: d.verifying}
	if d.waiting > 0 {
		p.Retrying = d.lastErr
	}
	return p
}

func (d *download) run(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	file, err := openPartial(d.f.Path)
	if err != nil {
		return fmt.Errorf("fetch: open partial file: %w", err)
	}
	d.file = file
	err = d.download(ctx)
	if cerr := file.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("fetch: close partial file: %w", cerr)
	}
	if err != nil {
		return err
	}
	if err := removeState(d.statePath); err != nil {
		return fmt.Errorf("fetch: remove state: %w", err)
	}
	return nil
}

// openPartial opens the partial file, creating it if needed, and marks it
// sparse. A file system without sparse files (FAT32, exFAT) still works; it
// only zero-fills.
func openPartial(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	_ = setSparse(f)
	return f, nil
}

func (d *download) download(ctx context.Context) error {
	if err := d.resume(); err != nil {
		return err
	}
	d.progress.phase()
	for pass := 1; ; pass++ {
		if err := d.fetch(ctx); err != nil {
			return err
		}
		ok, err := d.verify(ctx)
		if err != nil {
			return err
		}
		if ok {
			d.progress.phase()
			return nil
		}
		// With pieces from many connections there is no telling which
		// one was bad, so the whole file goes.
		if err := d.restart(); err != nil {
			return err
		}
		if pass == 2 {
			return fmt.Errorf("%w: the bytes did not hash to %s twice in a row", ErrDigest, digestName(d.f.Digest))
		}
		d.progress.phase()
	}
}

// resume takes the finished ranges from the state file, or starts the
// partial over when no state matches it.
func (d *download) resume() error {
	if d.size > 0 {
		info, err := d.file.Stat()
		if err != nil {
			return fmt.Errorf("fetch: partial file: %w", err)
		}
		if done, ok := loadState(d.statePath, d.size, d.f.Digest, info.Size()); ok {
			d.mu.Lock()
			d.done, d.doneBytes, d.resumed = done, done.total(), done.total()
			d.mu.Unlock()
			return nil
		}
	}
	return d.restart()
}

// restart empties the partial file. The state goes first, so no state ever
// names bytes the file no longer has.
func (d *download) restart() error {
	if err := removeState(d.statePath); err != nil {
		return fmt.Errorf("fetch: remove state: %w", err)
	}
	if err := d.file.Truncate(0); err != nil {
		return fmt.Errorf("fetch: truncate partial file: %w", err)
	}
	d.mu.Lock()
	d.done, d.doneBytes = nil, 0
	d.mu.Unlock()
	d.progress.changed()
	return nil
}

// save records the finished ranges. They are read before the data file is
// synced, so the state names only bytes that reached the disk before it.
func (d *download) save() error {
	d.mu.Lock()
	done := slices.Clone(d.done)
	d.mu.Unlock()
	if err := d.file.Sync(); err != nil {
		return err
	}
	return writeState(d.statePath, d.size, d.f.Digest, done)
}

func (d *download) ensureLink(ctx context.Context) error {
	if d.links != nil {
		return nil
	}
	first, err := d.linker.Link(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	d.links = newLinks(d.linker, first)
	return nil
}

// fetch fills every missing byte.
func (d *download) fetch(ctx context.Context) error {
	if d.size < 0 {
		return d.fetchUnknown(ctx)
	}
	for {
		workers := d.schedule()
		if workers == 0 {
			return nil
		}
		if err := d.ensureLink(ctx); err != nil {
			return err
		}
		err := d.phase(ctx, workers, true)
		if errors.Is(err, errRangeIgnored) && !d.single {
			d.single = true
			if err := d.restart(); err != nil {
				return err
			}
			d.progress.phase()
			continue
		}
		if serr := d.save(); err == nil && serr != nil {
			return fmt.Errorf("fetch: save state: %w", serr)
		}
		return err
	}
}

// schedule plans the missing bytes and returns how many connections fetch
// them.
func (d *download) schedule() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	missing := d.done.missing(d.size)
	var left int64
	for _, s := range missing {
		left += s.len()
	}
	if left == 0 {
		return 0
	}
	n := 1
	if !d.single {
		n = int(max(1, min(int64(d.o.Connections), left/d.o.MinSplit)))
	}
	d.plan = newPlan(missing, n, d.o.MinSplit)
	return min(n, len(d.plan.queue))
}

// fetchUnknown fetches a file of unknown size over one connection, from byte
// 0 on every attempt, with no state file.
func (d *download) fetchUnknown(ctx context.Context) error {
	if err := d.ensureLink(ctx); err != nil {
		return err
	}
	d.mu.Lock()
	d.plan = &plan{queue: []span{{start: 0, end: -1}}}
	d.mu.Unlock()
	return d.phase(ctx, 1, false)
}

// phase runs the workers until the plan is done or the first error that
// ends the file, which phase returns; ctx's end returns ctx.Err().
func (d *download) phase(ctx context.Context, workers int, save bool) error {
	pctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var (
		once    sync.Once
		failure error
	)
	fail := func(err error) {
		once.Do(func() {
			failure = err
			cancel(err)
		})
	}
	d.mu.Lock()
	d.lastByte = d.o.Clock.Now()
	d.mu.Unlock()
	d.links.newPhase()

	stop := make(chan struct{})
	var aux, wg sync.WaitGroup
	aux.Go(func() { d.watchStall(pctx, stop, fail) })
	if save {
		aux.Go(func() { d.saveEvery(pctx, stop) })
	}
	for range workers {
		wg.Go(func() {
			if err := d.worker(pctx); err != nil {
				fail(err)
			}
		})
	}
	wg.Wait()
	close(stop)
	aux.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	return failure
}

// watchStall fails the phase once no connection has received a byte for the
// stall limit.
func (d *download) watchStall(ctx context.Context, stop <-chan struct{}, fail func(error)) {
	t := d.o.Clock.NewTimer(d.o.StallLimit)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-t.C():
		}
		d.mu.Lock()
		quiet := d.o.Clock.Now().Sub(d.lastByte)
		d.mu.Unlock()
		if quiet >= d.o.StallLimit {
			fail(fmt.Errorf("%w: no connection received a byte for %s", ErrStalled, d.o.StallLimit))
			return
		}
		t.Reset(d.o.StallLimit - quiet)
	}
}

// saveEvery saves the state every SaveEvery. A failed save is retried at the
// next tick and at the end of the phase, whose save error counts.
func (d *download) saveEvery(ctx context.Context, stop <-chan struct{}) {
	t := d.o.Clock.NewTimer(d.o.SaveEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-t.C():
		}
		_ = d.save()
		t.Reset(d.o.SaveEvery)
	}
}

// verify hashes the partial file in one read from the start.
func (d *download) verify(ctx context.Context) (bool, error) {
	if d.f.Digest.Algo == None {
		return true, nil
	}
	d.mu.Lock()
	size := d.size
	if size < 0 {
		size = d.doneBytes
	}
	d.verifying = true
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.verifying = false
		d.mu.Unlock()
	}()
	d.progress.phase()

	h := newHash(d.f.Digest.Algo, size)
	r := io.NewSectionReader(d.file, 0, size)
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, err := r.Read(buf)
		h.Write(buf[:n])
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false, fmt.Errorf("fetch: read partial file: %w", err)
		}
	}
	return strings.EqualFold(hex.EncodeToString(h.Sum(nil)), d.f.Digest.Hex), nil
}

func newHash(a Algo, size int64) hash.Hash {
	if a == GitSHA1 {
		h := sha1.New()
		_, _ = fmt.Fprintf(h, "blob %d\x00", size)
		return h
	}
	return sha256.New()
}
