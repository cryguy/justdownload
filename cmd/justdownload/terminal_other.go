//go:build !windows

package main

import (
	"os"
	"syscall"
)

// enableANSI does nothing: Unix terminals process escape sequences.
func enableANSI(*os.File) error { return nil }

var terminationSignals = []os.Signal{syscall.SIGTERM, syscall.SIGINT}
