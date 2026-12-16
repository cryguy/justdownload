package main

import (
	"net/url"
	"regexp"
	"strings"
)

// filterFiles keeps the paths hf's filter_repo_objects keeps: case-sensitive
// fnmatch, where "*" crosses "/", backslashes count as "/", and a pattern
// ending in "/" matches everything under it.
func filterFiles(paths []string, allow, ignore []string) []string {
	compile := func(patterns []string) []*regexp.Regexp {
		if patterns == nil {
			return nil
		}
		res := make([]*regexp.Regexp, len(patterns))
		for i, p := range patterns {
			p = strings.ReplaceAll(p, `\`, "/")
			if strings.HasSuffix(p, "/") {
				p += "*"
			}
			res[i] = fnmatchRegexp(p)
		}
		return res
	}
	allowRe, ignoreRe := compile(allow), compile(ignore)
	var kept []string
	for _, path := range paths {
		norm := strings.ReplaceAll(path, `\`, "/")
		if allow != nil && !anyMatch(allowRe, norm) {
			continue
		}
		if ignore != nil && anyMatch(ignoreRe, norm) {
			continue
		}
		kept = append(kept, path)
	}
	return kept
}

func anyMatch(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// fnmatchRegexp translates a pattern as Python's fnmatch.translate does.
func fnmatchRegexp(pat string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString(`(?s)\A`)
	runes := []rune(pat)
	for i := 0; i < len(runes); {
		c := runes[i]
		i++
		switch c {
		case '*':
			for i < len(runes) && runes[i] == '*' {
				i++
			}
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		case '[':
			j := i
			if j < len(runes) && runes[j] == '!' {
				j++
			}
			if j < len(runes) && runes[j] == ']' {
				j++
			}
			for j < len(runes) && runes[j] != ']' {
				j++
			}
			if j >= len(runes) {
				b.WriteString(`\[`)
				continue
			}
			class := runes[i:j]
			i = j + 1
			b.WriteString(bracketClass(class))
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString(`\z`)
	return regexp.MustCompile(b.String())
}

// bracketClass renders the inside of a [...] group. An empty or reversed
// range matches nothing, as in Python.
func bracketClass(class []rune) string {
	negate := len(class) > 0 && class[0] == '!'
	if negate {
		class = class[1:]
	}
	var b strings.Builder
	valid := false
	for k := 0; k < len(class); k++ {
		lo := class[k]
		if k+2 < len(class) && class[k+1] == '-' {
			hi := class[k+2]
			k += 2
			if lo > hi {
				continue
			}
			b.WriteString(regexp.QuoteMeta(string(lo)) + "-" + regexp.QuoteMeta(string(hi)))
			valid = true
			continue
		}
		b.WriteString(regexp.QuoteMeta(string(lo)))
		valid = true
	}
	if !valid {
		if negate {
			return "."
		}
		return `[^\x00-\x{10FFFF}]`
	}
	if negate {
		return "[^" + b.String() + "]"
	}
	return "[" + b.String() + "]"
}

// hfURI is a parsed hf:// link.
type hfURI struct {
	repoType string
	repoID   string
	revision *string
	path     string
	bucket   bool
}

var uriTypePrefixes = map[string]string{
	"models": "model", "datasets": "dataset", "spaces": "space", "kernels": "kernel", "buckets": "bucket",
}

var specialRef = regexp.MustCompile(`^refs/(?:convert/[\w.-]+|pr/\d+)`)

// uriError is hf's HfUriError, printed as "Invalid HF URI: <uri>. <msg>".
type uriError struct{ uri, msg string }

func (e *uriError) Error() string { return "Invalid HF URI: " + e.uri + ". " + e.msg }

// parseHFURI parses "hf://[<TYPE>/]<ID>[@<REVISION>][/<PATH>]" as
// parse_hf_uri does for the hf:// form.
func parseHFURI(raw string) (*hfURI, error) {
	body := strings.TrimPrefix(raw, "hf://")
	if body == "" {
		return nil, &uriError{raw, "Empty body after 'hf://'."}
	}
	typ, location, err := splitURIType(body, raw)
	if err != nil {
		return nil, err
	}
	location = strings.Trim(location, "/")
	if typ == "bucket" {
		return &hfURI{repoType: typ, bucket: true}, nil
	}
	if location == "" {
		return nil, &uriError{raw, "Missing repository id."}
	}
	at := strings.Index(location, "@")
	if at == -1 || strings.Count(location[:at], "/") > 1 {
		parts := strings.SplitN(location, "/", 3)
		if len(parts) < 2 {
			return nil, &uriError{raw, "Repository id must be 'namespace/name', got '" + location + "'. "}
		}
		u := &hfURI{repoType: typ, repoID: parts[0] + "/" + parts[1]}
		if len(parts) > 2 {
			u.path = parts[2]
		}
		return u, nil
	}
	repoID, rest := location[:at], location[at+1:]
	if repoID == "" {
		return nil, &uriError{raw, "Missing repository id before '@'."}
	}
	if strings.Count(repoID, "/") != 1 {
		return nil, &uriError{raw, "Repository id must be 'namespace/name', got '" + repoID + "'."}
	}
	var rev, path string
	if m := specialRef.FindString(rest); m != "" {
		rev, path = m, strings.TrimPrefix(rest[len(m):], "/")
	} else if slash := strings.Index(rest, "/"); slash == -1 {
		rev = rest
	} else {
		rev, path = rest[:slash], rest[slash+1:]
	}
	if unq, err := url.PathUnescape(rev); err == nil {
		rev = unq
	}
	if rev == "" {
		return nil, &uriError{raw, "Empty revision after '@'."}
	}
	return &hfURI{repoType: typ, repoID: repoID, revision: &rev, path: path}, nil
}

func splitURIType(location, raw string) (string, string, error) {
	singular := map[string]string{}
	for plural, typ := range uriTypePrefixes {
		singular[typ] = plural
	}
	first, rest, found := strings.Cut(location, "/")
	if !found {
		if _, ok := uriTypePrefixes[location]; ok {
			return "", "", &uriError{raw, "Missing identifier after '" + location + "'. Expected 'hf://" + location + "/<ID>'."}
		}
		if plural, ok := singular[location]; ok {
			return "", "", &uriError{raw, "Type prefix must be plural. Did you mean 'hf://" + plural + "/...'?"}
		}
		return "model", location, nil
	}
	if typ, ok := uriTypePrefixes[first]; ok {
		return typ, rest, nil
	}
	if plural, ok := singular[first]; ok {
		return "", "", &uriError{raw, "Type prefix must be plural, got '" + first + "/'. Did you mean '" + plural + "/'?"}
	}
	return "model", location, nil
}
