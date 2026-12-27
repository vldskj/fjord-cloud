//go:build !linux

package mover

import "os"

// dropCache does nothing where there is no fadvise; the mover runs on Linux.
func dropCache(*os.File) error { return nil }
