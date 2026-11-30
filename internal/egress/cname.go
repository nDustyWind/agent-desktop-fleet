package egress

import (
	"context"
	"strings"
	"time"
)

// CNAMEResolver is an optional extension of Resolver: when the gateway's resolver has it
// (*net.Resolver does), BlockTrackers also checks where a name's CNAME chain leads.
type CNAMEResolver interface {
	LookupCNAME(ctx context.Context, host string) (string, error)
}

const (
	cnameTimeout = 1500 * time.Millisecond
	cnameTTL     = 10 * time.Minute // a cached answer
	cnameFailTTL = 30 * time.Second // a cached failed or timed-out lookup (allowed)
	cnameMax     = 8                // longest chain followed
	cnameCache   = 4096             // entries kept before the cache is reset
)

type cnameEntry struct {
	tracker string // the tracker host the name leads to, or ""
	expires time.Time
}

// cloakedTracker returns the tracker host that host's CNAME chain leads to, or "" when the
// chain is clean, cannot be checked, or the resolver does not do CNAMEs. A lookup that fails
// or takes over 1.5 s counts as clean: an ordinary site is never blocked for a DNS hiccup.
// Answers are cached, so a repeat connection adds no latency.
func (g *Gateway) cloakedTracker(ctx context.Context, host string) string {
	cr, ok := g.resolver().(CNAMEResolver)
	if !ok {
		return ""
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	now := g.now()
	g.mu.Lock()
	e, hit := g.cnames[host]
	g.mu.Unlock()
	if hit && now.Before(e.expires) {
		return e.tracker
	}
	ctx, cancel := context.WithTimeout(ctx, cnameTimeout)
	defer cancel()
	var found string
	failed := false
	cur := host
	for i := 0; i < cnameMax; i++ {
		c, err := cr.LookupCNAME(ctx, cur)
		if err != nil {
			failed = true
			break
		}
		c = strings.ToLower(strings.TrimSuffix(c, "."))
		if c == "" || c == cur {
			break
		}
		if IsTracker(c) || IsCloakTarget(c) {
			found = c
			break
		}
		cur = c
	}
	ttl := cnameTTL
	if failed && found == "" {
		ttl = cnameFailTTL
	}
	g.mu.Lock()
	if g.cnames == nil || len(g.cnames) >= cnameCache {
		g.cnames = map[string]cnameEntry{}
	}
	g.cnames[host] = cnameEntry{tracker: found, expires: now.Add(ttl)}
	g.mu.Unlock()
	return found
}
