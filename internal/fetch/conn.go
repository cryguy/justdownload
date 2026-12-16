package fetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	retryBase = time.Second
	retryMax  = 30 * time.Second
	bufSize   = 64 << 10
)

var (
	errIdle         = errors.New("no byte arrived within the idle limit")
	errRangeIgnored = errors.New("the server ignores Range")
)

// StatusError is an HTTP answer that ends a file's download.
type StatusError struct {
	Code   int
	Status string // as http.Response.Status gives it, such as "403 Forbidden"
}

func (e *StatusError) Error() string { return "server answered " + e.Status }

func statusError(resp *http.Response) *StatusError {
	return &StatusError{Code: resp.StatusCode, Status: resp.Status}
}

// retry is a failure that a connection waits out and then tries again.
type retry struct {
	err   error
	after time.Duration // the server's Retry-After
}

func (r *retry) Error() string { return r.err.Error() }
func (r *retry) Unwrap() error { return r.err }

// refusal is the server refusing link generation gen.
type refusal struct {
	gen int
	err *StatusError
}

func (r *refusal) Error() string { return r.err.Error() }

// conn is one connection's own state, kept across its segments.
type conn struct {
	wait   time.Duration // the next backoff
	proven int           // the last link generation it reported a byte through
	buf    []byte
}

// nextWait returns how long to wait before the next attempt, and doubles the
// backoff: never shorter than the server's Retry-After, which is capped at
// limit.
func (c *conn) nextWait(after, limit time.Duration) time.Duration {
	d := max(c.wait, min(after, limit))
	c.wait = min(c.wait*2, retryMax)
	return d
}

// worker runs one connection: it fetches segments until none is left to
// take or steal.
func (d *download) worker(ctx context.Context) error {
	c := &conn{wait: retryBase, proven: -1, buf: make([]byte, bufSize)}
	for {
		d.mu.Lock()
		seg := d.plan.next()
		d.mu.Unlock()
		if seg == nil {
			return nil
		}
		err := d.fill(ctx, c, seg)
		d.mu.Lock()
		d.plan.drop(seg)
		d.mu.Unlock()
		if err != nil {
			return err
		}
	}
}

// fill fetches the segment until it is done. It retries on its own and
// returns only the errors that end the file.
func (d *download) fill(ctx context.Context, c *conn, seg *segment) error {
	for {
		if d.size < 0 {
			if err := d.restartUnknown(seg); err != nil {
				return err
			}
		}
		d.mu.Lock()
		pos, end := seg.pos, seg.end
		d.mu.Unlock()
		if end >= 0 && pos >= end {
			return nil
		}
		got, err := d.attempt(ctx, c, seg, pos, end)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var ref *refusal
		if errors.As(err, &ref) {
			if err := d.links.refused(ctx, ref.gen, ref.err); err != nil {
				return err
			}
			continue
		}
		var r *retry
		if !errors.As(err, &r) {
			return err
		}
		if got > 0 {
			c.wait = retryBase
			continue
		}
		if err := d.backoff(ctx, c, r); err != nil {
			return err
		}
	}
}

// restartUnknown sends a file of unknown size back to byte 0: without a
// size, a ranged answer cannot be checked.
func (d *download) restartUnknown(seg *segment) error {
	d.mu.Lock()
	pos := seg.pos
	d.mu.Unlock()
	if pos == 0 {
		return nil
	}
	if err := d.file.Truncate(0); err != nil {
		return fmt.Errorf("fetch: truncate partial file: %w", err)
	}
	d.mu.Lock()
	seg.pos, seg.claimed, d.doneBytes = 0, 0, 0
	d.mu.Unlock()
	d.progress.changed()
	return nil
}

func (d *download) backoff(ctx context.Context, c *conn, r *retry) error {
	d.setRetrying(r.err, 1)
	defer d.setRetrying(nil, -1)
	t := d.o.Clock.NewTimer(c.nextWait(r.after, d.o.StallLimit))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C():
		return nil
	}
}

// attempt sends one request for bytes [pos, end) of the segment, or for the
// whole file when its size is unknown, and writes what arrives. It returns
// the bytes written, and nil once the segment is done. A request that gets no
// byte for the idle limit is cancelled.
func (d *download) attempt(ctx context.Context, c *conn, seg *segment, pos, end int64) (int64, error) {
	link, gen := d.links.current()
	rctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := d.o.Clock.NewTimer(d.o.IdleLimit)
	stop := make(chan struct{})
	var watcher sync.WaitGroup
	watcher.Go(func() {
		select {
		case <-idle.C():
			cancel(errIdle)
		case <-stop:
		}
	})
	defer func() {
		close(stop)
		idle.Stop()
		watcher.Wait()
	}()

	// The URL stays out of the message: a CDN link is a credential.
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, link.URL, nil)
	if err != nil {
		return 0, errors.New("fetch: the link is not a usable URL")
	}
	req.Header = link.Header.Clone()
	if req.Header == nil {
		req.Header = http.Header{}
	}
	if end >= 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(pos, 10)+"-"+strconv.FormatInt(end-1, 10))
	}
	resp, err := d.o.Client.Do(req)
	if err != nil {
		return 0, transient(rctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	skip, err := d.accept(resp, pos, gen)
	if err != nil {
		return 0, err
	}
	d.addActive(1)
	defer d.addActive(-1)
	return d.stream(rctx, c, seg, resp.Body, skip, gen, idle)
}

// transient turns a request or read error into a retry. The *url.Error
// wrapper goes: its message carries the URL, and a CDN link is a credential.
func transient(rctx context.Context, err error) error {
	if errors.Is(context.Cause(rctx), errIdle) {
		return &retry{err: errIdle}
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return &retry{err: err}
}

// accept checks a response before its body is read, and returns how many
// leading body bytes to skip: a server that ignores Range sends the file
// from byte 0.
func (d *download) accept(resp *http.Response, pos int64, gen int) (int64, error) {
	switch code := resp.StatusCode; {
	case code == http.StatusPartialContent:
		cr := resp.Header.Get("Content-Range")
		first, total, ok := parseContentRange(cr)
		switch {
		case !ok:
			return 0, reject(resp, &retry{err: fmt.Errorf("206 with unusable Content-Range %q", cr)})
		case d.size >= 0 && total >= 0 && total != d.size:
			return 0, reject(resp, fmt.Errorf("%w: the server says %d bytes, expected %d", ErrSize, total, d.size))
		case first != pos:
			return 0, reject(resp, &retry{err: fmt.Errorf("asked for bytes from %d, got them from %d", pos, first)})
		}
		return 0, nil
	case code == http.StatusOK:
		if d.size >= 0 && resp.ContentLength >= 0 && resp.ContentLength != d.size {
			return 0, reject(resp, fmt.Errorf("%w: the server says %d bytes, expected %d", ErrSize, resp.ContentLength, d.size))
		}
		if d.size < 0 && resp.ContentLength >= 0 {
			d.mu.Lock()
			d.total = resp.ContentLength
			d.mu.Unlock()
		}
		if pos == 0 {
			return 0, nil
		}
		if !d.single {
			return 0, reject(resp, errRangeIgnored)
		}
		return pos, nil
	case code == http.StatusUnauthorized || code == http.StatusForbidden ||
		code == http.StatusNotFound || code == http.StatusGone:
		return 0, reject(resp, &refusal{gen: gen, err: statusError(resp)})
	case code == http.StatusRequestedRangeNotSatisfiable:
		return 0, reject(resp, fmt.Errorf("%w: the server refused bytes from %d of %d (%s)", ErrSize, pos, d.size, resp.Header.Get("Content-Range")))
	case code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500:
		after := retryAfter(resp.Header.Get("Retry-After"), d.o.Clock.Now())
		return 0, reject(resp, &retry{err: statusError(resp), after: after})
	}
	return 0, reject(resp, statusError(resp))
}

// reject reads a little of an unwanted body, so the connection can serve
// the next request, and returns err.
func reject(resp *http.Response, err error) error {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return err
}

// stream writes the body at the segment's position until the segment ends,
// which another connection may move closer meanwhile.
func (d *download) stream(rctx context.Context, c *conn, seg *segment, body io.Reader, skip int64, gen int, idle Timer) (int64, error) {
	var got int64
	for {
		n, rerr := body.Read(c.buf)
		if n > 0 {
			idle.Reset(d.o.IdleLimit)
			data := c.buf[:n]
			if skip > 0 {
				k := min(skip, int64(len(data)))
				data, skip = data[k:], skip-k
				d.touch()
			}
			if len(data) > 0 {
				m, finished, err := d.write(c, seg, data, gen)
				got += m
				if err != nil || finished {
					return got, err
				}
			}
		}
		switch {
		case rerr == nil:
			continue
		case errors.Is(rerr, io.EOF) && d.size < 0:
			return got, nil
		case errors.Is(rerr, io.EOF):
			return got, &retry{err: io.ErrUnexpectedEOF}
		}
		return got, transient(rctx, rerr)
	}
}

// write puts data at the segment's position, as much of it as fits before
// the segment's end. Only written bytes join the finished ranges.
func (d *download) write(c *conn, seg *segment, data []byte, gen int) (int64, bool, error) {
	d.mu.Lock()
	off, m := d.plan.claim(seg, int64(len(data)))
	d.mu.Unlock()
	if m > 0 {
		if _, err := d.file.WriteAt(data[:m], off); err != nil {
			return 0, false, fmt.Errorf("fetch: write partial file: %w", err)
		}
	}
	now := d.o.Clock.Now()
	d.mu.Lock()
	d.plan.commit(seg)
	if d.size >= 0 {
		d.done = d.done.add(span{off, off + m})
	}
	d.doneBytes += m
	d.lastByte = now
	finished := seg.end >= 0 && seg.pos >= seg.end
	d.mu.Unlock()
	if m > 0 && c.proven != gen {
		d.links.markProven(gen)
		c.proven = gen
	}
	if m > 0 && d.o.afterWrite != nil {
		d.o.afterWrite(off, int(m))
	}
	d.progress.changed()
	return m, finished, nil
}

// touch records that a byte arrived that is not written: one skipped
// because the server ignores Range.
func (d *download) touch() {
	now := d.o.Clock.Now()
	d.mu.Lock()
	d.lastByte = now
	d.mu.Unlock()
}

func (d *download) addActive(n int) {
	d.mu.Lock()
	d.active += n
	d.mu.Unlock()
	d.progress.changed()
}

func (d *download) setRetrying(err error, n int) {
	d.mu.Lock()
	d.waiting += n
	if err != nil {
		d.lastErr = err
	}
	d.mu.Unlock()
	d.progress.changed()
}

// parseContentRange reads "bytes <first>-<last>/<total>"; total is -1 for
// "*".
func parseContentRange(v string) (first, total int64, ok bool) {
	rest, found := strings.CutPrefix(v, "bytes ")
	if !found {
		return 0, 0, false
	}
	span, size, found := strings.Cut(rest, "/")
	if !found {
		return 0, 0, false
	}
	a, b, found := strings.Cut(span, "-")
	if !found {
		return 0, 0, false
	}
	first, err := strconv.ParseInt(a, 10, 64)
	if err != nil || first < 0 {
		return 0, 0, false
	}
	last, err := strconv.ParseInt(b, 10, 64)
	if err != nil || last < first {
		return 0, 0, false
	}
	if size == "*" {
		return first, -1, true
	}
	total, err = strconv.ParseInt(size, 10, 64)
	if err != nil || total <= last {
		return 0, 0, false
	}
	return first, total, true
}

// retryAfter reads a Retry-After value, delay seconds or an HTTP date; 0
// when there is none.
func retryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		// Capped before the multiplication can overflow; the caller caps
		// it far lower.
		return time.Duration(min(max(secs, 0), 1<<20)) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(t.Sub(now), 0)
	}
	return 0
}
