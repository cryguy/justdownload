// Package fakehub is a fake Hugging Face Hub and CDN for tests. The Hub answers
// resolve, revision and tree requests in the shapes huggingface.co uses; large
// files redirect to a separate CDN host that serves byte ranges and can be told
// to fail in set ways.
package fakehub

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Repo is a repo on the fake Hub, at one commit.
type Repo struct {
	// Type is "model" (or ""), "dataset", "space" or "kernel".
	Type string
	// ID is "org/name" or "name".
	ID string
	// Commit is a 40-hex commit; "" derives one from Type and ID.
	Commit string
	// Refs are branch or tag names that point at Commit; "main" always does.
	Refs []string
	// Files maps paths to contents.
	Files map[string]File
	// Gated refuses every request without "Authorization: Bearer <Token>".
	Gated bool
	// Token opens a gated repo.
	Token string
}

// File is a file in a Repo.
type File struct {
	Data []byte
	// Large files are served like LFS files: the Hub redirects to the CDN.
	Large bool
	// XetHash, if set, is sent as X-Xet-Hash and in the tree listing.
	XetHash string
}

// Request is one request either server received.
type Request struct {
	// Server is "hub" or "cdn".
	Server string
	Method string
	// Path is the URL path, without the query.
	Path string
	// Range is the Range header, "" if none.
	Range string
	// Authorization is the Authorization header, "" if none.
	Authorization string
	Status        int
}

// Hub is a running fake Hub with its CDN.
type Hub struct {
	// URL is the Hub's endpoint, for HF_ENDPOINT or hub.Client.Endpoint.
	URL string
	// CDNURL is the CDN's base URL, on another port.
	CDNURL string

	hub, cdn *httptest.Server

	mu            sync.Mutex
	repos         map[string]*repoState
	blobs         map[string][]byte
	corrupt       map[string]bool
	treePageSize  int
	gen           int
	minGen        int
	ignoreRange   bool
	failN         int
	failStatus    int
	failRetry     string
	hubFailN      int
	hubFailStatus int
	hubFailRetry  string
	cutN          int
	cutAfter      int64
	blocks        []*Block
	requests      []Request
}

type repoState struct {
	Repo
	refs map[string]bool
}

// New starts a fake Hub and CDN. Close stops both.
func New() *Hub {
	h := &Hub{
		repos:        map[string]*repoState{},
		blobs:        map[string][]byte{},
		corrupt:      map[string]bool{},
		treePageSize: 1000,
	}
	h.hub = httptest.NewServer(h.recorder("hub", http.HandlerFunc(h.serveHub)))
	h.cdn = httptest.NewServer(h.recorder("cdn", http.HandlerFunc(h.serveCDN)))
	h.URL = h.hub.URL
	h.CDNURL = h.cdn.URL
	return h
}

// Close stops both servers.
func (h *Hub) Close() {
	h.hub.Close()
	h.cdn.Close()
}

// AddRepo adds r, replacing a repo of the same type and id.
func (h *Hub) AddRepo(r Repo) {
	if r.Type == "" {
		r.Type = "model"
	}
	if r.Commit == "" {
		sum := sha1.Sum([]byte(r.Type + "/" + r.ID))
		r.Commit = hex.EncodeToString(sum[:])
	}
	st := &repoState{Repo: r, refs: map[string]bool{"main": true}}
	for _, ref := range r.Refs {
		st.refs[ref] = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.repos[r.Type+"/"+r.ID] = st
	for _, f := range r.Files {
		if f.Large {
			h.blobs[LFSETag(f.Data)] = f.Data
		}
	}
}

// CommitOf returns the commit of a repo added with AddRepo.
func (h *Hub) CommitOf(repoType, repoID string) string {
	if repoType == "" {
		repoType = "model"
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if st := h.repos[repoType+"/"+repoID]; st != nil {
		return st.Commit
	}
	return ""
}

// SetTreePageSize sets how many entries a tree page holds (default 1000).
func (h *Hub) SetTreePageSize(n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.treePageSize = n
}

// Requests returns every request received so far, in arrival order.
func (h *Hub) Requests() []Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Request(nil), h.requests...)
}

// LFSETag is the etag of a large file: its sha256 in hex.
func LFSETag(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// GitETag is the etag of a small file: its git blob sha1 in hex.
func GitETag(data []byte) string {
	s := sha1.New()
	fmt.Fprintf(s, "blob %d\x00", len(data))
	s.Write(data)
	return hex.EncodeToString(s.Sum(nil))
}

func lfsPointer(data []byte) []byte {
	return fmt.Appendf(nil, "version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", LFSETag(data), len(data))
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (h *Hub) recorder(server string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w}
		defer func() {
			h.mu.Lock()
			h.requests = append(h.requests, Request{
				Server: server, Method: r.Method, Path: r.URL.Path, Range: r.Header.Get("Range"),
				Authorization: r.Header.Get("Authorization"), Status: rec.status,
			})
			h.mu.Unlock()
		}()
		next.ServeHTTP(rec, r)
	})
}

var typePrefixes = map[string]string{"datasets": "dataset", "spaces": "space", "kernels": "kernel"}

// segments splits an escaped path into unescaped segments, so that a
// revision quoted with "%2F" stays one segment.
func segments(r *http.Request) []string {
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	for i, p := range parts {
		if u, err := url.PathUnescape(p); err == nil {
			parts[i] = u
		}
	}
	return parts
}

// FailHubNext makes the next n Hub requests answer status, with a
// Retry-After header when retryAfter is not "".
func (h *Hub) FailHubNext(n, status int, retryAfter string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hubFailN, h.hubFailStatus, h.hubFailRetry = n, status, retryAfter
}

func (h *Hub) serveHub(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Request-Id", "fakehub-request")
	h.mu.Lock()
	fail, status, retry := h.hubFailN > 0, h.hubFailStatus, h.hubFailRetry
	if fail {
		h.hubFailN--
	}
	h.mu.Unlock()
	if fail {
		if retry != "" {
			w.Header().Set("Retry-After", retry)
		}
		w.WriteHeader(status)
		return
	}
	segs := segments(r)
	if len(segs) >= 2 && segs[0] == "api" && segs[1] == "resolve-cache" {
		h.serveResolveCache(w, r, segs[2:])
		return
	}
	if len(segs) >= 3 && segs[0] == "api" {
		h.serveAPI(w, r, segs[1:])
		return
	}
	repoType := "model"
	if t, ok := typePrefixes[segs[0]]; ok {
		repoType, segs = t, segs[1:]
	}
	for i, s := range segs {
		if s == "resolve" && i > 0 && i+2 < len(segs) {
			h.serveResolve(w, r, repoType, strings.Join(segs[:i], "/"), segs[i+1], strings.Join(segs[i+2:], "/"))
			return
		}
	}
	http.NotFound(w, r)
}

// refusal is how the Hub turns a request away.
func refuse(w http.ResponseWriter, r *http.Request, status int, code, msg string, api bool) {
	if code != "" {
		w.Header().Set("X-Error-Code", code)
	}
	w.Header().Set("X-Error-Message", msg)
	body := msg
	if api {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		b, _ := json.Marshal(map[string]string{"error": msg})
		body = string(b)
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(body))
	}
}

// lookup finds a repo and checks access and revision, answering the refusal
// itself when there is one.
func (h *Hub) lookup(w http.ResponseWriter, r *http.Request, repoType, repoID, rev string, api bool) (*repoState, bool) {
	h.mu.Lock()
	st := h.repos[repoType+"/"+repoID]
	h.mu.Unlock()
	auth := r.Header.Get("Authorization")
	if st == nil {
		if auth == "" {
			refuse(w, r, http.StatusUnauthorized, "", "Invalid username or password.", api)
			return nil, false
		}
		refuse(w, r, http.StatusNotFound, "RepoNotFound", "Repository not found", api)
		return nil, false
	}
	if st.Gated && auth != "Bearer "+st.Token {
		if auth == "" {
			refuse(w, r, http.StatusUnauthorized, "GatedRepo", fmt.Sprintf(
				"Access to %s %s is restricted. You must have access to it and be authenticated to access it. Please log in.",
				repoType, repoID), api)
			return nil, false
		}
		refuse(w, r, http.StatusForbidden, "GatedRepo", fmt.Sprintf(
			"Access to %s %s is restricted and you are not in the authorized list. Visit https://huggingface.co/%s to ask for access.",
			repoType, repoID, repoID), api)
		return nil, false
	}
	if rev != st.Commit && !st.refs[rev] {
		refuse(w, r, http.StatusNotFound, "RevisionNotFound", "Invalid rev id: "+rev, api)
		return nil, false
	}
	return st, true
}

func (h *Hub) serveResolve(w http.ResponseWriter, r *http.Request, repoType, repoID, rev, path string) {
	st, ok := h.lookup(w, r, repoType, repoID, rev, false)
	if !ok {
		return
	}
	f, ok := st.Files[path]
	if !ok {
		w.Header().Set("X-Repo-Commit", st.Commit)
		refuse(w, r, http.StatusNotFound, "EntryNotFound", "Entry not found", false)
		return
	}
	hd := w.Header()
	hd.Set("X-Repo-Commit", st.Commit)
	hd.Set("Accept-Ranges", "bytes")
	hd.Set("X-Linked-Size", strconv.Itoa(len(f.Data)))
	if f.XetHash != "" {
		hd.Set("X-Xet-Hash", f.XetHash)
	}
	var loc string
	status := http.StatusTemporaryRedirect
	if f.Large {
		etag := LFSETag(f.Data)
		hd.Set("X-Linked-Etag", `"`+etag+`"`)
		loc = h.signedLink(etag)
		status = http.StatusFound
	} else {
		etag := GitETag(f.Data)
		hd.Set("X-Linked-Etag", `"`+etag+`"`)
		loc = "/api/resolve-cache/" + repoType + "s/" + repoID + "/" + st.Commit + "/" + escapePath(path) +
			"?etag=" + url.QueryEscape(`"`+etag+`"`)
	}
	body := "Found. Redirecting to " + loc
	hd.Set("Location", loc)
	hd.Set("Content-Type", "text/plain; charset=utf-8")
	hd.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(body))
	}
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

// serveResolveCache serves a small file at /api/resolve-cache/{type}s/{repo}/{commit}/{path}.
func (h *Hub) serveResolveCache(w http.ResponseWriter, r *http.Request, segs []string) {
	if len(segs) < 4 {
		http.NotFound(w, r)
		return
	}
	repoType := strings.TrimSuffix(segs[0], "s")
	for i := 2; i < len(segs)-1; i++ {
		h.mu.Lock()
		st := h.repos[repoType+"/"+strings.Join(segs[1:i], "/")]
		h.mu.Unlock()
		if st == nil || st.Commit != segs[i] {
			continue
		}
		f, ok := st.Files[strings.Join(segs[i+1:], "/")]
		if !ok || f.Large {
			break
		}
		w.Header().Set("ETag", `"`+GitETag(f.Data)+`"`)
		w.Header().Set("X-Repo-Commit", st.Commit)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(f.Data)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(f.Data)
		}
		return
	}
	http.NotFound(w, r)
}

// serveAPI serves /api/{type}s/{repo}/revision/{rev} and /api/{type}s/{repo}/tree/{rev}.
func (h *Hub) serveAPI(w http.ResponseWriter, r *http.Request, segs []string) {
	repoType, ok := map[string]string{"models": "model", "datasets": "dataset", "spaces": "space", "kernels": "kernel"}[segs[0]]
	if !ok {
		http.NotFound(w, r)
		return
	}
	segs = segs[1:]
	for i, s := range segs {
		if (s != "revision" && s != "tree") || i == 0 || i+1 >= len(segs) {
			continue
		}
		repoID, rev := strings.Join(segs[:i], "/"), segs[i+1]
		st, ok := h.lookup(w, r, repoType, repoID, rev, true)
		if !ok {
			return
		}
		if s == "revision" {
			h.serveRevision(w, st)
			return
		}
		h.serveTree(w, r, st)
		return
	}
	http.NotFound(w, r)
}

func (h *Hub) serveRevision(w http.ResponseWriter, st *repoState) {
	siblings := []map[string]string{}
	for _, p := range sortedPaths(st.Files) {
		siblings = append(siblings, map[string]string{"rfilename": p})
	}
	writeJSON(w, map[string]any{
		"_id": st.Commit[:24], "id": st.ID, "private": false, "gated": st.Gated,
		"sha": st.Commit, "siblings": siblings, "tags": []string{},
	})
}

func sortedPaths(files map[string]File) []string {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

func (h *Hub) serveTree(w http.ResponseWriter, r *http.Request, st *repoState) {
	recursive := r.URL.Query().Get("recursive") == "true"
	var entries []map[string]any
	dirs := map[string]bool{}
	for _, p := range sortedPaths(st.Files) {
		parts := strings.Split(p, "/")
		for i := 1; i < len(parts); i++ {
			dir := strings.Join(parts[:i], "/")
			if dirs[dir] || (!recursive && i > 1) {
				continue
			}
			dirs[dir] = true
			entries = append(entries, map[string]any{"type": "directory", "oid": GitETag([]byte(dir)), "size": 0, "path": dir})
		}
		if !recursive && len(parts) > 1 {
			continue
		}
		f := st.Files[p]
		e := map[string]any{"type": "file", "size": len(f.Data), "path": p}
		if f.Large {
			ptr := lfsPointer(f.Data)
			e["oid"] = GitETag(ptr)
			e["lfs"] = map[string]any{"oid": LFSETag(f.Data), "size": len(f.Data), "pointerSize": len(ptr)}
		} else {
			e["oid"] = GitETag(f.Data)
		}
		if f.XetHash != "" {
			e["xetHash"] = f.XetHash
		}
		entries = append(entries, e)
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i]["path"].(string) < entries[j]["path"].(string) })

	h.mu.Lock()
	size := h.treePageSize
	h.mu.Unlock()
	start, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	start = min(max(start, 0), len(entries))
	end := min(start+size, len(entries))
	if end < len(entries) {
		q := r.URL.Query()
		q.Set("limit", strconv.Itoa(size))
		q.Set("cursor", strconv.Itoa(end))
		next := h.URL + r.URL.Path + "?" + q.Encode()
		w.Header().Set("Link", "<"+next+`>; rel="next"`)
	}
	page := entries[start:end]
	if page == nil {
		page = []map[string]any{}
	}
	writeJSON(w, page)
}

func writeJSON(w http.ResponseWriter, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	_, _ = w.Write(b)
}
