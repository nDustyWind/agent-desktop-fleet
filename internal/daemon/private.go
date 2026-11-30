package daemon

import "github.com/CodeGeek04/agent-desktop-fleet/internal/fsprivate"

// makePrivate limits the file to the current user (see fsprivate.Make).
func makePrivate(path string) error { return fsprivate.Make(path) }
