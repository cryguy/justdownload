package hub_test

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cryguy/justdownload/internal/fakehub"
	"github.com/cryguy/justdownload/internal/hub"
)

var update = flag.Bool("update", false, "rewrite testdata/cli from the hf CLI named by JD_HF_CLI")

// cliCase is one refusal that hf download prints, captured from the real hf
// CLI run against the fake Hub and replayed with our client.
type cliCase struct {
	name     string
	args     []string // after "hf download"
	token    string
	hubFail  int // status the Hub answers every request with, 0 for none
	repoType string
	repo     string
	revision string
	file     string // "" asks for the revision like a whole-repo download
}

var cliCases = []cliCase{
	{name: "file-repo-not-found-token", args: []string{"nobody/nothing", "config.json"}, token: "hf_wrong", repo: "nobody/nothing", file: "config.json"},
	{name: "file-repo-not-found-anon-http", args: []string{"nobody/nothing", "config.json"}, repo: "nobody/nothing", file: "config.json"},
	{name: "file-gated-anon", args: []string{"org/gated", "a.txt"}, repo: "org/gated", file: "a.txt"},
	{name: "file-gated-token", args: []string{"org/gated", "a.txt"}, token: "hf_wrong", repo: "org/gated", file: "a.txt"},
	{name: "file-revision-not-found", args: []string{"org/tiny", "config.json", "--revision", "nope"}, repo: "org/tiny", revision: "nope", file: "config.json"},
	{name: "file-revision-slash", args: []string{"org/tiny", "config.json", "--revision", "refs/pr/1"}, repo: "org/tiny", revision: "refs/pr/1", file: "config.json"},
	{name: "file-entry-not-found", args: []string{"org/tiny", "sub dir/nope.json"}, repo: "org/tiny", file: "sub dir/nope.json"},
	{name: "file-500", args: []string{"org/tiny", "config.json"}, hubFail: 500, repo: "org/tiny", file: "config.json"},
	{name: "file-429", args: []string{"org/tiny", "config.json"}, hubFail: 429, repo: "org/tiny", file: "config.json"},
	{name: "dataset-entry-not-found", args: []string{"org/data", "nope.txt", "--repo-type", "dataset"}, repoType: "dataset", repo: "org/data", file: "nope.txt"},
	{name: "space-repo-not-found-token", args: []string{"org/nospace", "app.py", "--repo-type", "space"}, token: "hf_wrong", repoType: "space", repo: "org/nospace", file: "app.py"},
	{name: "repo-revision-not-found", args: []string{"org/tiny", "--revision", "nope"}, repo: "org/tiny", revision: "nope"},
	{name: "repo-not-found-token", args: []string{"nobody/nothing"}, token: "hf_wrong", repo: "nobody/nothing"},
	{name: "repo-gated-anon", args: []string{"org/gated"}, repo: "org/gated"},
	{name: "dataset-repo-gated-token", args: []string{"org/gdata", "--repo-type", "dataset"}, token: "hf_wrong", repoType: "dataset", repo: "org/gdata"},
}

func newCLIHub(t *testing.T, c cliCase) *fakehub.Hub {
	t.Helper()
	h := fakehub.New()
	t.Cleanup(h.Close)
	h.AddRepo(fakehub.Repo{ID: "org/tiny", Files: map[string]fakehub.File{"config.json": {Data: []byte("{}")}}})
	h.AddRepo(fakehub.Repo{ID: "org/gated", Gated: true, Token: "hf_good", Files: map[string]fakehub.File{"a.txt": {Data: []byte("a")}}})
	h.AddRepo(fakehub.Repo{Type: "dataset", ID: "org/data", Files: map[string]fakehub.File{"d.txt": {Data: []byte("d")}}})
	h.AddRepo(fakehub.Repo{Type: "dataset", ID: "org/gdata", Gated: true, Token: "hf_good", Files: map[string]fakehub.File{"d.txt": {Data: []byte("d")}}})
	if c.hubFail != 0 {
		// Retry-After 0 keeps hf's own retries to a second each.
		h.FailHubNext(1000, c.hubFail, "0")
	}
	return h
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")

// hfErrorMessage returns what hf printed after "Error: ", without the hint.
func hfErrorMessage(stderr string) (string, bool) {
	stderr = strings.ReplaceAll(ansi.ReplaceAllString(stderr, ""), "\r\n", "\n")
	_, msg, ok := strings.Cut(stderr, "Error: ")
	if !ok {
		return "", false
	}
	msg, _, _ = strings.Cut(msg, "\nHint: ")
	return strings.TrimRight(msg, "\n"), true
}

func goldenPath(name string) string { return filepath.Join("testdata", "cli", name+".golden") }

func TestCaptureCLIGoldens(t *testing.T) {
	hf := os.Getenv("JD_HF_CLI")
	if !*update || hf == "" {
		t.Skip("run with -update and JD_HF_CLI=<hf executable> to capture")
	}
	for _, c := range cliCases {
		t.Run(c.name, func(t *testing.T) {
			h := newCLIHub(t, c)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, hf, append(append([]string{"download"}, c.args...), "--format", "human")...)
			cmd.Env = append(os.Environ(), "HF_ENDPOINT="+h.URL, "HF_HOME="+t.TempDir(),
				"HF_HUB_DISABLE_UPDATE_CHECK=1", "HF_HUB_DISABLE_TELEMETRY=1", "HF_DEBUG=", "HF_TOKEN="+c.token)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Run(); err == nil {
				t.Fatalf("hf download succeeded; stderr:\n%s", stderr.String())
			}
			msg, ok := hfErrorMessage(stderr.String())
			if !ok {
				t.Fatalf("no Error: line in:\n%s", stderr.String())
			}
			msg = strings.ReplaceAll(msg, h.URL, "{{ENDPOINT}}")
			if err := os.MkdirAll(filepath.Dir(goldenPath(c.name)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(goldenPath(c.name), []byte(msg), 0o644); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCLIMessageMatchesHF(t *testing.T) {
	for _, c := range cliCases {
		t.Run(c.name, func(t *testing.T) {
			want, err := os.ReadFile(goldenPath(c.name))
			if err != nil {
				t.Fatal(err)
			}
			h := newCLIHub(t, c)
			client := &hub.Client{Endpoint: h.URL, Token: c.token, UserAgent: "justdownload/test"}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if c.file != "" {
				_, err = client.Resolve(ctx, c.repoType, c.repo, c.revision, c.file)
			} else {
				_, err = client.RevisionCommit(ctx, c.repoType, c.repo, c.revision)
			}
			herr, ok := errors.AsType[*hub.Error](err)
			if !ok {
				t.Fatalf("got %v, want a *hub.Error", err)
			}
			got := strings.ReplaceAll(herr.CLIMessage(), h.URL, "{{ENDPOINT}}")
			if got != string(want) {
				t.Errorf("CLIMessage:\n%s\nhf printed:\n%s", got, want)
			}
		})
	}
}

// TestCLIMessageAnonymousMissingRepoHTTPS replays the one golden that needs an
// https endpoint: hf only reads an anonymous 401 as "repo not found" on
// https. Captured from hf 2.7.0 against huggingface.co.
func TestCLIMessageAnonymousMissingRepoHTTPS(t *testing.T) {
	u := "https://huggingface.co/nonexistent-org-zz9/nope-repo-zz9/resolve/main/config.json"
	req, _ := http.NewRequest(http.MethodHead, u, nil)
	resp := &http.Response{
		StatusCode: 401, Status: "401 Unauthorized", Request: req,
		Header: http.Header{
			"X-Error-Message": {"Invalid username or password."},
			"X-Request-Id":    {"Root=1-6b226ddf-5b782da6364c68492fb66fea"},
		},
	}
	err := hub.CheckResponse(resp)
	herr, ok := errors.AsType[*hub.Error](err)
	if !ok || herr.Kind != hub.KindRepoNotFound {
		t.Fatalf("got %v", err)
	}
	want := "Model 'nonexistent-org-zz9/nope-repo-zz9' not found.\n" +
		"If the repo is private, make sure you are authenticated and your token has the required permissions.\n" +
		"If the repo does not exist, create it with: hf repos create nonexistent-org-zz9/nope-repo-zz9"
	if got := herr.CLIMessage(); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	wantMsg := fmt.Sprintf("401 Client Error. (Request ID: Root=1-6b226ddf-5b782da6364c68492fb66fea)\n\n"+
		"Repository Not Found for url: %s.\n"+
		"Please make sure you specified the correct `repo_id` and `repo_type`.\n"+
		"If you are trying to access a private or gated repo, make sure you are authenticated and your token has the required permissions.\n"+
		"For more details, see https://huggingface.co/docs/huggingface_hub/authentication\n"+
		"Invalid username or password.", u)
	if herr.Message != wantMsg {
		t.Errorf("Message:\n%s\nwant:\n%s", herr.Message, wantMsg)
	}
}
