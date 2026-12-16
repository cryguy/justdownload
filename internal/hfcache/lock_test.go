package hfcache

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// net is how long a test waits on a step that should be immediate before it
// fails with the step's name. It never decides a pass.
const net = 30 * time.Second

// fakeClock hands each poll's wait to the test, which moves time and ends
// the wait. A send on polls means one attempt failed and Lock now waits.
type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	polls chan chan time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Unix(1_000_000, 0), polls: make(chan chan time.Time)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.polls <- ch
	return ch
}

// step waits for Lock's next poll and ends it d later.
func (c *fakeClock) step(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case ch := <-c.polls:
		c.mu.Lock()
		c.now = c.now.Add(d)
		now := c.now
		c.mu.Unlock()
		ch <- now
	case <-time.After(net):
		t.Fatal("Lock never polled")
	}
}

type lockResult struct {
	unlock func() error
	err    error
}

func goLock(ctx context.Context, path string, onWait func(time.Duration), clk clock) <-chan lockResult {
	done := make(chan lockResult, 1)
	go func() {
		u, err := lockWith(ctx, path, onWait, clk)
		done <- lockResult{u, err}
	}()
	return done
}

func await(t *testing.T, done <-chan lockResult, what string) lockResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(net):
		t.Fatalf("%s: Lock did not return", what)
		return lockResult{}
	}
}

func TestLockExcludesSecondOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "x.lock")
	unlock, err := Lock(context.Background(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tryLock(path); !errors.Is(err, errBusy) {
		t.Fatalf("second attempt while held: %v, want busy", err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	if err := unlock(); err != nil {
		t.Fatalf("second unlock: %v", err)
	}
	again, err := tryLock(path)
	if err != nil {
		t.Fatalf("attempt after release: %v", err)
	}
	if err := again(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); isWindows != os.IsNotExist(err) {
		t.Errorf("lock file after release: %v (filelock deletes it on Windows only)", err)
	}
}

func TestLockWaitCadence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	unlock, err := Lock(context.Background(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	var waits []time.Duration
	clk := newFakeClock()
	done := goLock(context.Background(), path, func(d time.Duration) { waits = append(waits, d) }, clk)

	for range 401 { // 401 polls of 50 ms: 20.05 s waited
		clk.step(t, lockPoll)
	}
	// Release only while Lock sits in its next wait, so the attempt that
	// follows is the one that wins.
	select {
	case ch := <-clk.polls:
		if err := unlock(); err != nil {
			t.Fatal(err)
		}
		ch <- clk.Now()
	case <-time.After(net):
		t.Fatal("Lock never polled")
	}
	r := await(t, done, "after release")
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer func() { _ = r.unlock() }()
	want := []time.Duration{10 * time.Second, 20 * time.Second}
	if fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Errorf("onWait calls %v, want %v", waits, want)
	}
}

func TestLockStopsWithContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	unlock, err := Lock(context.Background(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unlock() }()
	ctx, cancel := context.WithCancel(context.Background())
	clk := newFakeClock()
	done := goLock(ctx, path, nil, clk)
	select {
	case <-clk.polls: // waiting; this wait is never ended
	case <-time.After(net):
		t.Fatal("Lock never polled")
	}
	cancel()
	if r := await(t, done, "after cancel"); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("Lock after cancel: %v", r.err)
	}
}

// helper runs this test binary as a second process that takes the lock at
// path. It answers on stdout: "locked"/"acquired" once it holds the lock,
// "waiting" when the lock is held elsewhere, "busy"/"free" for a probe, and
// "released"; a line on stdin makes it release.
type helper struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Scanner
}

func startHelper(t *testing.T, mode, path string) *helper {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), "HFCACHE_LOCK_HELPER="+mode, "HFCACHE_LOCK_PATH="+path)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h := &helper{cmd: cmd, in: in, out: bufio.NewScanner(out)}
	t.Cleanup(func() {
		_ = in.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return h
}

func (h *helper) expect(t *testing.T, want string) {
	t.Helper()
	got := make(chan string, 1)
	go func() {
		if h.out.Scan() {
			got <- h.out.Text()
			return
		}
		got <- fmt.Sprintf("<eof: %v>", h.out.Err())
	}()
	select {
	case line := <-got:
		if line != want {
			t.Fatalf("helper said %q, want %q", line, want)
		}
	case <-time.After(net):
		_ = h.cmd.Process.Kill()
		t.Fatalf("helper never said %q", want)
	}
}

func (h *helper) release(t *testing.T) {
	t.Helper()
	if _, err := io.WriteString(h.in, "release\n"); err != nil {
		t.Fatal(err)
	}
}

func TestLockAcrossProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".locks", "models--org--name", testEtag+".lock")

	// Another process holds it: we wait, then get it once it lets go.
	holder := startHelper(t, "hold", path)
	holder.expect(t, "locked")
	if _, err := tryLock(path); !errors.Is(err, errBusy) {
		t.Fatalf("attempt while another process holds it: %v, want busy", err)
	}
	clk := newFakeClock()
	done := goLock(context.Background(), path, nil, clk)
	select {
	case ch := <-clk.polls:
		holder.release(t)
		holder.expect(t, "released")
		ch <- clk.Now()
	case <-time.After(net):
		t.Fatal("Lock never polled")
	}
	r := await(t, done, "after the other process released")
	if r.err != nil {
		t.Fatal(r.err)
	}

	// We hold it: the other process sees it busy, waits, then gets it.
	probe := startHelper(t, "probe", path)
	probe.expect(t, "busy")
	waiter := startHelper(t, "wait", path)
	waiter.expect(t, "waiting")
	if err := r.unlock(); err != nil {
		t.Fatal(err)
	}
	waiter.expect(t, "acquired")
	waiter.release(t)
	waiter.expect(t, "released")
}

func TestHelperProcess(t *testing.T) {
	mode := os.Getenv("HFCACHE_LOCK_HELPER")
	if mode == "" {
		t.Skip("run as a helper process only")
	}
	os.Exit(runHelper(mode, os.Getenv("HFCACHE_LOCK_PATH")))
}

func runHelper(mode, path string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 2*net)
	defer cancel()
	stdin := bufio.NewScanner(os.Stdin)
	say := func(s string) { fmt.Println(s) }
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "helper:", err)
		return 1
	}
	var unlock func() error
	switch mode {
	case "probe":
		u, err := tryLock(path)
		if errors.Is(err, errBusy) {
			say("busy")
			return 0
		}
		if err != nil {
			return fail(err)
		}
		say("free")
		return exitWith(u())
	case "hold":
		u, err := Lock(ctx, path, nil)
		if err != nil {
			return fail(err)
		}
		unlock = u
		say("locked")
	case "wait":
		u, err := tryLock(path)
		if errors.Is(err, errBusy) {
			say("waiting")
			u, err = Lock(ctx, path, nil)
		}
		if err != nil {
			return fail(err)
		}
		unlock = u
		say("acquired")
	default:
		return fail(fmt.Errorf("unknown mode %q", mode))
	}
	stdin.Scan()
	if err := unlock(); err != nil {
		return fail(err)
	}
	say("released")
	return 0
}

func exitWith(err error) int {
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper:", err)
		return 1
	}
	return 0
}
