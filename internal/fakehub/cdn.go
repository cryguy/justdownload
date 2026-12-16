package fakehub

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// signedLink returns a CDN link for a blob, signed for the current link
// generation.
func (h *Hub) signedLink(etag string) string {
	h.mu.Lock()
	gen := h.gen
	h.mu.Unlock()
	return fmt.Sprintf("%s/blobs/%s?Expires=%d&Signature=%s", h.CDNURL, etag, gen, linkSignature(etag, gen))
}

func linkSignature(etag string, gen int) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "fakehub:%s:%d", etag, gen))
	return hex.EncodeToString(sum[:8])
}

// ExpireLinks makes every CDN link issued so far answer 403, as the real CDN
// does once a link's hour is up. A new resolve gives a working link.
func (h *Hub) ExpireLinks() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gen++
	h.minGen = h.gen
}

// IgnoreRange makes the CDN answer every GET with 200 and the whole file.
func (h *Hub) IgnoreRange(on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ignoreRange = on
}

// FailNext makes the next n CDN requests answer status, with a Retry-After
// header when retryAfter is not "".
func (h *Hub) FailNext(n, status int, retryAfter string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failN, h.failStatus, h.failRetry = n, status, retryAfter
}

// CutNext makes the next n CDN GETs drop the connection after sending after
// bytes of body.
func (h *Hub) CutNext(n int, after int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cutN, h.cutAfter = n, after
}

// CorruptBlob makes the CDN serve the large file with this etag with its
// first byte changed.
func (h *Hub) CorruptBlob(etag string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.corrupt[etag] = true
}

// Block holds one CDN response at a file offset.
type Block struct {
	offset  int64
	reached chan struct{}
	release chan struct{}
	once    sync.Once
}

// BlockAt makes the next CDN GET whose bytes include offset send everything
// before offset, then wait until Release is called or the request ends.
func (h *Hub) BlockAt(offset int64) *Block {
	b := &Block{offset: offset, reached: make(chan struct{}), release: make(chan struct{})}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.blocks = append(h.blocks, b)
	return b
}

// Reached is closed once a response is held at the block's offset.
func (b *Block) Reached() <-chan struct{} { return b.reached }

// Release lets the held response go on.
func (b *Block) Release() { b.once.Do(func() { close(b.release) }) }

// takeBlock removes and returns the first block inside [start, end).
func (h *Hub) takeBlock(start, end int64) *Block {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, b := range h.blocks {
		if b.offset >= start && b.offset < end {
			h.blocks = append(h.blocks[:i], h.blocks[i+1:]...)
			return b
		}
	}
	return nil
}

func (h *Hub) serveCDN(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Request-Id", "fakecdn-request")
	etag, ok := strings.CutPrefix(r.URL.Path, "/blobs/")
	h.mu.Lock()
	data, known := h.blobs[etag]
	corrupt := h.corrupt[etag]
	minGen, ignoreRange := h.minGen, h.ignoreRange
	fail, failStatus, failRetry := h.failN > 0, h.failStatus, h.failRetry
	if fail {
		h.failN--
	}
	cut, cutAfter := false, int64(0)
	if !fail && r.Method == http.MethodGet && h.cutN > 0 {
		h.cutN--
		cut, cutAfter = true, h.cutAfter
	}
	h.mu.Unlock()

	if !ok || !known {
		http.NotFound(w, r)
		return
	}
	gen, err := strconv.Atoi(r.URL.Query().Get("Expires"))
	if err != nil || r.URL.Query().Get("Signature") != linkSignature(etag, gen) || gen < minGen {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("Auth failed: credentials expired"))
		return
	}
	if fail {
		if failRetry != "" {
			w.Header().Set("Retry-After", failRetry)
		}
		w.WriteHeader(failStatus)
		return
	}
	if corrupt {
		data = append([]byte(nil), data...)
		if len(data) > 0 {
			data[0] ^= 0xff
		}
	}

	size := int64(len(data))
	hd := w.Header()
	hd.Set("Content-Type", "application/octet-stream")
	hd.Set("Accept-Ranges", "bytes")
	hd.Set("ETag", `"`+etag+`"`)
	start, end, ranged := int64(0), size, false
	if rh := r.Header.Get("Range"); rh != "" && !ignoreRange {
		s, e, ok := parseRange(rh, size)
		if !ok {
			hd.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		start, end, ranged = s, e, true
	}
	hd.Set("Content-Length", strconv.FormatInt(end-start, 10))
	status := http.StatusOK
	if ranged {
		hd.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, size))
		status = http.StatusPartialContent
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}

	stop := end
	if cut {
		stop = min(end, start+cutAfter)
	}
	block := h.takeBlock(start, stop)
	if block != nil {
		_, _ = w.Write(data[start:block.offset])
		http.NewResponseController(w).Flush()
		close(block.reached)
		select {
		case <-block.release:
		case <-r.Context().Done():
			return
		}
		start = block.offset
	}
	_, _ = w.Write(data[start:stop])
	if cut {
		http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}
}

// parseRange reads one "bytes=a-b", "bytes=a-" or "bytes=-n" range and
// returns it as [start, end).
func parseRange(h string, size int64) (start, end int64, ok bool) {
	spec, found := strings.CutPrefix(h, "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	first, last, found := strings.Cut(strings.TrimSpace(spec), "-")
	if !found {
		return 0, 0, false
	}
	if first == "" {
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		return max(size-n, 0), size, true
	}
	s, err := strconv.ParseInt(first, 10, 64)
	if err != nil || s < 0 || s >= size {
		return 0, 0, false
	}
	if last == "" {
		return s, size, true
	}
	e, err := strconv.ParseInt(last, 10, 64)
	if err != nil || e < s {
		return 0, 0, false
	}
	return s, min(e+1, size), true
}
