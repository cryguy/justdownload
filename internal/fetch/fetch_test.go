package fetch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func rangeHeaders(reqs []request) []string {
	var out []string
	for _, r := range reqs {
		out = append(out, r.rng)
	}
	slices.Sort(out)
	return out
}

func pieceRanges(starts, ends []int64) []string {
	var out []string
	for i := range starts {
		out = append(out, fmt.Sprintf("bytes=%d-%d", starts[i], ends[i]-1))
	}
	slices.Sort(out)
	return out
}

func TestFreshDownloadOverManyConnections(t *testing.T) {
	const piece = 6144
	c := newCDN(t, 16*piece)
	release := make(chan struct{})
	c.setFault(func(r request) fault { return fault{blockAt: r.start + 100, release: release} })
	f := testFile(t, c)

	ch := start(t.Context(), f, newLinker(c), testOptions(c, newFakeClock()))
	c.waitBlocked(t, 16)
	close(release)
	if err := result(t, ch); err != nil {
		t.Fatal(err)
	}

	checkBytes(t, f.Path, c.data)
	checkGone(t, f.Path+".state")
	var starts, ends []int64
	for i := range int64(16) {
		starts, ends = append(starts, i*piece), append(ends, (i+1)*piece)
	}
	if got, want := rangeHeaders(c.requests()), pieceRanges(starts, ends); !slices.Equal(got, want) {
		t.Fatalf("ranges asked\n got %q\nwant %q", got, want)
	}
	for _, r := range c.requests() {
		if r.auth != "Bearer test" {
			t.Fatalf("request %d went without the link's header", r.id)
		}
	}
}

func TestSmallFileUsesOneConnection(t *testing.T) {
	c := newCDN(t, 5000)
	f := testFile(t, c)
	if err := Download(t.Context(), f, newLinker(c), testOptions(c, newFakeClock())); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, f.Path, c.data)
	if got := rangeHeaders(c.requests()); !slices.Equal(got, []string{"bytes=0-4999"}) {
		t.Fatalf("ranges asked %q, want one request for the whole file", got)
	}
}

func TestResumeFetchesOnlyMissingRanges(t *testing.T) {
	const piece, kept = 6144, 1000
	c := newCDN(t, 16*piece)
	c.setFault(func(r request) fault { return fault{blockAt: r.start + kept} })
	f := testFile(t, c)
	w := newWrites()
	o := testOptions(c, newFakeClock())
	o.afterWrite = w.hook

	ctx, cancel := context.WithCancel(t.Context())
	ch := start(ctx, f, newLinker(c), o)
	w.waitIn(t, 0, int64(len(c.data)), 16*kept)
	cancel()
	if err := result(t, ch); err != context.Canceled {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if n := checkClaims(t, f, c.data); n != 16*kept {
		t.Fatalf("state claims %d bytes, want %d", n, 16*kept)
	}

	before := len(c.requests())
	c.setFault(nil)
	var mu sync.Mutex
	var seen []Progress
	o = testOptions(c, newFakeClock())
	o.OnProgress = func(p Progress) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, p)
	}
	if err := Download(t.Context(), f, newLinker(c), o); err != nil {
		t.Fatal(err)
	}

	checkBytes(t, f.Path, c.data)
	checkGone(t, f.Path+".state")
	var starts, ends []int64
	for i := range int64(16) {
		starts, ends = append(starts, i*piece+kept), append(ends, (i+1)*piece)
	}
	if got, want := rangeHeaders(c.requests()[before:]), pieceRanges(starts, ends); !slices.Equal(got, want) {
		t.Fatalf("the resume asked for\n got %q\nwant %q", got, want)
	}
	mu.Lock()
	defer mu.Unlock()
	first, last := seen[0], seen[len(seen)-1]
	if first.Resumed != 16*kept || first.Done != 16*kept || first.Size != int64(len(c.data)) {
		t.Fatalf("first progress %+v, want %d bytes resumed of %d", first, 16*kept, len(c.data))
	}
	if last.Done != int64(len(c.data)) || last.Verifying || last.Active != 0 {
		t.Fatalf("last progress %+v, want all done", last)
	}
	if !slices.ContainsFunc(seen, func(p Progress) bool { return p.Verifying }) {
		t.Fatal("no progress showed the verification")
	}
}

func TestStateNeverClaimsUnwrittenBytes(t *testing.T) {
	c := newCDN(t, 98304)
	f := testFile(t, c)
	clk := newFakeClock()
	// Every response of a run blocks after step bytes, so no run can finish
	// the file; the run is cancelled, mid-write on some connections, once
	// step bytes are in.
	for _, step := range []int64{1, 333, 777, 1500, 2048, 3001} {
		c.setFault(func(r request) fault { return fault{blockAt: r.start + step} })
		ctx, cancel := context.WithCancel(t.Context())
		var written atomic.Int64
		var ticked atomic.Bool
		o := testOptions(c, clk)
		o.Connections = 8
		o.afterWrite = func(_ int64, n int) {
			if !ticked.Swap(true) {
				clk.Advance(o.SaveEvery) // a periodic save runs among the writes
			}
			if written.Add(int64(n)) >= step {
				cancel()
			}
		}
		err := result(t, start(ctx, f, newLinker(c), o))
		cancel()
		if err != context.Canceled {
			t.Fatalf("run blocking after %d bytes: got %v, want context.Canceled", step, err)
		}
		checkClaims(t, f, c.data)
	}
	c.setFault(nil)
	if err := Download(t.Context(), f, newLinker(c), testOptions(c, clk)); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, f.Path, c.data)
}

func TestPeriodicSaveClaimsOnlyWrittenBytes(t *testing.T) {
	const piece, kept = 6144, 1500
	c := newCDN(t, 8*piece)
	release := make(chan struct{})
	c.setFault(func(r request) fault { return fault{blockAt: r.start + kept, release: release} })
	f := testFile(t, c)
	clk := newFakeClock()
	w := newWrites()
	o := testOptions(c, clk)
	o.Connections = 8
	o.afterWrite = w.hook

	ch := start(t.Context(), f, newLinker(c), o)
	w.waitIn(t, 0, int64(len(c.data)), 8*kept)
	clk.waitTimer(t, o.SaveEvery)
	clk.Advance(o.SaveEvery)
	clk.waitTimer(t, o.SaveEvery) // armed again once the save is written

	checkClaims(t, f, c.data)
	var want [][2]int64
	for i := range int64(8) {
		want = append(want, [2]int64{i * piece, i*piece + kept})
	}
	if got := readState(t, f.Path+".state").Done; !slices.Equal(got, want) {
		t.Fatalf("state claims %v, want %v", got, want)
	}
	close(release)
	if err := result(t, ch); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, f.Path, c.data)
	checkGone(t, f.Path+".state")
}

func TestWorkStealingSplitsTheSlowSegment(t *testing.T) {
	c := newCDN(t, 8192)
	first, second := make(chan struct{}), make(chan struct{})
	c.setFault(func(r request) fault {
		switch r.start {
		case 0:
			return fault{blockAt: 4000, release: first}
		case 4096:
			return fault{blockAt: 4196, release: second}
		}
		return fault{}
	})
	f := testFile(t, c)
	w := newWrites()
	o := testOptions(c, newFakeClock())
	o.Connections, o.MinSplit, o.afterWrite = 2, 1024, w.hook

	ch := start(t.Context(), f, newLinker(c), o)
	w.waitIn(t, 4096, 8192, 100)
	close(first)
	thief := c.waitRequest(t, func(r request) bool { return r.start > 4096 })
	close(second)
	if err := result(t, ch); err != nil {
		t.Fatal(err)
	}

	checkBytes(t, f.Path, c.data)
	// The owner had bytes [4096, 4196); the thief takes half of the rest.
	if thief.rng != "bytes=6194-8191" {
		t.Fatalf("the steal asked for %q, want bytes=6194-8191", thief.rng)
	}
	want := []string{"bytes=0-4095", "bytes=4096-8191", "bytes=6194-8191"}
	if got := rangeHeaders(c.requests()); !slices.Equal(got, want) {
		t.Fatalf("ranges asked %q, want %q", got, want)
	}
	w.eachOnce(t, 8192)
}

func TestExpiredLinkIsRefreshedOnce(t *testing.T) {
	c := newCDN(t, 16*6144)
	var refused atomic.Int32
	all := make(chan struct{})
	c.setFault(func(r request) fault {
		if r.v != "1" {
			return fault{}
		}
		if refused.Add(1) == 16 {
			close(all)
		}
		return fault{status: http.StatusForbidden}
	})
	l := newLinker(c)
	l.onRefresh = func() {
		select {
		case <-all:
		case <-time.After(testNet):
			t.Error("fewer than 16 connections met the expired link")
		}
	}
	f := testFile(t, c)

	if err := Download(t.Context(), f, l, testOptions(c, newFakeClock())); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, f.Path, c.data)
	if n := l.refreshes.Load(); n != 1 {
		t.Fatalf("Refresh ran %d times, want 1", n)
	}
	versions := map[string]int{}
	for _, r := range c.requests() {
		versions[r.v]++
	}
	if versions["1"] != 16 || versions["2"] != 16 || len(versions) != 2 {
		t.Fatalf("requests per link version %v, want 16 on each of v1 and v2", versions)
	}
	if len(l.refusedSeen) != 1 || l.refusedSeen[0] != c.srv.URL+"/blob?v=1" {
		t.Fatalf("Refresh was handed %q, want the v1 link", l.refusedSeen)
	}
}

func TestFreshLinkRefusedAgainEndsTheFile(t *testing.T) {
	c := newCDN(t, 4*6144)
	c.setFault(func(r request) fault {
		if r.v == "1" {
			return fault{status: http.StatusForbidden}
		}
		return fault{status: http.StatusGone}
	})
	l := newLinker(c)
	o := testOptions(c, newFakeClock())
	o.Connections = 4

	err := Download(t.Context(), testFile(t, c), l, o)
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusGone {
		t.Fatalf("got %v, want the 410", err)
	}
	if n := l.refreshes.Load(); n != 1 {
		t.Fatalf("Refresh ran %d times, want 1", n)
	}
}

func TestLinkerErrorsPassThroughUnchanged(t *testing.T) {
	c := newCDN(t, 5000)
	c.setFault(func(request) fault { return fault{status: http.StatusUnauthorized} })

	l := newLinker(c)
	l.linkErr = errors.New("the hub refused the token")
	if err := Download(t.Context(), testFile(t, c), l, testOptions(c, newFakeClock())); err != l.linkErr {
		t.Fatalf("Link: got %v, want its error unchanged", err)
	}

	l = newLinker(c)
	l.refreshErr = errors.New("the repo is gated")
	if err := Download(t.Context(), testFile(t, c), l, testOptions(c, newFakeClock())); err != l.refreshErr {
		t.Fatalf("Refresh: got %v, want its error unchanged", err)
	}
}

func TestBackoffHonoursRetryAfter(t *testing.T) {
	c := newCDN(t, 1000)
	clk := newFakeClock()
	c.setFault(func(r request) fault {
		switch r.id {
		case 0:
			return fault{status: http.StatusTooManyRequests, retryAfter: "7"}
		case 1:
			return fault{status: http.StatusServiceUnavailable, retryAfter: clk.Now().Add(9 * time.Second).Format(http.TimeFormat)}
		case 2:
			return fault{status: http.StatusInternalServerError}
		}
		return fault{}
	})
	f := testFile(t, c)
	ch := start(t.Context(), f, newLinker(c), testOptions(c, clk))

	// 7 s and 9 s from Retry-After, then the doubled backoff: 1 s, 2 s, 4 s.
	for i, wait := range []time.Duration{7 * time.Second, 9 * time.Second, 4 * time.Second} {
		c.waitRequest(t, func(r request) bool { return r.id == i })
		clk.waitTimer(t, wait)
		if n := len(c.requests()); n != i+1 {
			t.Fatalf("%d requests before the backoff of %s ended", n, wait)
		}
		clk.Advance(wait)
	}
	if err := result(t, ch); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, f.Path, c.data)
	if n := len(c.requests()); n != 4 {
		t.Fatalf("%d requests, want 4", n)
	}
}

func TestCutConnectionResumesFromItsOffset(t *testing.T) {
	c := newCDN(t, 6000)
	c.setFault(func(r request) fault {
		if r.id == 0 {
			return fault{cutAt: 2500}
		}
		return fault{}
	})
	f := testFile(t, c)
	if err := result(t, start(t.Context(), f, newLinker(c), testOptions(c, newFakeClock()))); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, f.Path, c.data)
	reqs := c.requests()
	if len(reqs) != 2 || reqs[1].rng != "bytes=2500-5999" {
		t.Fatalf("requests %+v, want the retry from byte 2500", reqs)
	}
}

func TestIdleConnectionIsReopened(t *testing.T) {
	c := newCDN(t, 1000)
	c.setFault(func(r request) fault {
		if r.id == 0 {
			return fault{blockAt: 400}
		}
		return fault{}
	})
	f := testFile(t, c)
	clk := newFakeClock()
	w := newWrites()
	o := testOptions(c, clk)
	o.afterWrite = w.hook

	ch := start(t.Context(), f, newLinker(c), o)
	w.waitIn(t, 0, 1000, 400)
	clk.Advance(o.IdleLimit)
	second := c.waitRequest(t, func(r request) bool { return r.id == 1 })
	if err := result(t, ch); err != nil {
		t.Fatal(err)
	}
	if second.rng != "bytes=400-999" {
		t.Fatalf("reopened with %q, want bytes=400-999", second.rng)
	}
	checkBytes(t, f.Path, c.data)
}

func TestStalledKeepsPartialAndState(t *testing.T) {
	c := newCDN(t, 10000)
	c.setFault(func(r request) fault {
		if r.id == 0 {
			return fault{cutAt: 3000}
		}
		return fault{status: http.StatusInternalServerError}
	})
	f := testFile(t, c)
	clk := newFakeClock()
	w := newWrites()
	o := testOptions(c, clk)
	o.Connections, o.afterWrite = 1, w.hook

	ch := start(t.Context(), f, newLinker(c), o)
	w.waitIn(t, 0, 10000, 3000)
	clk.waitTimer(t, time.Second)
	clk.waitTimer(t, o.StallLimit)
	clk.Advance(o.StallLimit)
	err := result(t, ch)
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("got %v, want ErrStalled", err)
	}
	if got := readState(t, f.Path+".state").Done; !slices.Equal(got, [][2]int64{{0, 3000}}) {
		t.Fatalf("state claims %v, want [[0 3000]]", got)
	}
	checkClaims(t, f, c.data)
}

func TestStallCountsBytesOnEveryConnection(t *testing.T) {
	c := newCDN(t, 4000)
	var failing atomic.Bool
	failing.Store(true)
	release := make(chan struct{})
	c.setFault(func(r request) fault {
		if r.start == 0 {
			if failing.Load() {
				return fault{status: http.StatusInternalServerError}
			}
			return fault{}
		}
		return fault{blockAt: 2100, release: release}
	})
	f := testFile(t, c)
	clk := newFakeClock()
	w := newWrites()
	o := testOptions(c, clk)
	o.Connections, o.MinSplit, o.afterWrite = 2, 1500, w.hook

	ch := start(t.Context(), f, newLinker(c), o)
	w.waitIn(t, 2000, 4000, 100)
	clk.waitTimer(t, time.Second)
	clk.waitTimer(t, o.StallLimit)
	clk.Advance(9 * time.Minute)
	clk.waitTimer(t, 2*time.Second)
	close(release)
	w.waitIn(t, 2000, 4000, 2000)
	// Minute 11: the first connection has had no byte for 11 minutes, the
	// file for 2.
	failing.Store(false)
	clk.Advance(2 * time.Minute)
	if err := result(t, ch); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, f.Path, c.data)
}

func TestRangeIgnoredFallsBackToOneConnection(t *testing.T) {
	c := newCDN(t, 8192)
	var cut atomic.Bool
	c.setFault(func(r request) fault {
		f := fault{ignoreRange: true}
		if r.rng == "bytes=0-8191" && !cut.Swap(true) {
			f.cutAt = 3000
		}
		return f
	})
	f := testFile(t, c)
	o := testOptions(c, newFakeClock())
	o.Connections, o.MinSplit = 4, 1024

	if err := result(t, start(t.Context(), f, newLinker(c), o)); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, f.Path, c.data)
	reqs := c.requests()
	i := slices.IndexFunc(reqs, func(r request) bool { return r.rng == "bytes=0-8191" })
	if i < 1 {
		t.Fatalf("requests %+v: no fallback after the ranged ones", reqs)
	}
	if got := rangeHeaders(reqs[i:]); !slices.Equal(got, []string{"bytes=0-8191", "bytes=3000-8191"}) {
		t.Fatalf("after the fallback, ranges asked %q; want the whole file, then the rest after the cut", got)
	}
}

func TestDigestMismatchDownloadsOnceMore(t *testing.T) {
	c := newCDN(t, 8192)
	c.setFault(func(r request) fault { return fault{corrupt: r.id < 4} })
	f := testFile(t, c)
	o := testOptions(c, newFakeClock())
	o.Connections, o.MinSplit = 4, 1500

	if err := Download(t.Context(), f, newLinker(c), o); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, f.Path, c.data)
	reqs := c.requests()
	if len(reqs) != 8 || !slices.Equal(rangeHeaders(reqs[:4]), rangeHeaders(reqs[4:])) {
		t.Fatalf("requests %+v, want the same 4 ranges twice", reqs)
	}
}

func TestDigestMismatchTwiceIsErrDigest(t *testing.T) {
	c := newCDN(t, 8192)
	c.setFault(func(request) fault { return fault{corrupt: true} })
	f := testFile(t, c)
	o := testOptions(c, newFakeClock())
	o.Connections, o.MinSplit = 4, 1500

	err := Download(t.Context(), f, newLinker(c), o)
	if !errors.Is(err, ErrDigest) {
		t.Fatalf("got %v, want ErrDigest", err)
	}
	checkBytes(t, f.Path, nil)
	checkGone(t, f.Path+".state")
}

func TestStalePartialStartsOver(t *testing.T) {
	c := newCDN(t, 8192)
	f := testFile(t, c)
	junk := make([]byte, 9000)
	if err := os.WriteFile(f.Path, junk, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeState(f.Path+".state", f.Size, sha256Of([]byte("another file")), ranges{{0, 8192}}); err != nil {
		t.Fatal(err)
	}
	if err := Download(t.Context(), f, newLinker(c), testOptions(c, newFakeClock())); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, f.Path, c.data)
	if got := rangeHeaders(c.requests()); !slices.Equal(got, []string{"bytes=0-4095", "bytes=4096-8191"}) {
		t.Fatalf("ranges asked %q, want the whole file", got)
	}
}

func TestFinishedPartialIsOnlyVerified(t *testing.T) {
	c := newCDN(t, 8192)
	f := testFile(t, c)
	if err := os.WriteFile(f.Path, c.data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeState(f.Path+".state", f.Size, f.Digest, ranges{{0, 8192}}); err != nil {
		t.Fatal(err)
	}
	l := newLinker(c)
	l.linkErr = errors.New("no link should be needed")
	if err := Download(t.Context(), f, l, testOptions(c, newFakeClock())); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, f.Path, c.data)
	checkGone(t, f.Path+".state")
	if n := len(c.requests()); n != 0 {
		t.Fatalf("%d requests for a finished partial", n)
	}
}

func TestSizeMismatchIsErrSize(t *testing.T) {
	c := newCDN(t, 8192)
	f := testFile(t, c)
	f.Size++
	if err := Download(t.Context(), f, newLinker(c), testOptions(c, newFakeClock())); !errors.Is(err, ErrSize) {
		t.Fatalf("Content-Range total 8192 for a file of 8193: got %v, want ErrSize", err)
	}

	// A resume past the server's end gets a 416.
	f = testFile(t, c)
	f.Size = 2 * 8192
	if err := os.WriteFile(f.Path, c.data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeState(f.Path+".state", f.Size, f.Digest, ranges{{0, 8192}}); err != nil {
		t.Fatal(err)
	}
	o := testOptions(c, newFakeClock())
	o.Connections = 1
	if err := Download(t.Context(), f, newLinker(c), o); !errors.Is(err, ErrSize) {
		t.Fatalf("416: got %v, want ErrSize", err)
	}
	if last := c.requests()[len(c.requests())-1]; last.rng != "bytes=8192-16383" {
		t.Fatalf("last request %q, want bytes=8192-16383", last.rng)
	}
}

func TestEmptyFile(t *testing.T) {
	c := newCDN(t, 0)
	for _, dg := range []Digest{sha256Of(nil), gitSHA1Of(nil)} {
		f := File{Path: t.TempDir() + "/empty.partial", Size: 0, Digest: dg}
		if err := os.WriteFile(f.Path, []byte("an older, longer partial"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := Download(t.Context(), f, newLinker(c), testOptions(c, newFakeClock())); err != nil {
			t.Fatalf("%s: %v", digestName(dg), err)
		}
		checkBytes(t, f.Path, nil)
	}
	if gitSHA1Of(nil).Hex != "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391" {
		t.Fatal("the test's git blob id of the empty file is wrong")
	}

	f := File{Path: t.TempDir() + "/empty.partial", Size: 0, Digest: sha256Of([]byte("x"))}
	if err := Download(t.Context(), f, newLinker(c), testOptions(c, newFakeClock())); !errors.Is(err, ErrDigest) {
		t.Fatalf("wrong digest: got %v, want ErrDigest", err)
	}
	if n := len(c.requests()); n != 0 {
		t.Fatalf("%d requests for an empty file", n)
	}
}

func TestUnknownSize(t *testing.T) {
	c := newCDN(t, 5000)
	c.setFault(func(r request) fault {
		f := fault{noLength: true}
		if r.id == 0 {
			f.cutAt = 1500
		}
		return f
	})
	f := File{Path: t.TempDir() + "/unknown.partial", Size: -1, Digest: gitSHA1Of(c.data)}
	if err := writeState(f.Path+".state", 5000, f.Digest, ranges{{0, 5000}}); err != nil {
		t.Fatal(err)
	}
	var stateSeen atomic.Bool
	o := testOptions(c, newFakeClock())
	o.afterWrite = func(int64, int) {
		if _, err := os.Stat(f.Path + ".state"); err == nil {
			stateSeen.Store(true)
		}
	}

	if err := result(t, start(t.Context(), f, newLinker(c), o)); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, f.Path, c.data)
	if got := rangeHeaders(c.requests()); !slices.Equal(got, []string{"", ""}) {
		t.Fatalf("ranges asked %q, want two requests for the whole file", got)
	}
	if stateSeen.Load() {
		t.Fatal("a state file existed during a download of unknown size")
	}
	checkGone(t, f.Path+".state")
}
