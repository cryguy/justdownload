package fetch

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testNet is how long a test waits for something that should happen at once. It
// only turns a hang into a named failure; no test passes because of it.
const testNet = 10 * time.Second

// fakeClock moves only when a test calls Advance.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers map[*fakeTimer]struct{} // armed
	armed  chan struct{}           // closed and replaced whenever a timer is armed
}

func newFakeClock() *fakeClock {
	return &fakeClock{
		now:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		timers: map[*fakeTimer]struct{}{},
		armed:  make(chan struct{}),
	}
}

type fakeTimer struct {
	c  *fakeClock
	ch chan time.Time
	at time.Time
	d  time.Duration
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTimer(d time.Duration) Timer {
	t := &fakeTimer{c: c, ch: make(chan time.Time, 1)}
	c.mu.Lock()
	c.armLocked(t, d)
	c.mu.Unlock()
	return t
}

func (c *fakeClock) armLocked(t *fakeTimer, d time.Duration) {
	t.at, t.d = c.now.Add(d), d
	if d <= 0 {
		t.ch <- c.now
		return
	}
	c.timers[t] = struct{}{}
	close(c.armed)
	c.armed = make(chan struct{})
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	_, armed := t.c.timers[t]
	delete(t.c.timers, t)
	t.drain()
	return armed
}

func (t *fakeTimer) Reset(d time.Duration) bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	_, armed := t.c.timers[t]
	delete(t.c.timers, t)
	t.drain()
	t.c.armLocked(t, d)
	return armed
}

func (t *fakeTimer) drain() {
	select {
	case <-t.ch:
	default:
	}
}

// Advance moves the clock and fires, in order, every timer due by then.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	var due []*fakeTimer
	for t := range c.timers {
		if !t.at.After(c.now) {
			due = append(due, t)
		}
	}
	slices.SortFunc(due, func(a, b *fakeTimer) int { return a.at.Compare(b.at) })
	for _, t := range due {
		delete(c.timers, t)
		select {
		case t.ch <- t.at:
		default:
		}
	}
}

// waitTimer returns once a timer armed for exactly d is pending.
func (c *fakeClock) waitTimer(t *testing.T, d time.Duration) {
	t.Helper()
	deadline := time.NewTimer(testNet)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		found := false
		for tm := range c.timers {
			found = found || tm.d == d
		}
		armed := c.armed
		c.mu.Unlock()
		if found {
			return
		}
		select {
		case <-armed:
		case <-deadline.C:
			t.Fatalf("no %s timer was armed", d)
		}
	}
}

// request is one request as the test CDN saw it.
type request struct {
	id         int
	v          string // the link version in the URL
	rng        string // the Range header as sent
	start, end int64  // the Range asked for, end inclusive; -1 when none or open
	auth       string
}

// fault is what the test CDN does with one request. Offsets are absolute
// byte offsets into the file; 0 means never.
type fault struct {
	status      int // answer with this and no body
	retryAfter  string
	ignoreRange bool // answer 200 with the whole file
	noLength    bool // stream with no Content-Length
	corrupt     bool // flip every byte sent
	blockAt     int64
	release     <-chan struct{} // ends the block; nil blocks until the test ends
	cutAt       int64           // drop the connection before this byte
}

// cdn serves one file with Range support, logs every request, and lets
// each test decide each request's fault.
type cdn struct {
	data    []byte
	srv     *httptest.Server
	stop    chan struct{}
	blocked chan request
	arrived chan request

	mu    sync.Mutex
	reqs  []request
	fault func(r request) fault
}

func newCDN(t *testing.T, size int) *cdn {
	rng := rand.New(rand.NewPCG(uint64(size), 7))
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	c := &cdn{
		data:    data,
		stop:    make(chan struct{}),
		blocked: make(chan request, 256),
		arrived: make(chan request, 1024),
	}
	c.srv = httptest.NewServer(c)
	t.Cleanup(c.srv.Close)
	t.Cleanup(func() { close(c.stop) })
	return c
}

func (c *cdn) setFault(f func(r request) fault) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fault = f
}

func (c *cdn) requests() []request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.reqs)
}

func (c *cdn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	req := request{v: r.URL.Query().Get("v"), rng: r.Header.Get("Range"), start: -1, end: -1, auth: r.Header.Get("Authorization")}
	if spec, ok := strings.CutPrefix(req.rng, "bytes="); ok {
		a, b, _ := strings.Cut(spec, "-")
		req.start, _ = strconv.ParseInt(a, 10, 64)
		if b != "" {
			req.end, _ = strconv.ParseInt(b, 10, 64)
		}
	}
	c.mu.Lock()
	req.id = len(c.reqs)
	c.reqs = append(c.reqs, req)
	decide := c.fault
	c.mu.Unlock()
	c.arrived <- req

	var f fault
	if decide != nil {
		f = decide(req)
	}
	if f.status != 0 {
		if f.retryAfter != "" {
			w.Header().Set("Retry-After", f.retryAfter)
		}
		w.WriteHeader(f.status)
		return
	}
	size := int64(len(c.data))
	start, end, status := int64(0), size-1, http.StatusOK
	if req.start >= 0 && !f.ignoreRange {
		start, status = req.start, http.StatusPartialContent
		if req.end >= 0 {
			end = min(req.end, size-1)
		}
		if start >= size {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	}
	body := c.data[start : end+1]
	if f.corrupt {
		body = slices.Clone(body)
		for i := range body {
			body[i] ^= 0xff
		}
	}
	if !f.noLength {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	w.WriteHeader(status)
	if f.noLength {
		w.(http.Flusher).Flush()
	}
	c.send(w, r, req, f, body, start)
}

func (c *cdn) send(w http.ResponseWriter, r *http.Request, req request, f fault, body []byte, off int64) {
	inside := func(at int64) bool { return at > off && at < off+int64(len(body)) }
	if f.blockAt > 0 && inside(f.blockAt) {
		n := f.blockAt - off
		_, _ = w.Write(body[:n])
		w.(http.Flusher).Flush()
		body, off = body[n:], f.blockAt
		c.blocked <- req
		select {
		case <-f.release:
		case <-r.Context().Done():
			return
		case <-c.stop:
			return
		}
	}
	if f.cutAt > 0 && inside(f.cutAt) {
		_, _ = w.Write(body[:f.cutAt-off])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	_, _ = w.Write(body)
}

// waitRequest returns the first request, old or new, that match accepts.
func (c *cdn) waitRequest(t *testing.T, match func(request) bool) request {
	t.Helper()
	deadline := time.NewTimer(testNet)
	defer deadline.Stop()
	for _, r := range c.requests() {
		if match(r) {
			return r
		}
	}
	for {
		select {
		case r := <-c.arrived:
			if match(r) {
				return r
			}
		case <-deadline.C:
			t.Fatal("the request waited for never came")
		}
	}
}

func (c *cdn) waitBlocked(t *testing.T, n int) {
	t.Helper()
	deadline := time.NewTimer(testNet)
	defer deadline.Stop()
	for range n {
		select {
		case <-c.blocked:
		case <-deadline.C:
			t.Fatalf("fewer than %d requests reached their block", n)
		}
	}
}

// testLinker hands out links to the test CDN; Refresh bumps the version.
type testLinker struct {
	base        string
	refreshes   atomic.Int32
	onRefresh   func()
	linkErr     error
	refreshErr  error
	mu          sync.Mutex
	v           int
	refusedSeen []string
}

func newLinker(c *cdn) *testLinker { return &testLinker{base: c.srv.URL, v: 1} }

func (l *testLinker) current() Link {
	return Link{
		URL:    fmt.Sprintf("%s/blob?v=%d", l.base, l.v),
		Header: http.Header{"Authorization": {"Bearer test"}},
	}
}

func (l *testLinker) Link(context.Context) (Link, error) {
	if l.linkErr != nil {
		return Link{}, l.linkErr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.current(), nil
}

func (l *testLinker) Refresh(_ context.Context, refused Link) (Link, error) {
	l.refreshes.Add(1)
	if l.onRefresh != nil {
		l.onRefresh()
	}
	if l.refreshErr != nil {
		return Link{}, l.refreshErr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refusedSeen = append(l.refusedSeen, refused.URL)
	l.v++
	return l.current(), nil
}

// writes logs every write a download makes.
type writes struct {
	mu   sync.Mutex
	list []span
	wake chan struct{}
}

func newWrites() *writes { return &writes{wake: make(chan struct{})} }

func (w *writes) hook(off int64, n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.list = append(w.list, span{off, off + int64(n)})
	close(w.wake)
	w.wake = make(chan struct{})
}

// in returns how many bytes were written inside [a, b), counting rewrites.
func (w *writes) in(a, b int64) int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	var n int64
	for _, s := range w.list {
		n += max(0, min(s.end, b)-max(s.start, a))
	}
	return n
}

func (w *writes) waitIn(t *testing.T, a, b, want int64) {
	t.Helper()
	deadline := time.NewTimer(testNet)
	defer deadline.Stop()
	for {
		w.mu.Lock()
		wake := w.wake
		w.mu.Unlock()
		if w.in(a, b) >= want {
			return
		}
		select {
		case <-wake:
		case <-deadline.C:
			t.Fatalf("got %d bytes written in [%d, %d), want %d", w.in(a, b), a, b, want)
		}
	}
}

// eachOnce fails unless every byte of [0, size) was written exactly once.
func (w *writes) eachOnce(t *testing.T, size int64) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	count := make([]uint8, size)
	for _, s := range w.list {
		for i := s.start; i < s.end; i++ {
			count[i]++
		}
	}
	for i, n := range count {
		if n != 1 {
			t.Fatalf("byte %d was written %d times", i, n)
		}
	}
}

func sha256Of(b []byte) Digest {
	sum := sha256.Sum256(b)
	return Digest{Algo: SHA256, Hex: hex.EncodeToString(sum[:])}
}

func gitSHA1Of(b []byte) Digest {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	return Digest{Algo: GitSHA1, Hex: hex.EncodeToString(h.Sum(nil))}
}

func testFile(t *testing.T, c *cdn) File {
	return File{Path: filepath.Join(t.TempDir(), "blob.partial"), Size: int64(len(c.data)), Digest: sha256Of(c.data)}
}

func testOptions(c *cdn, clk *fakeClock) Options {
	return Options{
		Client:      c.srv.Client(),
		Connections: 16,
		MinSplit:    4096,
		StallLimit:  10 * time.Minute,
		IdleLimit:   time.Minute,
		SaveEvery:   5 * time.Second,
		Clock:       clk,
	}
}

func start(ctx context.Context, f File, l Linker, o Options) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- Download(ctx, f, l, o) }()
	return ch
}

func result(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(testNet):
		t.Fatal("Download did not return")
		return nil
	}
}

func checkBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("file holds %d bytes, want %d", len(got), len(want))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("byte %d is %#x, want %#x", i, got[i], want[i])
		}
	}
}

func checkGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%s still exists (%v)", filepath.Base(path), err)
	}
}

func readState(t *testing.T, path string) stateFile {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var st stateFile
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// checkClaims fails unless every byte the state at f.Path+".state" marks
// finished holds the source byte on disk, and returns how many it marks.
func checkClaims(t *testing.T, f File, data []byte) int64 {
	t.Helper()
	st := readState(t, f.Path+".state")
	disk, err := os.ReadFile(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, r := range st.Done {
		if r[1] > int64(len(disk)) {
			t.Fatalf("state claims [%d, %d) but the partial holds %d bytes", r[0], r[1], len(disk))
		}
		for i := r[0]; i < r[1]; i++ {
			if disk[i] != data[i] {
				t.Fatalf("state claims byte %d, which is %#x on disk, want %#x", i, disk[i], data[i])
			}
		}
		n += r[1] - r[0]
	}
	return n
}
