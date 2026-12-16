package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cryguy/justdownload/internal/fakehub"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadEnv(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		windows bool
		want    Env
	}{
		{"defaults windows", nil, true, Env{
			Endpoint: "https://huggingface.co", Home: `C:\Users\u\.cache\huggingface`,
			HubCache: `C:\Users\u\.cache\huggingface\hub`, TokenPath: `C:\Users\u\.cache\huggingface\token`,
		}},
		{"defaults posix", nil, false, Env{
			Endpoint: "https://huggingface.co", Home: "/home/u/.cache/huggingface",
			HubCache: "/home/u/.cache/huggingface/hub", TokenPath: "/home/u/.cache/huggingface/token",
		}},
		{"xdg and endpoint slashes", map[string]string{"XDG_CACHE_HOME": "/xdg", "HF_ENDPOINT": "http://mirror:8080//"}, false, Env{
			Endpoint: "http://mirror:8080", Home: "/xdg/huggingface", HubCache: "/xdg/huggingface/hub", TokenPath: "/xdg/huggingface/token",
		}},
		{"home with tilde and var, legacy cache", map[string]string{"HF_HOME": "~/hf/$SUB", "SUB": "x", "HUGGINGFACE_HUB_CACHE": "$SUB/legacy"}, false, Env{
			Endpoint: DefaultEndpoint, Home: "/home/u/hf/x", HubCache: "x/legacy", TokenPath: "/home/u/hf/x/token",
		}},
		{"new cache wins over legacy, home trailing slash", map[string]string{"HF_HOME": "/h/", "HF_HUB_CACHE": "/new", "HUGGINGFACE_HUB_CACHE": "/old", "HF_TOKEN_PATH": "~/tok"}, false, Env{
			Endpoint: DefaultEndpoint, Home: "/h/", HubCache: "/new", TokenPath: "/home/u/tok",
		}},
		{"windows percent vars, quotes kept, unknown kept", map[string]string{"HF_HOME": `%DRIVE%\hf\'%DRIVE%'\%NOPE%\$$`, "DRIVE": "D:"}, true, Env{
			Endpoint: DefaultEndpoint, Home: `D:\hf\'%DRIVE%'\%NOPE%\$`, HubCache: `D:\hf\'%DRIVE%'\%NOPE%\$\hub`, TokenPath: `D:\hf\'%DRIVE%'\%NOPE%\$\token`,
		}},
		{"flags", map[string]string{"HF_HUB_OFFLINE": "yes", "HF_HUB_DISABLE_SYMLINKS": "On", "HF_HUB_DISABLE_SYMLINKS_WARNING": "1",
			"HF_HUB_DISABLE_PROGRESS_BARS": "0", "HF_HUB_DISABLE_IMPLICIT_TOKEN": "TRUE"}, false, Env{
			Endpoint: DefaultEndpoint, Home: "/home/u/.cache/huggingface", HubCache: "/home/u/.cache/huggingface/hub", TokenPath: "/home/u/.cache/huggingface/token",
			Offline: true, DisableSymlinks: true, DisableSymlinksWarning: true, DisableProgressBars: False, DisableImplicitToken: true,
		}},
		{"HF_HUB_OFFLINE=0 hides TRANSFORMERS_OFFLINE", map[string]string{"HF_HUB_OFFLINE": "0", "TRANSFORMERS_OFFLINE": "1", "HF_HUB_DISABLE_PROGRESS_BARS": "true"}, false, Env{
			Endpoint: DefaultEndpoint, Home: "/home/u/.cache/huggingface", HubCache: "/home/u/.cache/huggingface/hub", TokenPath: "/home/u/.cache/huggingface/token",
			DisableProgressBars: True,
		}},
		{"TRANSFORMERS_OFFLINE alone", map[string]string{"TRANSFORMERS_OFFLINE": "1"}, false, Env{
			Endpoint: DefaultEndpoint, Home: "/home/u/.cache/huggingface", HubCache: "/home/u/.cache/huggingface/hub", TokenPath: "/home/u/.cache/huggingface/token",
			Offline: true,
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := "/home/u"
			if c.windows {
				home = `C:\Users\u`
			}
			if got := loadEnv(envOf(c.env), home, c.windows); got != c.want {
				t.Errorf("got  %+v\nwant %+v", got, c.want)
			}
		})
	}
}

func TestToken(t *testing.T) {
	file := func(content string, err error) func(string) ([]byte, error) {
		return func(p string) ([]byte, error) {
			if p != "/t" {
				return nil, fmt.Errorf("read %s", p)
			}
			return []byte(content), err
		}
	}
	e := Env{TokenPath: "/t"}
	cases := []struct {
		name string
		env  map[string]string
		read func(string) ([]byte, error)
		e    Env
		want string
	}{
		{"HF_TOKEN first", map[string]string{"HF_TOKEN": " hf_a\r\n", "HUGGING_FACE_HUB_TOKEN": "hf_b"}, file("hf_c", nil), e, "hf_a"},
		{"legacy env", map[string]string{"HUGGING_FACE_HUB_TOKEN": "hf_b"}, file("hf_c", nil), e, "hf_b"},
		{"blank env falls to file", map[string]string{"HF_TOKEN": " \n "}, file("\x1f hf_c\n", nil), e, "hf_c"},
		{"newline inside is removed", nil, file("hf_\nc", nil), e, "hf_c"},
		{"missing file", nil, file("", os.ErrNotExist), e, ""},
		{"implicit token disabled", map[string]string{"HF_TOKEN": "hf_a"}, file("hf_c", nil), Env{TokenPath: "/t", DisableImplicitToken: true}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.e.Token(envOf(c.env), c.read); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestFileURL(t *testing.T) {
	c := &Client{Endpoint: "https://hub.example/"}
	cases := []struct{ typ, repo, rev, path, want string }{
		{"", "gpt2", "", "config.json", "https://hub.example/gpt2/resolve/main/config.json"},
		{"model", "org/m", "refs/pr/1", "a b/c#d?.bin", "https://hub.example/org/m/resolve/refs%2Fpr%2F1/a%20b/c%23d%3F.bin"},
		{"dataset", "org/d", "v1.0", "data/ü.txt", "https://hub.example/datasets/org/d/resolve/v1.0/data/%C3%BC.txt"},
		{"space", "org/s", "main", "app.py", "https://hub.example/spaces/org/s/resolve/main/app.py"},
		{"kernel", "org/k", "main", "build/x~_-.so", "https://hub.example/kernels/org/k/resolve/main/build/x~_-.so"},
	}
	for _, tc := range cases {
		if got := c.FileURL(tc.typ, tc.repo, tc.rev, tc.path); got != tc.want {
			t.Errorf("FileURL(%q, %q, %q, %q) = %q, want %q", tc.typ, tc.repo, tc.rev, tc.path, got, tc.want)
		}
	}
}

func TestNormalizeETag(t *testing.T) {
	for in, want := range map[string]string{
		`"abc"`: "abc", `W/"abc"`: "abc", `abc`: "abc", `WW/"x"`: "x", `"W/x"`: "W/x", `""`: "",
	} {
		if got := NormalizeETag(in); got != want {
			t.Errorf("NormalizeETag(%q) = %q, want %q", in, got, want)
		}
	}
}

func newHub(t *testing.T) *fakehub.Hub {
	t.Helper()
	h := fakehub.New()
	t.Cleanup(h.Close)
	return h
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestResolveSmallAndLarge(t *testing.T) {
	h := newHub(t)
	small, large := []byte("{}"), []byte(strings.Repeat("x", 5000))
	h.AddRepo(fakehub.Repo{ID: "org/m", Refs: []string{"v1"}, Files: map[string]fakehub.File{
		"config.json":            {Data: small},
		"nested/model.bin":       {Data: large, Large: true, XetHash: "aa11"},
		"dir with space/file.md": {Data: small},
	}})
	commit := h.CommitOf("model", "org/m")
	c := &Client{Endpoint: h.URL, UserAgent: "jd/test"}

	got, err := c.Resolve(ctx(t), "", "org/m", "v1", "config.json")
	if err != nil {
		t.Fatal(err)
	}
	want := FileMeta{Commit: commit, ETag: fakehub.GitETag(small), Size: 2,
		Location: h.URL + "/api/resolve-cache/models/org/m/" + commit + "/config.json?etag=%22" + fakehub.GitETag(small) + "%22"}
	if got != want {
		t.Errorf("small:\n got  %+v\n want %+v", got, want)
	}

	got, err = c.Resolve(ctx(t), "model", "org/m", "", "nested/model.bin")
	if err != nil {
		t.Fatal(err)
	}
	if got.ETag != fakehub.LFSETag(large) || got.Size != 5000 || got.XetHash != "aa11" || !strings.HasPrefix(got.Location, h.CDNURL+"/blobs/") {
		t.Errorf("large: %+v", got)
	}

	if _, err := c.Resolve(ctx(t), "model", "org/m", "", "dir with space/file.md"); err != nil {
		t.Errorf("path with a space: %v", err)
	}
	for _, r := range h.Requests() {
		if r.Server == "cdn" || r.Method != http.MethodHead {
			t.Errorf("Resolve sent %s %s to %s", r.Method, r.Path, r.Server)
		}
	}
}

// scripted serves fixed answers by path, recording the request headers.
type scripted struct {
	answers map[string]func(w http.ResponseWriter, r *http.Request)
	seen    []*http.Request
}

func (s *scripted) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.seen = append(s.seen, r)
	if a, ok := s.answers[r.URL.Path]; ok {
		a(w, r)
		return
	}
	http.NotFound(w, r)
}

func redirect(to string, status int, hdr map[string]string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		for k, v := range hdr {
			w.Header().Set(k, v)
		}
		w.Header().Set("Location", to)
		w.WriteHeader(status)
	}
}

func TestResolveRedirects(t *testing.T) {
	const commit = "0123456789abcdef0123456789abcdef01234567"
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	s := &scripted{}
	srv := httptest.NewServer(s)
	defer srv.Close()
	s.answers = map[string]func(http.ResponseWriter, *http.Request){
		// A renamed repo: same host, followed, token kept.
		"/old/m/resolve/main/f": redirect("/new/m/resolve/main/f", 301, nil),
		// The final hop leaves for another host: not followed; size from X-Linked-Size only.
		"/new/m/resolve/main/f": redirect(other.URL+"/blob?sig=1", 302, map[string]string{
			"X-Repo-Commit": commit, "ETag": `W/"etagvalue"`, "Content-Length": "99",
		}),
		"/no/etag/resolve/main/f": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Repo-Commit", commit)
		},
		"/bad/etag/resolve/main/f": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Repo-Commit", commit)
			w.Header().Set("ETag", `"../x"`)
		},
		"/no/commit/resolve/main/f": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("ETag", `"e"`)
		},
		"/bad/commit/resolve/main/f": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Repo-Commit", "a/b")
			w.Header().Set("ETag", `"e"`)
		},
		"/loop/m/resolve/main/f": redirect("/loop/m/resolve/main/f", 307, nil),
	}
	c := &Client{Endpoint: srv.URL, Token: "hf_secret", UserAgent: "jd/test"}

	got, err := c.Resolve(ctx(t), "", "old/m", "", "f")
	if err != nil {
		t.Fatal(err)
	}
	want := FileMeta{Commit: commit, ETag: "etagvalue", Size: -1, Location: other.URL + "/blob?sig=1"}
	if got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	for _, r := range s.seen {
		if r.Header.Get("Authorization") != "Bearer hf_secret" || r.Header.Get("Accept-Encoding") != "identity" ||
			r.Header.Get("User-Agent") != "jd/test" || r.Header.Get("Accept") != "" {
			t.Errorf("%s sent headers %v", r.URL.Path, r.Header)
		}
	}

	metaErrs := map[string]string{
		"no/etag":    "Local entry not found. Distant resource does not have an ETag, we won't be able to reliably ensure reproducibility.",
		"bad/etag":   "Local entry not found. Invalid ETag returned by the server: '../x'.",
		"bad/commit": "Local entry not found. Invalid commit hash returned by the server: 'a/b'.",
		"no/commit": "Local entry not found. Response from " + srv.URL + "/no/commit/resolve/main/f is missing the 'X-Repo-Commit' header, so it" +
			" does not seem to be served by a Hugging Face Hub endpoint. If HF_ENDPOINT is set, check that it" +
			" points to a Hub-compatible endpoint. Otherwise, check your firewall and proxy settings and make" +
			" sure your SSL certificates are updated.",
	}
	for repo, wantMsg := range metaErrs {
		_, err := c.Resolve(ctx(t), "", repo, "", "f")
		herr, ok := errors.AsType[*Error](err)
		if !ok || herr.Kind != KindFileMetadata || herr.CLIMessage() != wantMsg {
			t.Errorf("%s: %v", repo, err)
		}
	}

	if _, err := c.Resolve(ctx(t), "", "loop/m", "", "f"); err == nil || !strings.Contains(err.Error(), "Exceeded 20 redirects") {
		t.Errorf("loop: %v", err)
	}
	if _, err := c.Resolve(ctx(t), "kernelz", "x/y", "", "f"); err == nil {
		t.Error("an unknown repo type was accepted")
	}
}

func TestHeader(t *testing.T) {
	c := &Client{Endpoint: "http://127.0.0.1:8080", Token: "hf_t", UserAgent: "jd/1"}
	cases := map[string]bool{
		"https://huggingface.co/a/resolve/main/f":      true,
		"https://HF.co/x":                              true,
		"https://hub-ci.huggingface.co/x":              true,
		"http://127.0.0.1:8080/api/resolve-cache/x":    true,
		"http://huggingface.co/x":                      false, // origin includes the scheme
		"https://huggingface.co:8443/x":                false,
		"http://127.0.0.1:9090/blobs/x":                false,
		"https://us.aws.cdn.hf.co/xet-bridge-us/a?b=c": false,
		"https://cas-bridge.xethub.hf.co/x":            false,
	}
	for u, wantAuth := range cases {
		h := c.Header(u)
		if got := h.Get("Authorization") == "Bearer hf_t"; got != wantAuth {
			t.Errorf("%s: auth sent = %v, want %v", u, got, wantAuth)
		}
		if h.Get("User-Agent") != "jd/1" || h.Get("X-HF-Download-Counter") != "1" {
			t.Errorf("%s: headers %v", u, h)
		}
	}
	if (&Client{Endpoint: "https://huggingface.co"}).Header("https://huggingface.co/x").Get("Authorization") != "" {
		t.Error("sent an Authorization header without a token")
	}
}

func TestRevisionCommitAndListFiles(t *testing.T) {
	h := newHub(t)
	files := map[string]fakehub.File{}
	for i := range 7 {
		files[fmt.Sprintf("d%d/f%d.txt", i%2, i)] = fakehub.File{Data: fmt.Appendf(nil, "file %d", i)}
	}
	big := []byte(strings.Repeat("L", 300))
	files["weights.bin"] = fakehub.File{Data: big, Large: true, XetHash: "beef"}
	h.AddRepo(fakehub.Repo{Type: "dataset", ID: "org/d", Refs: []string{"refs/pr/1"}, Files: files})
	h.SetTreePageSize(3)
	c := &Client{Endpoint: h.URL}
	commit := h.CommitOf("dataset", "org/d")

	got, err := c.RevisionCommit(ctx(t), "dataset", "org/d", "refs/pr/1")
	if err != nil || got != commit {
		t.Fatalf("RevisionCommit: %q, %v", got, err)
	}
	if got, _ := c.RevisionCommit(ctx(t), "dataset", "org/d", commit); got != commit {
		t.Fatalf("RevisionCommit(commit) = %q", got)
	}

	entries, err := c.ListFiles(ctx(t), "dataset", "org/d", commit)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 8 {
		t.Fatalf("got %d entries, want 8: %+v", len(entries), entries)
	}
	byPath := map[string]Entry{}
	for _, e := range entries {
		byPath[e.Path] = e
	}
	w := byPath["weights.bin"]
	if !w.LFS || w.LFSSHA256 != fakehub.LFSETag(big) || w.ETag != w.LFSSHA256 || w.LFSSize != 300 || w.Size != 300 ||
		w.XetHash != "beef" || w.BlobID == "" || w.BlobID == w.ETag {
		t.Errorf("large entry: %+v", w)
	}
	s := byPath["d1/f1.txt"]
	if s.LFS || s.ETag != fakehub.GitETag([]byte("file 1")) || s.BlobID != s.ETag || s.Size != 6 || s.LFSSHA256 != "" {
		t.Errorf("small entry: %+v", s)
	}

	var pages []string
	for _, r := range h.Requests() {
		if strings.Contains(r.Path, "/tree/") {
			pages = append(pages, r.Path)
		}
	}
	// 2 directories + 8 files = 10 entries, 3 per page.
	if len(pages) != 4 {
		t.Errorf("fetched %d tree pages, want 4", len(pages))
	}
	if _, err := c.ListFiles(ctx(t), "dataset", "org/d", "nope"); err == nil {
		t.Error("ListFiles on a missing revision did not fail")
	}
}

func TestNextLink(t *testing.T) {
	cases := map[string]string{
		`<https://h/api/x?cursor=a%3D>; rel="next"`:            "https://h/api/x?cursor=a%3D",
		`<https://h/a>; rel="prev", <https://h/b>; rel="next"`: "https://h/b",
		`<https://h/a>; rel="prev"`:                            "",
		``:                                                     "",
		`<https://h/xet>; rel="xet-auth", <https://cas/r>; rel="xet-recon"`: "",
	}
	for in, want := range cases {
		if got := nextLink(in); got != want {
			t.Errorf("nextLink(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestHFFormat compares with hf 2.7.0's hf_raise_for_status run on the same
// responses (see the report for the script).
func TestHFFormat(t *testing.T) {
	cases := []struct {
		name, method, url, status string
		header                    http.Header
		body, reqRange            string
		kind                      Kind
		want                      string
	}{
		{"400 json errors", "GET", "https://huggingface.co/api/models/a/b/tree/main", "400 Bad Request",
			http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"rid-1"}},
			`{"error": ["bad one", "bad two"], "errors": [{"message": "third"}]}`, "", KindBadRequest,
			"(Request ID: rid-1)\n\nBad request:\nbad one\nbad two\nthird"},
		{"403 plain body", "GET", "https://cdn.example/blobs/x", "403 Forbidden",
			http.Header{"Content-Type": {"text/plain"}}, "Auth failed: credentials expired", "", KindHTTP,
			"403 Forbidden: None.\nCannot access content at: https://cdn.example/blobs/x.\nMake sure your token has the correct permissions.\nAuth failed: credentials expired"},
		{"429 rate limit", "GET", "https://huggingface.co/api/models/a/b/revision/main", "429 Too Many Requests",
			http.Header{"Ratelimit": {`"api";r=0;t=55`}, "Ratelimit-Policy": {`"fixed window";"api";q=500;w=300`}, "X-Request-Id": {"rid-2"}},
			"", "", KindHTTP,
			"(Request ID: rid-2)\n\n429 Too Many Requests: you have reached your 'api' rate limit.\nRetry after 55 seconds (0/500 requests remaining in current 300s window).\nUrl: https://huggingface.co/api/models/a/b/revision/main."},
		{"416", "GET", "https://cdn.example/blobs/x", "416 Range Not Satisfiable",
			http.Header{"Content-Range": {"bytes */100"}}, "", "bytes=200-", KindHTTP,
			"Client error '416 Range Not Satisfiable' for url 'https://cdn.example/blobs/x'\nFor more information check: https://developer.mozilla.org/en-US/docs/Web/HTTP/Status/416. Requested range: bytes=200-. Content-Range: bytes */100."},
		{"oauth error", "GET", "https://huggingface.co/api/models/a/b/revision/main", "502 Bad Gateway",
			http.Header{"Content-Type": {"application/json"}, "X-Error-Message": {"upstream"}},
			`{"error": "invalid_grant", "error_description": "my description"}`, "", KindHTTP,
			"Server error '502 Bad Gateway' for url 'https://huggingface.co/api/models/a/b/revision/main'\nFor more information check: https://developer.mozilla.org/en-US/docs/Web/HTTP/Status/502\n\nupstream\ninvalid_grant: my description"},
		{"disabled", "GET", "https://huggingface.co/api/datasets/laion/laion-art/revision/main", "403 Forbidden",
			http.Header{"X-Error-Message": {"Access to this resource is disabled."}, "X-Amz-Cf-Id": {"cf-9"}}, "", "", KindDisabledRepo,
			"403 Client Error. (Amz CF ID: cf-9)\n\nCannot access repository for url https://huggingface.co/api/datasets/laion/laion-art/revision/main.\nAccess to this resource is disabled."},
		{"html body ignored", "GET", "https://huggingface.co/api/models/gpt2/revision/main", "503 Service Unavailable",
			http.Header{"Content-Type": {"text/html"}}, "<html>down</html>", "", KindHTTP,
			"Server error '503 Service Unavailable' for url 'https://huggingface.co/api/models/gpt2/revision/main'\nFor more information check: https://developer.mozilla.org/en-US/docs/Web/HTTP/Status/503"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req, _ := http.NewRequest(c.method, c.url, nil)
			if c.reqRange != "" {
				req.Header.Set("Range", c.reqRange)
			}
			code := 0
			fmt.Sscanf(c.status, "%d", &code)
			resp := &http.Response{StatusCode: code, Status: c.status, Header: c.header, Request: req,
				Body: io.NopCloser(strings.NewReader(c.body))}
			herr, ok := errors.AsType[*Error](CheckResponse(resp))
			if !ok {
				t.Fatal("no error")
			}
			if herr.Kind != c.kind || herr.Message != c.want || herr.CLIMessage() != c.want {
				t.Errorf("kind %s, message:\n%s\nwant %s:\n%s", herr.Kind, herr.Message, c.kind, c.want)
			}
		})
	}
}

func TestParseRepoFromURL(t *testing.T) {
	cases := map[string][2]string{
		"https://h/gpt2/resolve/main/x":                    {"model", "gpt2"},
		"https://h/org/m/resolve/main/a/b":                 {"model", "org/m"},
		"http://h/datasets/org/d/resolve/main/x":           {"dataset", "org/d"},
		"https://h/kernels/org/k/resolve/main/x":           {"kernel", "org/k"},
		"https://h/api/models/gpt2/revision/main":          {"model", "gpt2"},
		"https://h/api/spaces/org/s/tree/abc":              {"space", "org/s"},
		"https://h/api/resolve-cache/models/org/m/abc/f":   {"", ""},
		"https://us.aws.cdn.hf.co/xet-bridge-us/abc?x=y":   {"", ""},
		"https://h/api/datasets/org/d/revision/refs%2Fpr1": {"dataset", "org/d"},
	}
	for u, want := range cases {
		typ, id := parseRepoFromURL(u)
		if typ != want[0] || id != want[1] {
			t.Errorf("parseRepoFromURL(%q) = %q, %q; want %q, %q", u, typ, id, want[0], want[1])
		}
	}
}

func TestTemporary(t *testing.T) {
	date := "Wed, 16 Dec 2026 10:00:00 GMT"
	mk := func(status int, h http.Header) error {
		req, _ := http.NewRequest("GET", "https://cdn.example/x", nil)
		if h == nil {
			h = http.Header{}
		}
		return CheckResponse(&http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)),
			Header: h, Request: req, Body: http.NoBody})
	}
	cases := []struct {
		name  string
		err   error
		retry bool
		after time.Duration
	}{
		{"nil", nil, false, 0},
		{"429 seconds", mk(429, http.Header{"Retry-After": {"7"}}), true, 7 * time.Second},
		{"429 ratelimit beats Retry-After", mk(429, http.Header{"Ratelimit": {`"api";r=0;t=55`}, "Retry-After": {"7"}}), true, 55 * time.Second},
		{"503 http date from Date", mk(503, http.Header{"Retry-After": {"Wed, 16 Dec 2026 10:00:30 GMT"}, "Date": {date}}), true, 30 * time.Second},
		{"503 date in the past", mk(503, http.Header{"Retry-After": {"Wed, 16 Dec 2026 09:00:00 GMT"}, "Date": {date}}), true, 0},
		{"500 bad Retry-After", mk(500, http.Header{"Retry-After": {"soon"}}), true, 0},
		{"408", mk(408, nil), true, 0},
		{"404", mk(404, nil), false, 0},
		{"403 expired link", mk(403, nil), false, 0},
		{"401", mk(401, nil), false, 0},
		{"canceled", fmt.Errorf("get: %w", context.Canceled), false, 0},
		{"deadline", &url.Error{Op: "Get", URL: "u", Err: context.DeadlineExceeded}, true, 0},
		{"unexpected EOF", fmt.Errorf("read: %w", io.ErrUnexpectedEOF), true, 0},
		{"connection refused", &url.Error{Op: "Get", URL: "u", Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}, true, 0},
		{"plain error", errors.New("disk full"), false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			retry, after := Temporary(c.err)
			if retry != c.retry || after != c.after {
				t.Errorf("Temporary = %v, %v; want %v, %v", retry, after, c.retry, c.after)
			}
		})
	}
}
