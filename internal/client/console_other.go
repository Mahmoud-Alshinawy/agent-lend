//go:build !windows

package client

import "os"

// enableVTOutput is a no-op: Unix terminals always interpret ANSI sequences.
func enableVTOutput(*os.File) (func(), error) { return func() {}, nil }
