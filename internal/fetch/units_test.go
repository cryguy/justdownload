package fetch

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRangesAddMerges(t *testing.T) {
	var r ranges
	for _, s := range []span{{10, 20}, {30, 40}, {0, 5}, {20, 25}, {5, 10}, {35, 50}, {60, 70}, {25, 30}, {65, 66}, {7, 7}} {
		r = r.add(s)
	}
	if want := (ranges{{0, 50}, {60, 70}}); !slices.Equal(r, want) {
		t.Fatalf("got %v, want %v", r, want)
	}
	if got, want := r.missing(80), []span{{50, 60}, {70, 80}}; !slices.Equal(got, want) {
		t.Fatalf("missing: got %v, want %v", got, want)
	}
	if got := r.total(); got != 60 {
		t.Fatalf("total %d, want 60", got)
	}
	if got := (ranges{}).missing(9); !slices.Equal(got, []span{{0, 9}}) {
		t.Fatalf("missing of nothing: %v", got)
	}
}

func TestNewPlanHalvesTheLargestPiece(t *testing.T) {
	p := newPlan([]span{{0, 100}}, 4, 10)
	if want := []span{{0, 25}, {25, 50}, {50, 75}, {75, 100}}; !slices.Equal(p.queue, want) {
		t.Fatalf("got %v, want %v", p.queue, want)
	}
	p = newPlan([]span{{0, 30}}, 16, 10)
	if want := []span{{0, 15}, {15, 30}}; !slices.Equal(p.queue, want) {
		t.Fatalf("pieces under 2×minSplit stay whole: got %v, want %v", p.queue, want)
	}
}

func TestPlanStealsBeyondTheClaimedBytes(t *testing.T) {
	p := &plan{minSplit: 10}
	a := &segment{pos: 0, claimed: 0, end: 50}
	b := &segment{pos: 100, claimed: 140, end: 200}
	p.active = []*segment{a, b}
	s := p.next()
	if s == nil || s.pos != 170 || s.end != 200 || b.end != 170 {
		t.Fatalf("stole %+v from %+v, want [170, 200) from the segment with 60 bytes left", s, b)
	}
	off, m := p.claim(b, 64)
	if off != 100 || m != 64 {
		t.Fatalf("claim: %d bytes at %d", m, off)
	}
	p.commit(b)
	if off, m = p.claim(b, 64); off != 164 || m != 6 {
		t.Fatalf("claim past the new end: %d bytes at %d, want 6 at 164", m, off)
	}
	p.active = []*segment{{pos: 0, claimed: 0, end: 19}}
	if s := p.next(); s != nil {
		t.Fatalf("stole %+v from a segment under 2×minSplit", s)
	}
}

func TestNextWaitDoublesToItsCap(t *testing.T) {
	c := &conn{wait: retryBase}
	var got []time.Duration
	for range 7 {
		got = append(got, c.nextWait(0, time.Hour))
	}
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30}
	for i := range want {
		want[i] *= time.Second
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	c = &conn{wait: retryBase}
	if d := c.nextWait(7*time.Second, time.Hour); d != 7*time.Second {
		t.Fatalf("Retry-After 7s: waited %s", d)
	}
	if d := c.nextWait(time.Hour, 10*time.Minute); d != 10*time.Minute {
		t.Fatalf("Retry-After 1h, stall limit 10m: waited %s", d)
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Duration{
		"":     0,
		"7":    7 * time.Second,
		" 12":  12 * time.Second,
		"-3":   0,
		"soon": 0,
		now.Add(9 * time.Second).Format(http.TimeFormat): 9 * time.Second,
		now.Add(-time.Hour).Format(http.TimeFormat):      0,
	} {
		if got := retryAfter(v, now); got != want {
			t.Errorf("Retry-After %q: got %s, want %s", v, got, want)
		}
	}
}

func TestParseContentRange(t *testing.T) {
	for _, tc := range []struct {
		v            string
		first, total int64
		ok           bool
	}{
		{"bytes 0-99/100", 0, 100, true},
		{"bytes 500-999/*", 500, -1, true},
		{"bytes 5-4/100", 0, 0, false},
		{"bytes 0-100/100", 0, 0, false},
		{"bytes */100", 0, 0, false},
		{"0-99/100", 0, 0, false},
	} {
		first, total, ok := parseContentRange(tc.v)
		if first != tc.first || total != tc.total || ok != tc.ok {
			t.Errorf("%q: got %d %d %v", tc.v, first, total, ok)
		}
	}
}

func TestLoadStateRejectsWhatDoesNotMatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.state")
	dg := Digest{Algo: SHA256, Hex: "AB" + strings.Repeat("cd", 31)}
	if err := writeState(path, 1000, dg, ranges{{0, 100}, {200, 300}}); err != nil {
		t.Fatal(err)
	}
	if got, ok := loadState(path, 1000, dg, 300); !ok || !slices.Equal(got, ranges{{0, 100}, {200, 300}}) {
		t.Fatalf("a matching state: got %v %v", got, ok)
	}
	if _, ok := loadState(path, 1001, dg, 300); ok {
		t.Fatal("accepted a state for another size")
	}
	if _, ok := loadState(path, 1000, Digest{Algo: GitSHA1, Hex: dg.Hex[:40]}, 300); ok {
		t.Fatal("accepted a state for another digest")
	}
	if _, ok := loadState(path, 1000, dg, 299); ok {
		t.Fatal("accepted a state that names bytes past the partial's end")
	}
	for name, body := range map[string]string{
		"version":   `{"version":2,"size":1000,"digest":"` + digestName(dg) + `","done":[]}`,
		"overlap":   `{"version":1,"size":1000,"digest":"` + digestName(dg) + `","done":[[0,100],[50,150]]}`,
		"past size": `{"version":1,"size":1000,"digest":"` + digestName(dg) + `","done":[[900,1001]]}`,
		"empty":     `{"version":1,"size":1000,"digest":"` + digestName(dg) + `","done":[[5,5]]}`,
		"torn":      `{"version":1,"size":10`,
	} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, ok := loadState(path, 1000, dg, 1000); ok {
			t.Errorf("accepted a state with a bad %s", name)
		}
	}
}

func TestProgressIsThrottledButPhasesAreNot(t *testing.T) {
	clk := newFakeClock()
	var n atomic.Int64
	got := make(chan int64, 16)
	r := newReporter(clk, func(p Progress) { got <- p.Done }, func() Progress { return Progress{Done: n.Add(1)} })
	next := func() int64 {
		t.Helper()
		select {
		case v := <-got:
			return v
		case <-time.After(testNet):
			t.Fatal("no progress came")
			return 0
		}
	}

	r.changed()
	if v := next(); v != 1 {
		t.Fatalf("first change: snapshot %d", v)
	}
	r.changed()
	r.changed()
	clk.waitTimer(t, progressEvery)
	if len(got) != 0 {
		t.Fatal("a change was sent within 200 ms of the last")
	}
	clk.Advance(progressEvery)
	if v := next(); v != 2 {
		t.Fatalf("after 200 ms: snapshot %d, want the two changes sent as one", v)
	}
	r.changed()
	r.phase()
	if v := next(); v != 3 {
		t.Fatalf("phase change: snapshot %d, want it sent at once", v)
	}
	r.stop()
	close(got)
	for v := range got {
		if v != 4 {
			t.Fatalf("after stop: snapshot %d", v)
		}
	}
}

func TestCheckFileRejectsBadDigests(t *testing.T) {
	for _, f := range []File{
		{Path: "", Size: 1},
		{Path: "p", Size: -2},
		{Path: "p", Size: 1, Digest: Digest{Algo: SHA256, Hex: "abc"}},
		{Path: "p", Size: 1, Digest: Digest{Algo: GitSHA1, Hex: "zz" + sha256Of(nil).Hex[:38]}},
		{Path: "p", Size: 1, Digest: Digest{Algo: 9}},
	} {
		if err := checkFile(f); err == nil {
			t.Errorf("accepted %+v", f)
		}
	}
}
