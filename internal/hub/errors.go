package hub

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Kind names the hf exception an Error stands for.
type Kind string

// Kinds of Error, one per hf exception class that hf download can print.
const (
	KindHTTP             Kind = "HTTP"             // HfHubHTTPError
	KindBadRequest       Kind = "BadRequest"       // BadRequestError
	KindRepoNotFound     Kind = "RepoNotFound"     // RepositoryNotFoundError
	KindGatedRepo        Kind = "GatedRepo"        // GatedRepoError
	KindDisabledRepo     Kind = "DisabledRepo"     // DisabledRepoError
	KindRevisionNotFound Kind = "RevisionNotFound" // RevisionNotFoundError
	KindEntryNotFound    Kind = "EntryNotFound"    // RemoteEntryNotFoundError
	KindEgressLimit      Kind = "EgressLimit"      // EgressLimitError
	KindFileMetadata     Kind = "FileMetadata"     // FileMetadataError: a 2xx/3xx without usable metadata
)

// Error is a refusal or failure answered by the Hub or the CDN, worded like
// hf's hf_raise_for_status.
type Error struct {
	Kind Kind
	// Status is the HTTP status, 0 for KindFileMetadata.
	Status int
	// URL is the URL of the request that failed.
	URL string
	// RepoType ("model", "dataset", "space", "kernel") and RepoID are parsed
	// from URL like hf does; either may be "".
	RepoType, RepoID string
	// Message is hf's str(error).
	Message string
	// ServerMessage is what the server said, from X-Error-Message and the body.
	ServerMessage string
	// RequestID is X-Request-Id, X-Amzn-Trace-Id or X-Amz-Cf-Id.
	RequestID string
	// RetryAfter is how long the server asked to wait, 0 if it did not say.
	RetryAfter time.Duration

	// lookup marks errors from finding a file or repo on the Hub (Resolve,
	// RevisionCommit, ListFiles), which hf download words differently from
	// errors while fetching bytes.
	lookup bool
}

func (e *Error) Error() string { return e.Message }

// CLIMessage returns what hf download prints after "Error: " for this error.
//
// When looking a file or repo up fails for a reason other than a missing or
// gated repo, a missing revision or file, a 401 or an egress limit, hf falls
// back to its cache, finds nothing and prints "Local entry not found. "
// followed by the cause. Errors from CheckResponse, used while fetching bytes,
// are printed as they are.
func (e *Error) CLIMessage() string {
	switch e.Kind {
	case KindRepoNotFound:
		return formatRepoNotFound(e)
	case KindGatedRepo:
		label := e.RepoType
		if label == "" {
			label = "repository"
		}
		if e.RepoID != "" {
			return fmt.Sprintf("Access denied. %s '%s' requires approval.", pyCapitalize(label), e.RepoID)
		}
		return fmt.Sprintf("Access denied. This %s requires approval.", label)
	case KindRevisionNotFound:
		label := e.RepoType
		if label == "" {
			label = "repository"
		}
		if e.RepoID != "" {
			return fmt.Sprintf("Revision not found in %s '%s'.", label, e.RepoID)
		}
		return fmt.Sprintf("Revision not found in %s. Check the revision parameter.", label)
	case KindEntryNotFound:
		label := e.RepoType
		if label == "" {
			label = "repository"
		}
		msg := fmt.Sprintf("File not found in %s.", label)
		if e.RepoID != "" {
			msg = fmt.Sprintf("File not found in %s '%s'.", label, e.RepoID)
		}
		if e.URL != "" {
			msg += "\nURL: " + e.URL
		}
		return msg
	case KindEgressLimit:
		return e.Message
	}
	if !e.lookup || e.Status == http.StatusUnauthorized {
		return e.Message
	}
	return "Local entry not found. " + e.Message
}

func formatRepoNotFound(e *Error) string {
	label := "Repository"
	if e.RepoType != "" {
		label = pyCapitalize(e.RepoType)
	}
	msg := fmt.Sprintf("%s not found.", label)
	if e.RepoID != "" {
		msg = fmt.Sprintf("%s '%s' not found.", label, e.RepoID)
	}
	msg += "\nIf the repo is private, make sure you are authenticated and your token has the required permissions."
	msg += "\nIf the repo does not exist, create it with: "
	if e.RepoID == "" {
		return msg + "hf repos create <repo_id>"
	}
	typeFlag := ""
	if e.RepoType != "" && e.RepoType != "model" {
		typeFlag = " --type " + e.RepoType
	}
	return msg + "hf repos create " + e.RepoID + typeFlag
}

func pyCapitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + strings.ToLower(s[1:])
}

// Temporary reports whether err may go away by retrying, and how long the
// server asked to wait (0 if it did not say). It is true for network errors,
// timeouts, 408, 429 and 5xx; false for every other refusal, a cancelled
// context and certificate errors.
func Temporary(err error) (retry bool, after time.Duration) {
	if err == nil {
		return false, 0
	}
	if herr, ok := errors.AsType[*Error](err); ok {
		s := herr.Status
		if s == http.StatusRequestTimeout || s == http.StatusTooManyRequests || (s >= 500 && s < 600) {
			return true, herr.RetryAfter
		}
		return false, 0
	}
	if errors.Is(err, context.Canceled) {
		return false, 0
	}
	if isCertError(err) {
		return false, 0
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true, 0
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return true, 0
	}
	// net/http's bundled HTTP/2 errors (a reset stream, a GOAWAY) are
	// unexported types, so only their type name identifies them.
	for e := err; e != nil; e = errors.Unwrap(e) {
		if strings.HasPrefix(fmt.Sprintf("%T", e), "http.http2") {
			return true, 0
		}
	}
	return false, 0
}

func isCertError(err error) bool {
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	return false
}

// CheckResponse copies hf_raise_for_status: nil for 1xx, 2xx and 3xx, else an
// *Error worded like hf's. It reads at most 1 MB of the body of a failed
// response and leaves the body open.
func CheckResponse(resp *http.Response) error {
	if e := checkResponse(resp); e != nil {
		return e
	}
	return nil
}

var (
	repoAPIRegex        = regexp.MustCompile(`^https://[^/]+(/api/(models|datasets|spaces|kernels)/(.+)|/(.+)/resolve/(.+))`)
	bucketAPIRegex      = regexp.MustCompile(`^https?://[^/]+/api/buckets/`)
	repoIDFromURL       = regexp.MustCompile(`^https?://[^/]+/api/(models|datasets|spaces|kernels)/([^/?]+)(?:/([^/?]+))?`)
	repoIDFromResolve   = regexp.MustCompile(`^https?://[^/]+/(?:(datasets|spaces|kernels)/)?([^/?]+(?:/[^/?]+)?)/resolve/`)
	jobIDFromURL        = regexp.MustCompile(`^https?://[^/]+/api/(?:scheduled-jobs|jobs)/[^/]+/([^/?]+)`)
	ratelimitRegex      = regexp.MustCompile(`"(\w+)"\s*;\s*r\s*=\s*(\d+)\s*;\s*t\s*=\s*(\d+)`)
	ratelimitPolicyRe   = regexp.MustCompile(`q\s*=\s*(\d+).*?w\s*=\s*(\d+)`)
	repoTypesFromPlural = map[string]string{"models": "model", "datasets": "dataset", "spaces": "space", "kernels": "kernel"}
	repoURLSubpaths     = map[string]bool{"resolve": true, "tree": true, "blob": true, "raw": true, "refs": true, "commit": true, "discussions": true, "settings": true, "revision": true}
)

func parseRepoFromURL(u string) (repoType, repoID string) {
	if m := repoIDFromResolve.FindStringSubmatch(u); m != nil {
		plural := m[1]
		if plural == "" {
			plural = "models"
		}
		return repoTypesFromPlural[plural], m[2]
	}
	m := repoIDFromURL.FindStringSubmatch(u)
	if m == nil {
		return "", ""
	}
	if m[3] != "" && !repoURLSubpaths[m[3]] {
		return repoTypesFromPlural[m[1]], m[2] + "/" + m[3]
	}
	return repoTypesFromPlural[m[1]], m[2]
}

func checkResponse(resp *http.Response) *Error {
	if resp.StatusCode < 400 {
		return nil
	}
	status := resp.StatusCode
	code := resp.Header.Get("X-Error-Code")
	errMsg, hasErrMsg := headerLookup(resp.Header, "X-Error-Message")
	reqURL := resp.Request.URL.String()
	repoType, repoID := parseRepoFromURL(reqURL)
	head := fmt.Sprintf("%d Client Error.\n\n", status)

	e := &Error{Kind: KindHTTP, Status: status, URL: reqURL}
	var custom string
	switch {
	case code == "RevisionNotFound":
		e.Kind, e.RepoType, e.RepoID = KindRevisionNotFound, repoType, repoID
		custom = head + fmt.Sprintf("Revision Not Found for url: %s.", reqURL)
	case code == "EntryNotFound":
		e.Kind, e.RepoType, e.RepoID = KindEntryNotFound, repoType, repoID
		custom = head + fmt.Sprintf("Entry Not Found for url: %s.", reqURL)
	case code == "GatedRepo":
		e.Kind, e.RepoType, e.RepoID = KindGatedRepo, repoType, repoID
		custom = head + fmt.Sprintf("Cannot access gated repo for url %s.", reqURL)
	case code == "EgressLimitReached":
		e.Kind = KindEgressLimit
		custom = head + fmt.Sprintf("Egress limit reached for url: %s.", reqURL)
	case errMsg == "Access to this resource is disabled.":
		e.Kind = KindDisabledRepo
		custom = head + fmt.Sprintf("Cannot access repository for url %s.\nAccess to this resource is disabled.", reqURL)
	case code == "RepoNotFound" && bucketAPIRegex.MatchString(reqURL):
		custom = head + fmt.Sprintf("Bucket Not Found for url: %s.", reqURL) +
			"\nPlease make sure you specified the correct bucket id (namespace/name)." +
			"\nIf the bucket is private, make sure you are authenticated and your token has the required permissions."
	case status == 404 && jobIDFromURL.MatchString(reqURL):
		custom = head + fmt.Sprintf("Job Not Found for url: %s.", reqURL) +
			"\nPlease make sure you specified the correct job ID and namespace."
	case code == "RepoNotFound" ||
		(status == 401 && errMsg != "Invalid credentials in Authorization header" && repoAPIRegex.MatchString(reqURL)):
		e.Kind, e.RepoType, e.RepoID = KindRepoNotFound, repoType, repoID
		custom = head + fmt.Sprintf("Repository Not Found for url: %s.", reqURL) +
			"\nPlease make sure you specified the correct `repo_id` and `repo_type`." +
			"\nIf you are trying to access a private or gated repo, make sure you are authenticated and your token has the required permissions." +
			"\nFor more details, see https://huggingface.co/docs/huggingface_hub/authentication"
	case status == 400:
		e.Kind = KindBadRequest
		custom = "\n\nBad request:"
	case status == 403:
		shown := errMsg
		if !hasErrMsg {
			shown = "None"
		}
		custom = fmt.Sprintf("\n\n%d Forbidden: %s.", status, shown) +
			fmt.Sprintf("\nCannot access content at: %s.", reqURL) +
			"\nMake sure your token has the correct permissions."
	case status == 429:
		custom = format429(resp.Header, reqURL)
	case status == 416:
		rng, ok := headerLookup(resp.Request.Header, "Range")
		if !ok {
			rng = "None"
		}
		cr, ok := headerLookup(resp.Header, "Content-Range")
		if !ok {
			cr = "None"
		}
		custom = fmt.Sprintf("%s. Requested range: %s. Content-Range: %s.", httpxStatusMessage(resp, reqURL), rng, cr)
	default:
		custom = httpxStatusMessage(resp, reqURL)
	}
	e.RetryAfter = retryAfter(resp)
	finishError(e, custom, resp)
	return e
}

// httpxStatusMessage is httpx2's HTTPStatusError text.
func httpxStatusMessage(resp *http.Response, reqURL string) string {
	kind := "Invalid status code"
	switch resp.StatusCode / 100 {
	case 1:
		kind = "Informational response"
	case 3:
		kind = "Redirect response"
	case 4:
		kind = "Client error"
	case 5:
		kind = "Server error"
	}
	reason := strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode))
	reason = strings.TrimPrefix(reason, " ")
	return fmt.Sprintf("%s '%d %s' for url '%s'\nFor more information check: https://developer.mozilla.org/en-US/docs/Web/HTTP/Status/%d",
		kind, resp.StatusCode, reason, reqURL, resp.StatusCode)
}

type rateLimit struct {
	resource         string
	remaining, reset int
	limit, window    int
	hasLimit         bool
}

func parseRateLimit(h http.Header) (rateLimit, bool) {
	m := ratelimitRegex.FindStringSubmatch(h.Get("RateLimit"))
	if m == nil {
		return rateLimit{}, false
	}
	rl := rateLimit{resource: m[1]}
	rl.remaining, _ = strconv.Atoi(m[2])
	rl.reset, _ = strconv.Atoi(m[3])
	if p := ratelimitPolicyRe.FindStringSubmatch(h.Get("RateLimit-Policy")); p != nil {
		rl.limit, _ = strconv.Atoi(p[1])
		rl.window, _ = strconv.Atoi(p[2])
		rl.hasLimit = true
	}
	return rl, true
}

func format429(h http.Header, reqURL string) string {
	rl, ok := parseRateLimit(h)
	if !ok || rl.remaining != 0 {
		return fmt.Sprintf("\n\n429 Too Many Requests for url: %s.", reqURL)
	}
	msg := fmt.Sprintf("\n\n429 Too Many Requests: you have reached your '%s' rate limit.", rl.resource)
	msg += fmt.Sprintf("\nRetry after %d seconds", rl.reset)
	if rl.hasLimit {
		msg += fmt.Sprintf(" (%d/%d requests remaining in current %ds window).", rl.remaining, rl.limit, rl.window)
	} else {
		msg += "."
	}
	return msg + fmt.Sprintf("\nUrl: %s.", reqURL)
}

// retryAfter reads the wait hf honours on a 429 (the RateLimit header when
// nothing remains), else Retry-After as seconds or as an HTTP date. A date is
// measured from the response's Date header, or from now without one.
func retryAfter(resp *http.Response) time.Duration {
	if resp.StatusCode == http.StatusTooManyRequests {
		if rl, ok := parseRateLimit(resp.Header); ok && rl.remaining == 0 {
			return time.Duration(rl.reset) * time.Second
		}
	}
	v := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseUint(v, 10, 31); err == nil {
		return time.Duration(secs) * time.Second
	}
	at, err := http.ParseTime(v)
	if err != nil {
		return 0
	}
	now := time.Now()
	if d, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		now = d
	}
	if wait := at.Sub(now); wait > 0 {
		return wait
	}
	return 0
}

const maxErrorBody = 1 << 20

// finishError copies hf's _format: it appends the server's own words and the
// request id to the custom message.
func finishError(e *Error, custom string, resp *http.Response) {
	var server []string
	if v, ok := headerLookup(resp.Header, "X-Error-Message"); ok {
		server = append(server, v)
	}
	var body []byte
	if resp.Body != nil {
		body, _ = io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	}
	server = append(server, bodyErrors(body, resp.Header.Get("Content-Type"))...)

	seen := map[string]bool{}
	var kept []string
	for _, s := range server {
		s = strings.TrimFunc(s, isPySpace)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		kept = append(kept, s)
	}
	serverMsg := strings.Join(kept, "\n")

	final := custom
	if serverMsg != "" && !strings.Contains(strings.ToLower(custom), strings.ToLower(serverMsg)) {
		if strings.Contains(custom, "\n\n") {
			final += "\n" + serverMsg
		} else {
			final += "\n\n" + serverMsg
		}
	}

	for _, h := range []struct{ name, label string }{
		{"X-Request-Id", "Request ID"},
		{"X-Amzn-Trace-Id", "Amzn Trace ID"},
		{"X-Amz-Cf-Id", "Amz CF ID"},
	} {
		v := resp.Header.Get(h.name)
		if v == "" {
			continue
		}
		e.RequestID = v
		if !strings.Contains(strings.ToLower(final), strings.ToLower(v)) {
			note := fmt.Sprintf(" (%s: %s)", h.label, v)
			if i := strings.Index(final, "\n"); i >= 0 {
				final = final[:i] + note + final[i:]
			} else {
				final += note
			}
		}
		break
	}

	e.Message = strings.TrimFunc(final, isPySpace)
	e.ServerMessage = serverMsg
}

// bodyErrors reads the server's error out of a body: the "error",
// "error_description" and "errors" fields of a JSON object, or the whole body
// when it is neither JSON nor HTML.
func bodyErrors(body []byte, contentType string) []string {
	var data any
	if err := json.Unmarshal(body, &data); err != nil {
		if len(body) > 0 && !strings.Contains(strings.ToLower(contentType), "html") {
			return []string{string(body)}
		}
		return nil
	}
	obj, ok := data.(map[string]any)
	if !ok {
		return nil
	}
	var out []string
	errVal, hasErr := obj["error"]
	desc, hasDesc := obj["error_description"]
	hasErr = hasErr && errVal != nil
	hasDesc = hasDesc && desc != nil
	switch {
	case hasErr:
		if list, ok := errVal.([]any); ok {
			for _, item := range list {
				out = append(out, pyStr(item))
			}
		} else if hasDesc {
			out = append(out, pyStr(errVal)+": "+pyStr(desc))
		} else {
			out = append(out, pyStr(errVal))
		}
	case hasDesc:
		out = append(out, pyStr(desc))
	}
	if list, ok := obj["errors"].([]any); ok {
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				if msg, ok := m["message"]; ok {
					out = append(out, pyStr(msg))
				}
			}
		}
	}
	return out
}

func pyStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return "None"
	case bool:
		if t {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}

// headerLookup tells an absent header from an empty one.
func headerLookup(h http.Header, name string) (string, bool) {
	vs, ok := h[http.CanonicalHeaderKey(name)]
	if !ok || len(vs) == 0 {
		return "", false
	}
	return vs[0], true
}
