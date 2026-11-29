package egress

import (
	_ "embed"
	"strings"
	"sync"
)

//go:embed trackers.txt
var trackersTxt string

var (
	trackerOnce  sync.Once
	trackerHosts map[string]struct{}
)

func loadTrackers() {
	trackerHosts = map[string]struct{}{}
	for _, line := range strings.Split(trackersTxt, "\n") {
		line, _, _ = strings.Cut(line, "#")
		if line = strings.ToLower(strings.TrimSpace(line)); line != "" {
			trackerHosts[line] = struct{}{}
		}
	}
}

// IsTracker reports whether host is, or is a subdomain of, a host on the built-in list of ad
// and tracking hosts (see trackers.txt). Rules.BlockTrackers refuses these.
//
// It matches names only. A tracker requested by IP literal is not caught: tracker addresses
// change constantly and are shared with other customers of the same CDN or cloud, so no list
// of them is kept. A name that CNAMEs to a listed host is caught by the gateway for direct
// connections (see cname.go), not by this function.
func IsTracker(host string) bool {
	trackerOnce.Do(loadTrackers)
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for host != "" {
		if _, ok := trackerHosts[host]; ok {
			return true
		}
		_, rest, found := strings.Cut(host, ".")
		if !found {
			return false
		}
		host = rest
	}
	return false
}

// TrackerCount is how many hosts the built-in list holds.
func TrackerCount() int {
	trackerOnce.Do(loadTrackers)
	return len(trackerHosts)
}
