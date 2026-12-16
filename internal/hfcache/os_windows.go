package hfcache

import (
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const isWindows = true

// textLines turns "\n" into "\r\n", as Python's text-mode writes do here.
func textLines(s string) string {
	return strings.ReplaceAll(s, "\n", "\r\n")
}

// extendedPath is hf's as_extended_path: the \\?\ form of path when its
// absolute form is longer than maxLen characters, path unchanged otherwise.
func extendedPath(path string, maxLen int) string {
	if strings.HasPrefix(path, `\\?\`) {
		return path
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if utf8.RuneCountInString(abs) <= maxLen || strings.HasPrefix(abs, `\\?\`) {
		return path
	}
	if strings.HasPrefix(abs, `\\`) {
		return `\\?\UNC\` + abs[2:]
	}
	return `\\?\` + abs
}
