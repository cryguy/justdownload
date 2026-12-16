//go:build !windows

package fetch

import "os"

// setSparse does nothing: Unix file systems leave the gap before a write
// past a file's end unallocated by themselves.
func setSparse(*os.File) error { return nil }
