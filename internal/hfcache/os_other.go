//go:build !windows

package hfcache

const isWindows = false

func textLines(s string) string { return s }

func extendedPath(path string, _ int) string { return path }
