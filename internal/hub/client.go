package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Client asks the Hub about repos and files.
type Client struct {
	// Endpoint is the Hub, such as Env.Endpoint.
	Endpoint string
	// Token is sent as "Authorization: Bearer" to Hub hosts; "" sends none.
	Token string
	// UserAgent is sent with every request.
	UserAgent string
	// HTTP sends the requests; nil means http.DefaultClient. Resolve follows
	// redirects itself, whatever its CheckRedirect says.
	HTTP *http.Client
}

// FileMeta is what the Hub says about one file at one revision.
type FileMeta struct {
	// Commit is the commit the revision points at (X-Repo-Commit).
	Commit string
	// ETag names the blob: a git sha1, or the sha256 of a large file.
	ETag string
	// Size is the file size in bytes, -1 if the Hub did not say.
	Size int64
	// Location is the absolute URL that serves the bytes.
	Location string
	// XetHash is the file's Xet hash, "" if it has none.
	XetHash string
}

// Entry is one file in a repo listing.
type Entry struct {
	Path string
	// Size is the file size; for a large file, the size of its content.
	Size int64
	// BlobID is the git object id of the file (for a large file, of its
	// pointer).
	BlobID string
	// ETag is LFSSHA256 for a large file, else BlobID: the blob's name in the
	// cache.
	ETag string
	// LFS is true for a large file; LFSSHA256 and LFSSize are set only then.
	LFS       bool
	LFSSHA256 string
	LFSSize   int64
	// XetHash is "" when the file has none.
	XetHash string
}

const maxRedirects = 20

var commitHashRegex = regexp.MustCompile(`^[0-9a-f]{40}$`)

var safePathComponent = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// IsSafePathComponent copies hf's check that an etag or commit from the server
// cannot leave its folder.
func IsSafePathComponent(s string) bool { return safePathComponent.MatchString(s) }

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// noRedirects is c.HTTP with redirects handed back to the caller.
func (c *Client) noRedirects() *http.Client {
	hc := *c.httpClient()
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &hc
}

// repoPath is the repo id with its type's URL prefix, as hf_hub_url builds it.
func repoPath(repoType, repoID string) string {
	switch repoType {
	case "dataset":
		return "datasets/" + repoID
	case "space":
		return "spaces/" + repoID
	case "kernel":
		return "kernels/" + repoID
	}
	return repoID
}

// apiType is the plural used in /api paths.
func apiType(repoType string) string {
	if repoType == "" {
		repoType = "model"
	}
	return repoType + "s"
}

func validRepoType(repoType string) error {
	switch repoType {
	case "", "model", "dataset", "space", "kernel":
		return nil
	}
	return fmt.Errorf("Invalid repo type")
}

// FileURL is hf_hub_url: the resolve URL of a file at a revision ("" means
// main).
func (c *Client) FileURL(repoType, repoID, revision, path string) string {
	if revision == "" {
		revision = "main"
	}
	return strings.TrimRight(c.Endpoint, "/") + "/" + repoPath(repoType, repoID) +
		"/resolve/" + pyQuote(revision, "") + "/" + pyQuote(path, "/")
}

// Resolve does hf's HEAD on a file's resolve URL. It follows redirects that
// stay on the Hub and stops at the first one that carries the file's metadata
// or leaves for another host, such as the CDN. It sends no Accept header: hf's
// "application/vnd.xet-fileinfo+json" makes the Hub answer Xet files with a
// 200 and no CDN link, and we download over plain HTTP.
func (c *Client) Resolve(ctx context.Context, repoType, repoID, revision, path string) (FileMeta, error) {
	if err := validRepoType(repoType); err != nil {
		return FileMeta{}, err
	}
	fileURL := c.FileURL(repoType, repoID, revision, path)
	hc := c.noRedirects()
	cur := fileURL
	for range maxRedirects {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, cur, nil)
		if err != nil {
			return FileMeta{}, err
		}
		req.Header = c.Header(cur)
		req.Header.Set("Accept-Encoding", "identity")
		resp, err := hc.Do(req)
		if err != nil {
			return FileMeta{}, err
		}
		herr := checkResponse(resp)
		drain(resp)
		if herr != nil {
			herr.lookup = true
			return FileMeta{}, herr
		}
		loc, hasLoc := headerLookup(resp.Header, "Location")
		if !isRedirect(resp.StatusCode) || !hasLoc {
			return fileMeta(fileURL, resp)
		}
		if hasHeader(resp.Header, "X-Linked-Etag") {
			return fileMeta(fileURL, resp)
		}
		target, err := resp.Request.URL.Parse(loc)
		if err != nil {
			return FileMeta{}, err
		}
		if !c.isHubOrigin(target, resp.Request.URL) {
			return fileMeta(fileURL, resp)
		}
		cur = target.String()
	}
	return FileMeta{}, fmt.Errorf("Exceeded %d redirects while resolving '%s'.", maxRedirects, cur)
}

func isRedirect(status int) bool {
	switch status {
	case 301, 302, 303, 307, 308:
		return true
	}
	return false
}

func hasHeader(h http.Header, name string) bool {
	_, ok := headerLookup(h, name)
	return ok
}

// fileMeta reads and checks a HEAD answer like get_hf_file_metadata and
// _get_metadata_or_catch_error.
func fileMeta(fileURL string, resp *http.Response) (FileMeta, error) {
	commit, hasCommit := headerLookup(resp.Header, "X-Repo-Commit")
	if !hasCommit {
		return FileMeta{}, metadataError(fileURL, fmt.Sprintf("Response from %s is missing the 'X-Repo-Commit' header, so it"+
			" does not seem to be served by a Hugging Face Hub endpoint. If HF_ENDPOINT is set, check that it"+
			" points to a Hub-compatible endpoint. Otherwise, check your firewall and proxy settings and make"+
			" sure your SSL certificates are updated.", fileURL))
	}
	if !IsSafePathComponent(commit) {
		return FileMeta{}, metadataError(fileURL, fmt.Sprintf("Invalid commit hash returned by the server: '%s'.", commit))
	}

	rawETag := resp.Header.Get("X-Linked-Etag")
	hasETag := rawETag != ""
	if !hasETag {
		rawETag, hasETag = headerLookup(resp.Header, "ETag")
	}
	if !hasETag {
		return FileMeta{}, metadataError(fileURL,
			"Distant resource does not have an ETag, we won't be able to reliably ensure reproducibility.")
	}
	etag := NormalizeETag(rawETag)
	if !IsSafePathComponent(etag) {
		return FileMeta{}, metadataError(fileURL, fmt.Sprintf("Invalid ETag returned by the server: '%s'.", etag))
	}

	size := int64(-1)
	sizeText := resp.Header.Get("X-Linked-Size")
	if sizeText == "" && resp.StatusCode/100 != 3 {
		sizeText = resp.Header.Get("Content-Length")
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(sizeText), 10, 64); err == nil {
		size = n
	}

	loc := resp.Request.URL
	if l := resp.Header.Get("Location"); l != "" {
		parsed, err := resp.Request.URL.Parse(l)
		if err != nil {
			return FileMeta{}, err
		}
		loc = parsed
	}
	return FileMeta{
		Commit:   commit,
		ETag:     etag,
		Size:     size,
		Location: loc.String(),
		XetHash:  resp.Header.Get("X-Xet-Hash"),
	}, nil
}

func metadataError(fileURL, msg string) *Error {
	repoType, repoID := parseRepoFromURL(fileURL)
	return &Error{Kind: KindFileMetadata, URL: fileURL, RepoType: repoType, RepoID: repoID, Message: msg, lookup: true}
}

// NormalizeETag copies hf's _normalize_etag: it strips leading 'W' and '/'
// characters, then quotes at both ends.
func NormalizeETag(etag string) string {
	return strings.Trim(strings.TrimLeft(etag, "W/"), `"`)
}

var defaultPorts = map[string]string{"http": "80", "https": "443"}

func origin(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = defaultPorts[u.Scheme]
	}
	if port == "" {
		port = "0"
	}
	return u.Scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

// hubOrigins are the origins hf sends the token to: huggingface.co, its
// staging host, hf.co and the configured endpoint.
func (c *Client) hubOrigins() map[string]bool {
	out := map[string]bool{}
	for _, raw := range []string{DefaultEndpoint, stagingEndpoint, c.Endpoint, "https://hf.co"} {
		if u, err := url.Parse(raw); err == nil {
			out[origin(u)] = true
		}
	}
	return out
}

// isHubOrigin copies _is_same_or_hub_host: target is on from's origin or on a
// Hub origin.
func (c *Client) isHubOrigin(target, from *url.URL) bool {
	o := origin(target)
	return o == origin(from) || c.hubOrigins()[o]
}

// Header returns the headers for a request to rawURL: the user agent, hf's
// download counter, and the token only when rawURL is on a Hub origin, never
// on the CDN.
func (c *Client) Header(rawURL string) http.Header {
	h := http.Header{}
	if c.UserAgent != "" {
		h.Set("User-Agent", c.UserAgent)
	}
	h.Set("X-HF-Download-Counter", "1")
	if c.Token == "" {
		return h
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return h
	}
	if c.hubOrigins()[origin(u)] {
		h.Set("Authorization", "Bearer "+c.Token)
	}
	return h
}

// RevisionURL is the repo_info URL RevisionCommit asks.
func (c *Client) RevisionURL(repoType, repoID, revision string) string {
	return strings.TrimRight(c.Endpoint, "/") + "/api/" + apiType(repoType) + "/" + repoID + "/revision/" + pyQuote(revision, "")
}

// TreeURL is the first page ListFiles asks for.
func (c *Client) TreeURL(repoType, repoID, commit string) string {
	return strings.TrimRight(c.Endpoint, "/") + "/api/" + apiType(repoType) + "/" + repoID + "/tree/" +
		pyQuote(commit, "") + "?recursive=true&expand=false"
}

// RevisionCommit returns the commit a branch, tag or commit points at, from
// GET /api/{type}s/{repo}/revision/{revision} like hf's repo_info. A 40-hex
// commit is returned as it is, without asking, as snapshot_download does.
func (c *Client) RevisionCommit(ctx context.Context, repoType, repoID, revision string) (string, error) {
	if err := validRepoType(repoType); err != nil {
		return "", err
	}
	if revision == "" {
		revision = "main"
	}
	if commitHashRegex.MatchString(revision) {
		return revision, nil
	}
	u := c.RevisionURL(repoType, repoID, revision)
	resp, err := c.get(ctx, u)
	if err != nil {
		return "", err
	}
	defer drain(resp)
	var info struct {
		SHA *string `json:"sha"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return "", fmt.Errorf("reading %s: %w", u, err)
	}
	if info.SHA == nil {
		return "", fmt.Errorf("Repo info returned from server must have a revision sha.")
	}
	if !IsSafePathComponent(*info.SHA) {
		return "", metadataError(u, fmt.Sprintf("Invalid commit hash returned by the server: '%s'.", *info.SHA))
	}
	return *info.SHA, nil
}

// ListFiles lists every file of a repo at a commit like hf's
// list_repo_tree(recursive=True), following the Link rel="next" pages.
func (c *Client) ListFiles(ctx context.Context, repoType, repoID, commit string) ([]Entry, error) {
	if err := validRepoType(repoType); err != nil {
		return nil, err
	}
	if commit == "" {
		commit = "main"
	}
	next := c.TreeURL(repoType, repoID, commit)
	var out []Entry
	for next != "" {
		resp, err := c.get(ctx, next)
		if err != nil {
			return nil, err
		}
		page, err := decodeTreePage(resp.Body)
		link := resp.Header.Get("Link")
		base := resp.Request.URL
		drain(resp)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", next, err)
		}
		out = append(out, page...)
		next = ""
		if n := nextLink(link); n != "" {
			nu, err := base.Parse(n)
			if err != nil {
				return nil, err
			}
			next = nu.String()
		}
	}
	return out, nil
}

type treeItem struct {
	Type    string `json:"type"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	OID     string `json:"oid"`
	XetHash string `json:"xetHash"`
	LFS     *struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	} `json:"lfs"`
}

func decodeTreePage(r io.Reader) ([]Entry, error) {
	var items []treeItem
	if err := json.NewDecoder(r).Decode(&items); err != nil {
		return nil, err
	}
	var out []Entry
	for _, it := range items {
		if it.Type != "file" {
			continue
		}
		e := Entry{Path: it.Path, Size: it.Size, BlobID: it.OID, ETag: it.OID, XetHash: it.XetHash}
		if it.LFS != nil {
			e.LFS, e.LFSSHA256, e.LFSSize, e.ETag = true, it.LFS.OID, it.LFS.Size, it.LFS.OID
		}
		out = append(out, e)
	}
	return out, nil
}

// nextLink copies httpx's Link parsing and returns the rel="next" URL.
func nextLink(header string) string {
	header = strings.Trim(header, ` '"`)
	if header == "" {
		return ""
	}
	next := ""
	for _, val := range linkSplit.Split(header, -1) {
		target, params, _ := strings.Cut(val, ";")
		link := map[string]string{"url": strings.Trim(target, `<> '"`)}
		for _, p := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(p, "=")
			if !ok || strings.Contains(v, "=") {
				continue
			}
			link[strings.Trim(k, ` '"`)] = strings.Trim(v, ` '"`)
		}
		if link["rel"] == "next" {
			next = link["url"]
		}
	}
	return next
}

var linkSplit = regexp.MustCompile(`, *<`)

// get sends a GET to the Hub and checks the answer like hf.
func (c *Client) get(ctx context.Context, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header = c.Header(u)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	if herr := checkResponse(resp); herr != nil {
		drain(resp)
		herr.lookup = true
		return nil, herr
	}
	return resp, nil
}

// drain reads what is left of a small body so the connection can be reused.
func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

// pyQuote copies urllib.parse.quote: every byte but letters, digits, "_.-~"
// and the bytes in safe is percent-encoded with upper-case hex.
func pyQuote(s, safe string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' ||
			strings.IndexByte("_.-~", ch) >= 0 || strings.IndexByte(safe, ch) >= 0 {
			b.WriteByte(ch)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[ch>>4])
		b.WriteByte(hex[ch&15])
	}
	return b.String()
}
