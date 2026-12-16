package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cryguy/justdownload/internal/fakehub"
	"github.com/cryguy/justdownload/internal/fetch"
)

// fakeClock is the time run sees: sleeping moves it forward at once.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return nil
}

type cliResult struct {
	stdout, stderr string
	code           int
}

// runCLI runs the command against hub with HF_HOME at home.
func runCLI(t *testing.T, ctx context.Context, hub *fakehub.Hub, home string, env map[string]string, args ...string) cliResult {
	t.Helper()
	return runCLIObserved(t, ctx, hub, home, env, nil, args...)
}

func runCLIObserved(t *testing.T, ctx context.Context, hub *fakehub.Hub, home string, env map[string]string, observe func(string, fetch.Progress), args ...string) cliResult {
	t.Helper()
	vars := map[string]string{"HF_ENDPOINT": hub.URL, "HF_HOME": home}
	for k, v := range env {
		vars[k] = v
	}
	var stdout, stderr bytes.Buffer
	clock := &fakeClock{now: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	code := run(ctx, args, &system{
		stdout:      &stdout,
		stderr:      &stderr,
		getenv:      func(k string) string { return vars[k] },
		home:        t.TempDir(),
		width:       func() int { return 80 },
		stderrWidth: func() int { return 80 },
		http:        &http.Client{},
		now:         clock.Now,
		sleep:       clock.sleep,
		observe:     observe,
	})
	return cliResult{stdout.String(), stderr.String(), code}
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func newTestHub(t *testing.T, large []byte) *fakehub.Hub {
	t.Helper()
	h := fakehub.New()
	t.Cleanup(h.Close)
	h.AddRepo(fakehub.Repo{ID: "org/tiny", Files: map[string]fakehub.File{
		"config.json":         {Data: []byte(`{"a": 1}`)},
		"model.safetensors":   {Data: large, Large: true},
		"sub/dir/weights.bin": {Data: []byte("weights"), Large: true},
		"README.md":           {Data: []byte("# tiny")},
	}})
	return h
}

func lines(s string) []string {
	return strings.Split(strings.TrimRight(strings.ReplaceAll(s, "\r\n", "\n"), "\n"), "\n")
}

func TestSingleFileToCache(t *testing.T) {
	h := newTestHub(t, randomBytes(t, 1<<20))
	home := t.TempDir()
	r := runCLI(t, context.Background(), h, home, nil, "org/tiny", "config.json", "--format", "agent")
	if r.code != 0 {
		t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
	}
	commit := h.CommitOf("model", "org/tiny")
	want := filepath.Join(home, "hub", "models--org--tiny", "snapshots", commit, "config.json")
	if got := lines(r.stdout); len(got) != 1 || got[0] != "path="+want {
		t.Fatalf("stdout %q, want path=%s", r.stdout, want)
	}
	data, err := os.ReadFile(want)
	if err != nil || string(data) != `{"a": 1}` {
		t.Fatalf("pointer content %q %v", data, err)
	}
	ref, err := os.ReadFile(filepath.Join(home, "hub", "models--org--tiny", "refs", "main"))
	if err != nil || string(ref) != commit {
		t.Fatalf("refs/main %q %v", ref, err)
	}
	if _, err := os.Stat(filepath.Join(home, "hub", "models--org--tiny", "blobs", fakehub.GitETag([]byte(`{"a": 1}`)))); err != nil {
		t.Fatalf("blob: %v", err)
	}

	// A second run answers from the cache: one HEAD, no bytes.
	before := len(h.Requests())
	r = runCLI(t, context.Background(), h, home, nil, "org/tiny", "config.json", "-q")
	if r.code != 0 || lines(r.stdout)[0] != want {
		t.Fatalf("second run: %d %q %q", r.code, r.stdout, r.stderr)
	}
	for _, req := range h.Requests()[before:] {
		if req.Server == "cdn" || req.Method == http.MethodGet {
			t.Errorf("second run fetched %s %s", req.Method, req.Path)
		}
	}
}

func TestSnapshotWithIncludeAndHumanOutput(t *testing.T) {
	large := randomBytes(t, 3<<20)
	h := newTestHub(t, large)
	home := t.TempDir()
	r := runCLI(t, context.Background(), h, home, map[string]string{"HF_HUB_DISABLE_PROGRESS_BARS": "1"},
		"org/tiny", "--include", "*.safetensors", "--include", "sub/", "--format", "human")
	if r.code != 0 {
		t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
	}
	snap := filepath.Join(home, "hub", "models--org--tiny", "snapshots", h.CommitOf("model", "org/tiny"))
	want := []string{"\x1b[32m✓ Downloaded\x1b[0m", "  path: " + snap}
	if runtime.GOOS == "windows" {
		want[0] = "\x1b[32m[OK] Downloaded\x1b[0m"
	}
	if got := lines(r.stdout); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("stdout %q, want %q", got, want)
	}
	got, err := os.ReadFile(filepath.Join(snap, "model.safetensors"))
	if err != nil || !bytes.Equal(got, large) {
		t.Fatalf("model.safetensors: %d bytes, %v", len(got), err)
	}
	if _, err := os.Stat(filepath.Join(snap, "sub", "dir", "weights.bin")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(snap, "config.json")); err == nil {
		t.Fatal("config.json was not included but got downloaded")
	}
	if _, err := os.Stat(filepath.Join(home, "hub", "models--org--tiny", "trees", h.CommitOf("model", "org/tiny")+".json")); err != nil {
		t.Fatalf("tree cache: %v", err)
	}
}

func TestLocalDir(t *testing.T) {
	h := newTestHub(t, randomBytes(t, 1<<20))
	home, dir := t.TempDir(), t.TempDir()
	r := runCLI(t, context.Background(), h, home, nil, "org/tiny", "--local-dir", dir, "--json")
	if r.code != 0 {
		t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
	}
	real, _ := filepath.EvalSymlinks(dir)
	if got := lines(r.stdout)[0]; got != pyJSONObject([]string{"path"}, []string{real}) {
		t.Fatalf("stdout %q", got)
	}
	for _, f := range []string{"config.json", "README.md", filepath.Join("sub", "dir", "weights.bin"), "model.safetensors"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Error(err)
		}
	}
	meta, err := os.ReadFile(filepath.Join(dir, ".cache", "huggingface", "download", "config.json.metadata"))
	if err != nil || !strings.HasPrefix(string(meta), h.CommitOf("model", "org/tiny")) {
		t.Fatalf("metadata %q %v", meta, err)
	}
}

func TestDryRun(t *testing.T) {
	h := newTestHub(t, randomBytes(t, 2_000_000))
	home := t.TempDir()
	runCLI(t, context.Background(), h, home, nil, "org/tiny", "README.md", "-q")
	r := runCLI(t, context.Background(), h, home, nil, "org/tiny", "--dry-run", "--format", "agent")
	if r.code != 0 {
		t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
	}
	want := []string{
		"[dry-run] Will download 3 files (out of 4) totalling 2.0M.",
		"file\tsize",
		"README.md\t-",
		"config.json\t8.0",
		"model.safetensors\t2.0M",
		"sub/dir/weights.bin\t7.0",
	}
	if got := lines(r.stdout); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("stdout:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if _, err := os.Stat(filepath.Join(home, "hub", "models--org--tiny", "blobs", fakehub.LFSETag(nil))); err == nil {
		t.Fatal("dry run downloaded")
	}
}

func TestResumeAfterInterrupt(t *testing.T) {
	large := randomBytes(t, 4<<20)
	h := newTestHub(t, large)
	home := t.TempDir()
	const mark = 3 << 20
	block := h.BlockAt(mark)
	ctx, cancel := context.WithCancel(context.Background())
	// The server stops at the mark; cancel once all bytes before it are on
	// disk, so the interrupted run has something to keep.
	written := make(chan struct{})
	var once sync.Once
	observe := func(_ string, p fetch.Progress) {
		if p.Done >= mark {
			once.Do(func() { close(written) })
		}
	}
	done := make(chan cliResult)
	go func() {
		done <- runCLIObserved(t, ctx, h, home, map[string]string{"HF_HUB_DISABLE_PROGRESS_BARS": "0"}, observe, "org/tiny", "model.safetensors", "--connections", "1", "-q")
	}()
	select {
	case <-written:
	case <-time.After(30 * time.Second):
		t.Fatal("the download never wrote the bytes before the 3 MiB mark")
	}
	cancel()
	block.Release()
	r := <-done
	if r.code != 1 || !strings.Contains(r.stderr, "Aborted!") {
		t.Fatalf("interrupted run: %d %q", r.code, r.stderr)
	}

	before := len(h.Requests())
	r = runCLI(t, context.Background(), h, home, nil, "org/tiny", "model.safetensors", "--connections", "1", "-q")
	if r.code != 0 {
		t.Fatalf("resumed run: %d %q", r.code, r.stderr)
	}
	got, err := os.ReadFile(lines(r.stdout)[0])
	if err != nil || !bytes.Equal(got, large) {
		t.Fatalf("resumed file: %d bytes, %v", len(got), err)
	}
	for _, req := range h.Requests()[before:] {
		if req.Server != "cdn" || req.Method != http.MethodGet {
			continue
		}
		if req.Range == "" || strings.HasPrefix(req.Range, "bytes=0-") {
			t.Errorf("resumed run asked for %q: it should only fetch what was missing", req.Range)
		}
	}
}

func TestErrors(t *testing.T) {
	h := newTestHub(t, randomBytes(t, 1024))
	home := t.TempDir()
	cases := []struct {
		args []string
		env  map[string]string
		code int
		err  string
	}{
		{[]string{"org/tiny", "nope.json"}, nil, 1, "Error: File not found in model 'org/tiny'.\nURL: " + h.URL + "/org/tiny/resolve/main/nope.json"},
		{[]string{"org/tiny", "config.json"}, map[string]string{"HF_HUB_OFFLINE": "1"}, 1, "Error: Local entry not found. Cannot reach " + h.URL + "/org/tiny/resolve/main/config.json: offline mode is enabled. To disable it, please unset the `HF_HUB_OFFLINE` environment variable."},
		{[]string{"org/tiny"}, map[string]string{"HF_HUB_OFFLINE": "1"}, 1, "Error: Local entry not found. Cannot reach " + h.URL + "/api/models/org/tiny/revision/main: offline mode is enabled. To disable it, please unset the `HF_HUB_OFFLINE` environment variable."},
		{[]string{"org/tiny", "--local-dir", "a", "--cache-dir", "b"}, nil, 1, "Error: Cannot use both `--local-dir` and `--cache-dir` at the same time. Use `--cache-dir` (or set the HF_HOME environment variable) for shared caching, or `--local-dir` for a one-off download to a specific directory."},
		{[]string{"a/b/c"}, nil, 1, "Error: Invalid value. Repo id must be in the form 'repo_name' or 'namespace/repo_name': 'a/b/c'. Use `repo_type` argument if needed."},
		{[]string{"org/tiny", "--bogus"}, nil, 2, usageLine + "\nTry 'justdownload --help' for help.\n\nError: No such option '--bogus'."},
	}
	for _, c := range cases {
		r := runCLI(t, context.Background(), h, home, c.env, append(c.args, "--format", "agent")...)
		if r.code != c.code || strings.Join(lines(r.stderr), "\n") != c.err {
			t.Errorf("%q: exit %d, stderr:\n%s\nwant exit %d:\n%s", c.args, r.code, r.stderr, c.code, c.err)
		}
	}
}

func TestOfflineSnapshotMustBeComplete(t *testing.T) {
	h := newTestHub(t, randomBytes(t, 1024))
	home := t.TempDir()
	if r := runCLI(t, context.Background(), h, home, nil, "org/tiny", "--include", "*.json", "-q"); r.code != 0 {
		t.Fatalf("download: %d %q", r.code, r.stderr)
	}
	offline := map[string]string{"HF_HUB_OFFLINE": "1"}
	r := runCLI(t, context.Background(), h, home, offline, "org/tiny", "--include", "*.json", "-q")
	snap := filepath.Join(home, "hub", "models--org--tiny", "snapshots", h.CommitOf("model", "org/tiny"))
	if r.code != 0 || lines(r.stdout)[0] != snap {
		t.Fatalf("complete offline snapshot: %d %q %q", r.code, r.stdout, r.stderr)
	}
	r = runCLI(t, context.Background(), h, home, offline, "org/tiny", "--format", "agent")
	want := "Error: Local entry not found. The cached snapshot for 'org/tiny' (revision 'main', commit " + h.CommitOf("model", "org/tiny") +
		") is incomplete: 3 file(s) are missing (README.md, model.safetensors, sub/dir/weights.bin). The Hub could not be reached (OfflineModeIsEnabled: Cannot reach " +
		h.URL + "/api/models/org/tiny/revision/main: offline mode is enabled. To disable it, please unset the `HF_HUB_OFFLINE` environment variable.). Re-run the download with network access to complete the snapshot.\nIncomplete snapshot available at: " + snap
	if r.code != 1 || strings.Join(lines(r.stderr), "\n") != want {
		t.Fatalf("incomplete offline snapshot: exit %d\n%s\nwant\n%s", r.code, r.stderr, want)
	}
}

// TestHFReadsOurCache runs hf 2.x itself, offline, on a cache we wrote: it
// must find every file we downloaded. It runs when JD_HF_CLI names an hf
// executable.
func TestHFReadsOurCache(t *testing.T) {
	hf := os.Getenv("JD_HF_CLI")
	if hf == "" {
		t.Skip("set JD_HF_CLI to an hf 2.x executable")
	}
	h := newTestHub(t, randomBytes(t, 2<<20))
	home := t.TempDir()
	r := runCLI(t, context.Background(), h, home, nil, "org/tiny", "-q")
	if r.code != 0 {
		t.Fatalf("our download: %d %q", r.code, r.stderr)
	}
	ours := lines(r.stdout)[0]
	for _, args := range [][]string{{"org/tiny"}, {"org/tiny", "model.safetensors"}, {"org/tiny", "sub/dir/weights.bin"}} {
		cmd := exec.Command(hf, append([]string{"download"}, append(args, "--format", "quiet")...)...)
		cmd.Env = append(os.Environ(), "HF_HOME="+home, "HF_ENDPOINT="+h.URL, "HF_HUB_OFFLINE=1")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("hf %q: %v\n%s", args, err, out)
		}
		got := strings.TrimSpace(string(out))
		want := ours
		if len(args) > 1 {
			want = filepath.Join(ours, filepath.FromSlash(args[1]))
		}
		if got != want {
			t.Errorf("hf %q printed %q, want %q", args, got, want)
		}
	}

	// Offline with only part of the repo cached, hf and we refuse alike.
	partial := t.TempDir()
	if r := runCLI(t, context.Background(), h, partial, nil, "org/tiny", "--include", "*.json", "-q"); r.code != 0 {
		t.Fatalf("partial download: %d %q", r.code, r.stderr)
	}
	ourErr := runCLI(t, context.Background(), h, partial, map[string]string{"HF_HUB_OFFLINE": "1"}, "org/tiny", "--format", "agent")
	cmd := exec.Command(hf, "download", "org/tiny", "--format", "agent")
	cmd.Env = append(os.Environ(), "HF_HOME="+partial, "HF_ENDPOINT="+h.URL, "HF_HUB_OFFLINE=1")
	var hfErr bytes.Buffer
	cmd.Stderr = &hfErr
	if err := cmd.Run(); err == nil {
		t.Fatal("hf accepted an incomplete snapshot offline")
	}
	hfLine := ""
	for _, l := range lines(hfErr.String()) {
		if strings.HasPrefix(l, "Error: ") {
			hfLine = l
		}
	}
	if ourLine := lines(ourErr.stderr)[0]; ourLine != hfLine {
		t.Errorf("incomplete snapshot:\nours %s\nhf   %s", ourLine, hfLine)
	}
}
