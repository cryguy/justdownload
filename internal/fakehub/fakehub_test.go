package fakehub

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	smallData = []byte(`{"model_type": "fake"}`)
	largeData = bytes.Repeat([]byte("0123456789abcdef"), 4096)
)

func newTestHub(t *testing.T) *Hub {
	t.Helper()
	h := New()
	t.Cleanup(h.Close)
	h.AddRepo(Repo{ID: "org/tiny", Files: map[string]File{
		"config.json":         {Data: smallData},
		"model.safetensors":   {Data: largeData, Large: true},
		"sub/dir/weights.bin": {Data: largeData[:1000], Large: true},
	}})
	return h
}

// noRedirect is an http.Client that hands redirects back.
var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func do(t *testing.T, method, url string, header map[string]string) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func cdnLink(t *testing.T, h *Hub, path string) string {
	t.Helper()
	resp := do(t, http.MethodHead, h.URL+"/org/tiny/resolve/main/"+path, nil)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("HEAD %s: %d", path, resp.StatusCode)
	}
	return resp.Header.Get("Location")
}

func TestRangeAndExpiry(t *testing.T) {
	h := newTestHub(t)
	link := cdnLink(t, h, "model.safetensors")
	if !strings.HasPrefix(link, h.CDNURL) {
		t.Fatalf("link %q is not on the CDN", link)
	}
	resp := do(t, http.MethodGet, link, map[string]string{"Range": "bytes=100-199"})
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, largeData[100:200]) {
		t.Fatalf("range: %d, %d bytes", resp.StatusCode, len(body))
	}
	if got, want := resp.Header.Get("Content-Range"), "bytes 100-199/65536"; got != want {
		t.Fatalf("Content-Range %q, want %q", got, want)
	}

	h.ExpireLinks()
	if s := do(t, http.MethodGet, link, nil).StatusCode; s != http.StatusForbidden {
		t.Fatalf("expired link: %d", s)
	}
	fresh := cdnLink(t, h, "model.safetensors")
	if fresh == link {
		t.Fatal("resolve after expiry gave the same link")
	}
	if s := do(t, http.MethodGet, fresh, map[string]string{"Range": "bytes=0-0"}).StatusCode; s != http.StatusPartialContent {
		t.Fatalf("fresh link: %d", s)
	}

	var ranges []string
	for _, r := range h.Requests() {
		if r.Server == "cdn" {
			ranges = append(ranges, r.Range)
		}
	}
	if want := []string{"bytes=100-199", "", "bytes=0-0"}; strings.Join(ranges, "|") != strings.Join(want, "|") {
		t.Fatalf("recorded ranges %q, want %q", ranges, want)
	}
}

func TestFaults(t *testing.T) {
	h := newTestHub(t)
	link := cdnLink(t, h, "model.safetensors")

	h.FailNext(2, http.StatusTooManyRequests, "7")
	for range 2 {
		resp := do(t, http.MethodGet, link, nil)
		if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "7" {
			t.Fatalf("FailNext: %d %q", resp.StatusCode, resp.Header.Get("Retry-After"))
		}
	}
	if s := do(t, http.MethodGet, link, map[string]string{"Range": "bytes=0-9"}).StatusCode; s != http.StatusPartialContent {
		t.Fatalf("after FailNext: %d", s)
	}

	h.IgnoreRange(true)
	if s := do(t, http.MethodGet, link, map[string]string{"Range": "bytes=0-9"}).StatusCode; s != http.StatusOK {
		t.Fatalf("IgnoreRange: %d", s)
	}
	h.IgnoreRange(false)

	h.CutNext(1, 10)
	body, err := io.ReadAll(do(t, http.MethodGet, link, nil).Body)
	if len(body) != 10 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("CutNext: %d bytes, err %v", len(body), err)
	}

	h.CorruptBlob(LFSETag(largeData))
	body, _ = io.ReadAll(do(t, http.MethodGet, link, nil).Body)
	if bytes.Equal(body, largeData) || !bytes.Equal(body[1:], largeData[1:]) {
		t.Fatal("CorruptBlob did not change exactly the first byte")
	}
}

func TestBlockAt(t *testing.T) {
	h := newTestHub(t)
	link := cdnLink(t, h, "model.safetensors")
	b := h.BlockAt(1000)
	resp := do(t, http.MethodGet, link, map[string]string{"Range": "bytes=500-1499"})

	head := make([]byte, 500)
	if _, err := io.ReadFull(resp.Body, head); err != nil || !bytes.Equal(head, largeData[500:1000]) {
		t.Fatalf("bytes before the block: %v", err)
	}
	select {
	case <-b.Reached():
	case <-time.After(10 * time.Second):
		t.Fatal("block never reached")
	}
	b.Release()
	rest, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(rest, largeData[1000:1500]) {
		t.Fatalf("bytes after release: %d, %v", len(rest), err)
	}
}

func TestRefusals(t *testing.T) {
	h := newTestHub(t)
	h.AddRepo(Repo{ID: "org/gated", Gated: true, Token: "hf_good", Files: map[string]File{"a": {Data: smallData}}})
	cases := []struct {
		url, auth, code string
		status          int
	}{
		{"/nobody/nothing/resolve/main/a", "", "", 401},
		{"/nobody/nothing/resolve/main/a", "Bearer hf_x", "RepoNotFound", 404},
		{"/org/gated/resolve/main/a", "", "GatedRepo", 401},
		{"/org/gated/resolve/main/a", "Bearer hf_x", "GatedRepo", 403},
		{"/org/gated/resolve/main/a", "Bearer hf_good", "", 307},
		{"/org/tiny/resolve/nope/config.json", "", "RevisionNotFound", 404},
		{"/org/tiny/resolve/main/nope.json", "", "EntryNotFound", 404},
		{"/api/models/org/tiny/revision/nope", "", "RevisionNotFound", 404},
	}
	for _, c := range cases {
		hdr := map[string]string{}
		if c.auth != "" {
			hdr["Authorization"] = c.auth
		}
		resp := do(t, http.MethodHead, h.URL+c.url, hdr)
		if resp.StatusCode != c.status || resp.Header.Get("X-Error-Code") != c.code {
			t.Errorf("%s (%s): %d %q, want %d %q", c.url, c.auth, resp.StatusCode, resp.Header.Get("X-Error-Code"), c.status, c.code)
		}
	}
}

// TestHFCLIDownload runs the real hf CLI against the fake Hub. It runs only
// when JD_HF_CLI names an hf executable.
func TestHFCLIDownload(t *testing.T) {
	hf := os.Getenv("JD_HF_CLI")
	if hf == "" {
		t.Skip("JD_HF_CLI is not set")
	}
	h := newTestHub(t)
	home := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, hf, "download", "org/tiny", "--format", "human")
	cmd.Env = append(os.Environ(), "HF_ENDPOINT="+h.URL, "HF_HOME="+home, "HF_HUB_DISABLE_UPDATE_CHECK=1",
		"HF_HUB_DISABLE_TELEMETRY=1", "HF_TOKEN=")
	out, err := cmd.CombinedOutput()
	t.Logf("hf download output:\n%s", out)
	if err != nil {
		t.Fatalf("hf download: %v", err)
	}
	blobs := filepath.Join(home, "hub", "models--org--tiny", "blobs")
	for etag, want := range map[string][]byte{
		GitETag(smallData):        smallData,
		LFSETag(largeData):        largeData,
		LFSETag(largeData[:1000]): largeData[:1000],
	} {
		got, err := os.ReadFile(filepath.Join(blobs, etag))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("blob %s: %v, %d bytes", etag, err, len(got))
		}
	}
	for _, r := range h.Requests() {
		t.Logf("%s %s %s range=%q status=%d", r.Server, r.Method, r.Path, r.Range, r.Status)
	}
}
