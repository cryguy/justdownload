//go:build !(windows || darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd || solaris)

package hfcache

import (
	"fmt"
	"runtime"
)

// hf falls back to a soft lock (a marker file) where flock is missing; its
// protocol is filelock's own, so no lock here would exclude hf.
func isReadOnlyFS(error) bool { return false }

func tryLock(string) (func() error, error) {
	return nil, fmt.Errorf("hfcache: file locks are not supported on %s", runtime.GOOS)
}
