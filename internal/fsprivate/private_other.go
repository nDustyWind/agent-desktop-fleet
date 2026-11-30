//go:build !windows

package fsprivate

import "os"

// Make limits the file to its owner.
func Make(path string) error { return os.Chmod(path, 0o600) }
