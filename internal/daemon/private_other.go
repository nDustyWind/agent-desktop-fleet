//go:build !windows

package daemon

import "os"

// makePrivate limits the file to its owner.
func makePrivate(path string) error { return os.Chmod(path, 0o600) }
