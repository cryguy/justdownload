// Package hub talks to the Hugging Face Hub the way huggingface_hub 2.7.0
// does: the same URLs, the same headers, the same reading of the answers and
// the same error messages.
package hub

import (
	"regexp"
	"runtime"
	"strings"
	"unicode"
)

// DefaultEndpoint is the Hub hf uses when HF_ENDPOINT is not set.
const DefaultEndpoint = "https://huggingface.co"

const stagingEndpoint = "https://hub-ci.huggingface.co"

// Env is the part of hf's environment (huggingface_hub/constants.py) that a
// download depends on.
//
// hf reads os.environ, where a variable set to "" differs from an unset one.
// LoadEnv takes a getenv that cannot tell them apart, so an empty variable
// counts as unset everywhere.
type Env struct {
	// Endpoint is HF_ENDPOINT without trailing slashes.
	Endpoint string
	// Home is HF_HOME, expanded like Python's expandvars(expanduser(...)).
	Home string
	// HubCache is HF_HUB_CACHE, else the legacy HUGGINGFACE_HUB_CACHE, else
	// <Home>/hub.
	HubCache string
	// TokenPath is HF_TOKEN_PATH, else <Home>/token.
	TokenPath string
	// Offline is HF_HUB_OFFLINE, or TRANSFORMERS_OFFLINE when HF_HUB_OFFLINE
	// is empty.
	Offline bool
	// DisableSymlinks is HF_HUB_DISABLE_SYMLINKS.
	DisableSymlinks bool
	// DisableSymlinksWarning is HF_HUB_DISABLE_SYMLINKS_WARNING.
	DisableSymlinksWarning bool
	// DisableProgressBars is HF_HUB_DISABLE_PROGRESS_BARS. Unset leaves the
	// choice to the program; true or false overrides it.
	DisableProgressBars Tri
	// DisableImplicitToken is HF_HUB_DISABLE_IMPLICIT_TOKEN.
	DisableImplicitToken bool
}

// Tri is a setting that may be left unset.
type Tri int

// Values of Tri.
const (
	Unset Tri = iota
	True
	False
)

// LoadEnv reads hf's settings through getenv. userHome is the user's home
// folder, which Python's expanduser("~") gives.
func LoadEnv(getenv func(string) string, userHome string) Env {
	return loadEnv(getenv, userHome, runtime.GOOS == "windows")
}

func loadEnv(getenv func(string) string, userHome string, windows bool) Env {
	expand := func(p string) string {
		return expandVars(expandUser(p, userHome, windows), getenv, windows)
	}
	or := func(name, def string) string {
		if v := getenv(name); v != "" {
			return v
		}
		return def
	}

	e := Env{Endpoint: strings.TrimRight(or("HF_ENDPOINT", DefaultEndpoint), "/")}

	cacheRoot := or("XDG_CACHE_HOME", pyJoin(expandUser("~", userHome, windows), ".cache", windows))
	e.Home = expand(or("HF_HOME", pyJoin(cacheRoot, "huggingface", windows)))
	legacyCache := or("HUGGINGFACE_HUB_CACHE", pyJoin(e.Home, "hub", windows))
	e.HubCache = expand(or("HF_HUB_CACHE", legacyCache))
	e.TokenPath = expand(or("HF_TOKEN_PATH", pyJoin(e.Home, "token", windows)))

	offline := getenv("HF_HUB_OFFLINE")
	if offline == "" {
		offline = getenv("TRANSFORMERS_OFFLINE")
	}
	e.Offline = isTrue(offline)
	e.DisableSymlinks = isTrue(getenv("HF_HUB_DISABLE_SYMLINKS"))
	e.DisableSymlinksWarning = isTrue(getenv("HF_HUB_DISABLE_SYMLINKS_WARNING"))
	e.DisableImplicitToken = isTrue(getenv("HF_HUB_DISABLE_IMPLICIT_TOKEN"))
	if v := getenv("HF_HUB_DISABLE_PROGRESS_BARS"); v != "" {
		e.DisableProgressBars = False
		if isTrue(v) {
			e.DisableProgressBars = True
		}
	}
	return e
}

// Token returns the token hf sends when none is given on the command line:
// HF_TOKEN, else HUGGING_FACE_HUB_TOKEN, else the token file, each cleaned like
// hf's _clean_token. It is "" when HF_HUB_DISABLE_IMPLICIT_TOKEN is set or no
// token is found; a token file that cannot be read counts as missing.
//
// Not copied from hf: the CI token exchange (HF_OIDC_RESOURCE), the refresh of
// browser-login tokens near expiry, and Google Colab secrets.
func (e Env) Token(getenv func(string) string, readFile func(string) ([]byte, error)) string {
	if e.DisableImplicitToken {
		return ""
	}
	fromEnv := getenv("HF_TOKEN")
	if fromEnv == "" {
		fromEnv = getenv("HUGGING_FACE_HUB_TOKEN")
	}
	if t := cleanToken(fromEnv); t != "" {
		return t
	}
	b, err := readFile(e.TokenPath)
	if err != nil {
		return ""
	}
	return cleanToken(string(b))
}

func cleanToken(t string) string {
	t = strings.ReplaceAll(t, "\r", "")
	t = strings.ReplaceAll(t, "\n", "")
	return strings.TrimFunc(t, isPySpace)
}

// isPySpace matches Python's str.isspace, which also counts the ASCII
// separators 0x1c-0x1f.
func isPySpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

func isTrue(v string) bool {
	switch strings.ToUpper(v) {
	case "1", "ON", "YES", "TRUE":
		return true
	}
	return false
}

// pyJoin joins like os.path.join for a relative second part.
func pyJoin(a, b string, windows bool) string {
	if a == "" {
		return b
	}
	last := a[len(a)-1]
	if last == '/' || (windows && (last == '\\' || (last == ':' && len(a) == 2))) {
		return a + b
	}
	if windows {
		return a + `\` + b
	}
	return a + "/" + b
}

// expandUser copies expanduser for "~" alone or "~" followed by a separator.
// "~user" is returned unchanged.
func expandUser(p, userHome string, windows bool) string {
	if !strings.HasPrefix(p, "~") || userHome == "" {
		return p
	}
	seps := "/"
	if windows {
		seps = `\/`
	}
	if len(p) > 1 && !strings.ContainsRune(seps, rune(p[1])) {
		return p
	}
	if !windows {
		userHome = strings.TrimRight(userHome, "/")
		if userHome+p[1:] == "" {
			return "/"
		}
	}
	return userHome + p[1:]
}

var (
	posixVarPattern = regexp.MustCompile(`\$([A-Za-z0-9_]+|\{[^}]*\}?)`)
	ntVarPattern    = regexp.MustCompile(`'[^']*'?|%(%|[^%]*%?)|\$(\$|[-A-Za-z0-9_]+|\{[^}]*\}?)`)
)

// expandVars copies posixpath.expandvars ($var, ${var}) and, on Windows,
// ntpath.expandvars (also %var%, '...' left alone, $$ and %% as escapes).
// Unknown variables are left unchanged.
func expandVars(p string, getenv func(string) string, windows bool) string {
	if !windows {
		if !strings.Contains(p, "$") {
			return p
		}
		return replaceSubmatch(posixVarPattern, p, func(m []string) string {
			name := m[1]
			if strings.HasPrefix(name, "{") {
				if !strings.HasSuffix(name, "}") {
					return m[0]
				}
				name = name[1 : len(name)-1]
			}
			return lookupOr(getenv, name, m[0])
		})
	}
	if !strings.ContainsAny(p, "$%") {
		return p
	}
	return replaceSubmatch(ntVarPattern, p, func(m []string) string {
		switch {
		case m[2] != "":
			name := m[2]
			if name == "$" {
				return name
			}
			if strings.HasPrefix(name, "{") {
				if !strings.HasSuffix(name, "}") {
					return m[0]
				}
				name = name[1 : len(name)-1]
			}
			return lookupOr(getenv, name, m[0])
		case m[1] != "":
			name := m[1]
			if name == "%" {
				return name
			}
			if !strings.HasSuffix(name, "%") {
				return m[0]
			}
			return lookupOr(getenv, name[:len(name)-1], m[0])
		}
		return m[0]
	})
}

func lookupOr(getenv func(string) string, name, orig string) string {
	if v := getenv(name); v != "" {
		return v
	}
	return orig
}

func replaceSubmatch(re *regexp.Regexp, s string, repl func([]string) string) string {
	var b strings.Builder
	last := 0
	for _, idx := range re.FindAllStringSubmatchIndex(s, -1) {
		b.WriteString(s[last:idx[0]])
		groups := make([]string, len(idx)/2)
		for g := range groups {
			if idx[2*g] >= 0 {
				groups[g] = s[idx[2*g]:idx[2*g+1]]
			}
		}
		b.WriteString(repl(groups))
		last = idx[1]
	}
	b.WriteString(s[last:])
	return b.String()
}
