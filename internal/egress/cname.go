package egress

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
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

	// DefaultDoHURL is the DoH endpoint used by cname_check=doh when neither the rules
	// (cname_doh) nor $ADF_CNAME_DOH_URL name one. It is only a default: change it to a
	// resolver you trust. It must speak the JSON API (application/dns-json).
	DefaultDoHURL = "https://cloudflare-dns.com/dns-query"
	// DoHEnv is the environment variable (read by the daemon) that overrides DefaultDoHURL.
	DoHEnv = "ADF_CNAME_DOH_URL"
	dohMax = 64 << 10 // largest DoH answer read
)

type cnameEntry struct {
	tracker string // the tracker host the name leads to, or ""
	expires time.Time
}

// lookupFunc returns the next CNAME target of name (the name itself, or "", when it has none).
type lookupFunc func(ctx context.Context, name string) (string, error)

// cloakedTracker returns the tracker host that host's CNAME chain leads to, or "" when the
// chain is clean, cannot be checked, or the resolver does not do CNAMEs. It asks the local
// resolver, which is what a direct connection does anyway.
func (g *Gateway) cloakedTracker(ctx context.Context, host string) string {
	cr, ok := g.resolver().(CNAMEResolver)
	if !ok {
		return ""
	}
	return g.checkCloak(ctx, host, "local|", cr.LookupCNAME)
}

// cloakedTrackerProxied is cloakedTracker for a connection through upstream proxies, which
// the rules must have opted into (CNAMECheck). "local" uses the local resolver; "doh" asks a
// DoH server through the same proxies, so the local resolver never sees the name.
func (g *Gateway) cloakedTrackerProxied(ctx context.Context, host string, rules Rules, pl *connPlan) string {
	switch rules.CNAMECheck {
	case CNAMELocal:
		return g.cloakedTracker(ctx, host)
	case CNAMEDoHMode:
		return g.checkCloakDoH(ctx, host, rules, pl)
	}
	return ""
}

// checkCloak follows host's CNAME chain with lookup. A lookup that fails or takes over 1.5 s
// counts as clean: an ordinary site is never blocked for a DNS hiccup. Answers are cached,
// so a repeat connection adds no latency.
//
// scope is part of the cache key ("local|", or "doh|<endpoint>"): an answer, or a
// failure, from one resolver never stands in for another's, so a desktop that points
// cname_doh at a server of its choosing cannot vouch for a name to anyone else.
func (g *Gateway) checkCloak(ctx context.Context, host, scope string, lookup lookupFunc) string {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	ck := scope + "|" + host
	now := g.now()
	g.mu.Lock()
	e, hit := g.cnames[ck]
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
		c, err := lookup(ctx, cur)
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
	g.cnames[ck] = cnameEntry{tracker: found, expires: now.Add(ttl)}
	g.mu.Unlock()
	return found
}

// checkCloakDoH is checkCloak with one DoH query, made through proxies, that returns the
// whole chain at once.
func (g *Gateway) checkCloakDoH(ctx context.Context, host string, rules Rules, pl *connPlan) string {
	var chain map[string]string
	var chainErr error
	fetched := false
	return g.checkCloak(ctx, host, "doh|"+dohURL(rules), func(ctx context.Context, name string) (string, error) {
		if !fetched {
			fetched = true
			chain, chainErr = g.dohChain(ctx, name, rules, pl)
		}
		if chainErr != nil {
			return "", chainErr
		}
		return chain[strings.ToLower(strings.TrimSuffix(name, "."))], nil
	})
}

// dohTLS, when set, replaces the TLS settings for DoH connections (tests trust their own
// server with it).
var dohTLS *tls.Config

func dohURL(rules Rules) string {
	if rules.CNAMEDoH != "" {
		return rules.CNAMEDoH
	}
	if v := strings.TrimSpace(os.Getenv(DoHEnv)); v != "" {
		return v
	}
	return DefaultDoHURL
}

// dohChain asks the DoH endpoint for host's A records, through the desktop's upstream
// proxies (the connection's own plan, so they see the name through one proxy only), and returns the CNAME links of the answer (name to target). Nothing but host is
// sent: no client address hints, no cookies, no user agent.
func (g *Gateway) dohChain(ctx context.Context, host string, rules Rules, pl *connPlan) (map[string]string, error) {
	u, err := url.Parse(dohURL(rules))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return nil, errors.New("bad DoH endpoint")
	}
	q := u.Query()
	q.Set("name", host)
	q.Set("type", "A")
	u.RawQuery = q.Encode()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			conn, _, err := g.dialPlan(ctx, pl, addr)
			return conn, err
		},
		TLSClientConfig:     dohTLS,
		TLSHandshakeTimeout: cnameTimeout,
		DisableKeepAlives:   true,
		Proxy:               nil, // the upstream proxy is dialed by DialContext
	}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/dns-json")
	req.Header["User-Agent"] = []string{""} // omit Go's default
	resp, err := (&http.Client{
		Transport: tr,
		// A redirect is a failure (fail open): the endpoint is the one the rules named, and
		// a second hop would send the name somewhere nobody chose.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("DoH status %d", resp.StatusCode)
	}
	var out struct {
		Status int `json:"Status"`
		Answer []struct {
			Name string `json:"name"`
			Type int    `json:"type"`
			Data string `json:"data"`
		} `json:"Answer"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, dohMax)).Decode(&out); err != nil {
		return nil, err
	}
	if out.Status != 0 && out.Status != 3 { // NOERROR or NXDOMAIN; anything else is a failure
		return nil, fmt.Errorf("DoH rcode %d", out.Status)
	}
	chain := map[string]string{}
	for _, a := range out.Answer {
		if a.Type == 5 { // CNAME
			chain[strings.ToLower(strings.TrimSuffix(a.Name, "."))] = strings.ToLower(strings.TrimSuffix(a.Data, "."))
		}
	}
	return chain, nil
}
