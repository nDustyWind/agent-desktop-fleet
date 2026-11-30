package egress

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress/proxy"
)

// Resolver looks up host names for direct connections; *net.Resolver satisfies it.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Gateway decides and dials every connection the desktops' local proxies hand to the host.
// It holds each desktop's Rules, remembers which proxies failed lately, and keeps a log of
// recent flows. It is safe for concurrent use.
type Gateway struct {
	Dialer   Dialer   // nil uses a net.Dialer
	Resolver Resolver // nil uses net.DefaultResolver
	// DownFor is how long a proxy that failed is tried only after the others; 0 is 30 s.
	DownFor time.Duration
	// FlowLog is how many recent flows to keep per desktop; 0 is 200.
	FlowLog int
	// Persist, when set, is called with every desktop's rules after each change.
	Persist func(all map[string]Rules) error
	Now     func() time.Time

	mu     sync.Mutex
	rules  map[string]Rules
	down   map[string]time.Time // proxy URL to when it may be tried first again
	rr     map[string]uint64    // round-robin position per desktop and route
	flows  map[string]*flowRing
	totals map[string]*Totals
	extra  map[string]map[string][]string // unsaved routes per desktop, such as a browser context's
	cnames map[string]cnameEntry          // CNAME-cloaking check results (see cname.go)
	nextID atomic.Uint64
}

// Totals counts one desktop's flows since the gateway started.
type Totals struct {
	Flows    int64 `json:"flows"`
	Open     int64 `json:"open"`
	Denied   int64 `json:"denied"`
	Failed   int64 `json:"failed"`
	Sent     int64 `json:"sent_bytes"`
	Received int64 `json:"received_bytes"`
}

// Flow is one connection a desktop made, or tried to.
type Flow struct {
	ID       uint64    `json:"id"`
	Start    time.Time `json:"start"`
	Target   string    `json:"target"`
	Route    string    `json:"route,omitempty"`
	Via      string    `json:"via,omitempty"` // the proxy (password hidden) or "direct"
	Sent     int64     `json:"sent_bytes"`
	Received int64     `json:"received_bytes"`
	Duration float64   `json:"duration_s"`
	Open     bool      `json:"open,omitempty"`
	Denied   bool      `json:"denied,omitempty"`
	Error    string    `json:"error,omitempty"`
}

func (g *Gateway) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// Load replaces every desktop's rules, as read back from storage. Rules that no longer
// validate are skipped and reported.
func (g *Gateway) Load(all map[string]Rules) error {
	var errs []error
	clean := map[string]Rules{}
	for d, r := range all {
		n, err := r.Normalize()
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d, err))
			continue
		}
		clean[d] = n
	}
	g.mu.Lock()
	g.rules = clean
	g.mu.Unlock()
	return errors.Join(errs...)
}

// Rules returns a desktop's rules, and whether it has any.
func (g *Gateway) Rules(desktop string) (Rules, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.rules[desktop]
	return r, ok
}

// All returns every desktop's rules.
func (g *Gateway) All() map[string]Rules {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]Rules, len(g.rules))
	for d, r := range g.rules {
		out[d] = r
	}
	return out
}

// Set validates and stores a desktop's rules and returns them in canonical form.
func (g *Gateway) Set(desktop string, r Rules) (Rules, error) {
	n, err := r.Normalize()
	if err != nil {
		return Rules{}, err
	}
	g.mu.Lock()
	if g.rules == nil {
		g.rules = map[string]Rules{}
	}
	old, had := g.rules[desktop]
	g.rules[desktop] = n
	all := g.copyRulesLocked()
	g.mu.Unlock()
	if g.Persist != nil {
		if err := g.Persist(all); err != nil {
			g.mu.Lock()
			if had {
				g.rules[desktop] = old
			} else {
				delete(g.rules, desktop)
			}
			g.mu.Unlock()
			return Rules{}, fmt.Errorf("save egress rules: %w", err)
		}
	}
	return n, nil
}

// Delete forgets a desktop: its rules, flows and totals.
func (g *Gateway) Delete(desktop string) error {
	g.mu.Lock()
	_, had := g.rules[desktop]
	delete(g.rules, desktop)
	delete(g.flows, desktop)
	delete(g.totals, desktop)
	all := g.copyRulesLocked()
	g.mu.Unlock()
	if had && g.Persist != nil {
		return g.Persist(all)
	}
	return nil
}

func (g *Gateway) copyRulesLocked() map[string]Rules {
	out := make(map[string]Rules, len(g.rules))
	for d, r := range g.rules {
		out[d] = r
	}
	return out
}

// Flows returns up to n of a desktop's most recent flows, newest first.
func (g *Gateway) Flows(desktop string, n int) []Flow {
	g.mu.Lock()
	ring := g.flows[desktop]
	g.mu.Unlock()
	if ring == nil {
		return nil
	}
	return ring.snapshot(n, g.now())
}

// Totals returns a desktop's counters.
func (g *Gateway) Totals(desktop string) Totals {
	g.mu.Lock()
	defer g.mu.Unlock()
	if t := g.totals[desktop]; t != nil {
		return Totals{Flows: atomic.LoadInt64(&t.Flows), Open: atomic.LoadInt64(&t.Open),
			Denied: atomic.LoadInt64(&t.Denied), Failed: atomic.LoadInt64(&t.Failed),
			Sent: atomic.LoadInt64(&t.Sent), Received: atomic.LoadInt64(&t.Received)}
	}
	return Totals{}
}

// Connector returns the function that opens a desktop's proxied connections.
func (g *Gateway) Connector(desktop string) proxy.ConnectFunc {
	return func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		return g.Connect(ctx, desktop, r)
	}
}

// Connect decides and opens one connection for a desktop.
func (g *Gateway) Connect(ctx context.Context, desktop string, r proxy.Request) (net.Conn, error) {
	f := &flowRec{Flow: Flow{ID: g.nextID.Add(1), Start: g.now(), Target: r.Target, Route: routeName(r)}}
	tot := g.record(desktop, f)
	conn, via, err := g.connect(ctx, desktop, r)
	f.mu.Lock()
	f.Via = via
	f.mu.Unlock()
	if err != nil {
		var d *proxy.DeniedError
		f.mu.Lock()
		f.Error = err.Error()
		f.Denied = errors.As(err, &d) || errors.Is(err, proxy.ErrLogin)
		f.end = g.now()
		f.mu.Unlock()
		if f.Denied {
			atomic.AddInt64(&tot.Denied, 1)
		} else {
			atomic.AddInt64(&tot.Failed, 1)
		}
		return nil, err
	}
	f.mu.Lock()
	f.Open = true
	f.mu.Unlock()
	atomic.AddInt64(&tot.Open, 1)
	return &countedConn{Conn: conn, f: f, tot: tot, now: g.now}, nil
}

func routeName(r proxy.Request) string {
	if r.Route != "" {
		return r.Route
	}
	return r.User
}

func (g *Gateway) record(desktop string, f *flowRec) *Totals {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.flows == nil {
		g.flows, g.totals = map[string]*flowRing{}, map[string]*Totals{}
	}
	ring := g.flows[desktop]
	if ring == nil {
		size := g.FlowLog
		if size <= 0 {
			size = 200
		}
		ring = &flowRing{max: size}
		g.flows[desktop] = ring
	}
	ring.add(f)
	t := g.totals[desktop]
	if t == nil {
		t = &Totals{}
		g.totals[desktop] = t
	}
	atomic.AddInt64(&t.Flows, 1)
	return t
}

func (g *Gateway) connect(ctx context.Context, desktop string, r proxy.Request) (net.Conn, string, error) {
	host, port, err := net.SplitHostPort(r.Target)
	if err != nil || host == "" {
		return nil, "", &proxy.DeniedError{Reason: fmt.Sprintf("%q is not host:port", r.Target)}
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return nil, "", &proxy.DeniedError{Reason: fmt.Sprintf("bad port in %q", r.Target)}
	}
	rules, _ := g.Rules(desktop)
	proxies := rules.Proxies
	key := desktop
	switch {
	case r.Route != "":
		ps, ok := g.route(desktop, rules, r.Route)
		if !ok {
			return nil, "", &proxy.DeniedError{Reason: fmt.Sprintf("no route %q for this desktop", r.Route)}
		}
		proxies, key = ps, desktop+"\x00"+r.Route
	case r.User != "":
		ps, ok := g.route(desktop, rules, r.User)
		if !ok {
			return nil, "", proxy.ErrLogin
		}
		proxies, key = ps, desktop+"\x00"+r.User
	}
	deny, allow := newMatcher(rules.Deny), newMatcher(rules.Allow)
	if deny.host(host) {
		return nil, "", &proxy.DeniedError{Reason: host + " is on the deny list"}
	}
	// A numeric host such as 0x7f000001 or 127.1 is an IP literal too: clients and proxies
	// resolve it like one. Rules see the address it denotes, never the spelling.
	canon, numeric := numericHost(host)
	if numeric && canon.IsValid() {
		if deny.addr(canon) {
			return nil, "", &proxy.DeniedError{Reason: host + " is on the deny list"}
		}
	}
	if rules.BlockIPLiterals {
		_, perr := netip.ParseAddr(host)
		switch {
		case numeric && !(canon.IsValid() && allow.addr(canon)):
			return nil, "", &proxy.DeniedError{Reason: "connections to bare IP addresses are blocked for this desktop (" + host + ")"}
		case !numeric && perr == nil && !allow.host(host):
			return nil, "", &proxy.DeniedError{Reason: "connections to bare IP addresses are blocked for this desktop (" + host + ")"}
		case numeric:
			// Allowed by its canonical address: connect to that address, not the spelling.
			host = canon.String()
			r.Target = net.JoinHostPort(host, port)
		}
	}
	if rules.BlockTrackers && IsTracker(host) {
		return nil, "", &proxy.DeniedError{Reason: host + " is on the ad and tracker block list"}
	}
	// A name checked against allow: an IP range on the list can still admit it below, once
	// it resolves (direct connections only).
	nameAllowed := allow.empty() || allow.host(host)
	if numeric && canon.IsValid() {
		nameAllowed = allow.empty() || allow.addr(canon)
	}
	if len(proxies) == 0 {
		conn, err := g.dialDirect(ctx, host, port, rules, deny, allow, nameAllowed)
		return conn, "direct", err
	}
	if !nameAllowed {
		return nil, "", &proxy.DeniedError{Reason: host + " is not on the allow list"}
	}
	// Opt-in CNAME check for a proxied name (never for an IP literal, which has no CNAME).
	if rules.BlockTrackers && rules.CNAMECheck != "" {
		if _, err := netip.ParseAddr(host); err != nil && !numeric {
			// One rotation step per connection: the DoH query and the connection use the
			// same proxy, so only one proxy ever sees the name.
			pl, err := g.plan(key, proxies, rules.Rotate)
			if err != nil {
				return nil, "", err
			}
			if t := g.cloakedTrackerProxied(ctx, host, rules, pl); t != "" {
				return nil, "", &proxy.DeniedError{Reason: fmt.Sprintf("%s is an alias of %s, which is on the ad and tracker block list", host, t)}
			}
			return g.dialPlan(ctx, pl, r.Target)
		}
	}
	return g.dialVia(ctx, key, proxies, rules.Rotate, r.Target)
}

func (g *Gateway) resolver() Resolver {
	if g.Resolver != nil {
		return g.Resolver
	}
	return net.DefaultResolver
}

// dialDirect resolves host here and dials an address that passes the rules, so a name
// cannot point the desktop at the host's own loopback or the cloud metadata service.
func (g *Gateway) dialDirect(ctx context.Context, host, port string, rules Rules, deny, allow matcher, nameAllowed bool) (net.Conn, error) {
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		if rules.BlockTrackers {
			if t := g.cloakedTracker(ctx, host); t != "" {
				return nil, &proxy.DeniedError{Reason: fmt.Sprintf("%s is an alias of %s, which is on the ad and tracker block list", host, t)}
			}
		}
		addrs, err = g.resolver().LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("look up %s: %w", host, err)
		}
	}
	var refusal string
	var ok []netip.Addr
	for _, a := range addrs {
		switch {
		case deny.addr(a):
			refusal = a.String() + " is on the deny list"
		case !nameAllowed && !allow.addr(a):
			refusal = host + " is not on the allow list"
		default:
			if why := directRefusal(a, rules.BlockPrivate); why != "" {
				refusal = fmt.Sprintf("%s (%s): %s", host, a, why)
				continue
			}
			ok = append(ok, a)
		}
	}
	if len(ok) == 0 {
		if refusal == "" {
			refusal = host + " has no addresses"
		}
		return nil, &proxy.DeniedError{Reason: refusal}
	}
	d := g.Dialer
	if d == nil {
		d = &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	}
	var last error
	for _, a := range ok {
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(a.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		last = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, last
}

// dialVia tries the proxies in rotation order, healthy ones first, moving on when one
// cannot be reached. A proxy that answers with a refusal is not skipped: the next one would
// most likely refuse too, and the app should hear why.
func (g *Gateway) dialVia(ctx context.Context, key string, urls []string, rotate, target string) (net.Conn, string, error) {
	pl, err := g.plan(key, urls, rotate)
	if err != nil {
		return nil, "", err
	}
	return g.dialPlan(ctx, pl, target)
}

// connPlan is the proxies of one connection and the order to try them in. Computing it
// once (it takes a round-robin step) lets everything one connection does use the same order.
type connPlan struct {
	ups   []Upstream
	order []int
}

func (g *Gateway) plan(key string, urls []string, rotate string) (*connPlan, error) {
	ups := make([]Upstream, 0, len(urls))
	for _, s := range urls {
		u, err := ParseUpstream(s)
		if err != nil {
			continue // Normalize already rejected these
		}
		ups = append(ups, u)
	}
	if len(ups) == 0 {
		return nil, errors.New("no usable proxy")
	}
	return &connPlan{ups: ups, order: g.order(key, ups, rotate)}, nil
}

func (g *Gateway) dialPlan(ctx context.Context, pl *connPlan, target string) (net.Conn, string, error) {
	var last error
	var lastVia string
	for _, i := range pl.order {
		u := pl.ups[i]
		conn, err := Dial(ctx, g.Dialer, u, target)
		if err == nil {
			g.markUp(u.URL())
			return conn, u.String(), nil
		}
		last, lastVia = err, u.String()
		var pe *ProxyError
		if errors.As(err, &pe) && !pe.Auth {
			return nil, lastVia, err
		}
		if ctx.Err() != nil {
			break
		}
		g.markDown(u.URL())
	}
	return nil, lastVia, last
}

// order returns the indexes of ups in the order to try them.
func (g *Gateway) order(key string, ups []Upstream, rotate string) []int {
	n := len(ups)
	var start int
	g.mu.Lock()
	if rotate == RotateRoundRobin {
		if g.rr == nil {
			g.rr = map[string]uint64{}
		}
		start = int(g.rr[key] % uint64(n))
		g.rr[key]++
	} else {
		h := fnv.New32a()
		h.Write([]byte(key))
		start = int(h.Sum32() % uint32(n))
	}
	now := g.now()
	var healthy, sick []int
	for k := range n {
		i := (start + k) % n
		if until, ok := g.down[ups[i].URL()]; ok && now.Before(until) {
			sick = append(sick, i)
		} else {
			healthy = append(healthy, i)
		}
	}
	g.mu.Unlock()
	return append(healthy, sick...)
}

func (g *Gateway) markDown(url string) {
	d := g.DownFor
	if d <= 0 {
		d = 30 * time.Second
	}
	g.mu.Lock()
	if g.down == nil {
		g.down = map[string]time.Time{}
	}
	g.down[url] = g.now().Add(d)
	g.mu.Unlock()
}

func (g *Gateway) markUp(url string) {
	g.mu.Lock()
	delete(g.down, url)
	g.mu.Unlock()
}

// ProxyHealth lists the proxies that failed lately and until when they are tried last,
// with passwords hidden.
func (g *Gateway) ProxyHealth() map[string]time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	out := map[string]time.Time{}
	for u, until := range g.down {
		if now.Before(until) {
			out[Redact(u)] = until
		}
	}
	return out
}

// flowRec is a Flow being written to while its connection is open.
type flowRec struct {
	mu sync.Mutex
	Flow
	end        time.Time
	sent, recv atomic.Int64
}

type flowRing struct {
	mu    sync.Mutex
	max   int
	items []*flowRec
}

func (r *flowRing) add(f *flowRec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = append(r.items, f)
	if len(r.items) > r.max {
		r.items = append(r.items[:0:0], r.items[len(r.items)-r.max:]...)
	}
}

func (r *flowRing) snapshot(n int, now time.Time) []Flow {
	r.mu.Lock()
	items := append([]*flowRec(nil), r.items...)
	r.mu.Unlock()
	out := make([]Flow, 0, len(items))
	for i := len(items) - 1; i >= 0; i-- {
		f := items[i]
		f.mu.Lock()
		fl := f.Flow
		fl.Sent, fl.Received = f.sent.Load(), f.recv.Load()
		end := f.end
		if end.IsZero() {
			end = now
		}
		fl.Duration = end.Sub(f.Start).Seconds()
		f.mu.Unlock()
		out = append(out, fl)
		if n > 0 && len(out) >= n {
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out
}

// countedConn counts a flow's bytes and closes its record. From the desktop's side, what it
// writes is sent and what it reads is received.
type countedConn struct {
	net.Conn
	f    *flowRec
	tot  *Totals
	now  func() time.Time
	once sync.Once
}

func (c *countedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.f.recv.Add(int64(n))
	atomic.AddInt64(&c.tot.Received, int64(n))
	return n, err
}

func (c *countedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.f.sent.Add(int64(n))
	atomic.AddInt64(&c.tot.Sent, int64(n))
	return n, err
}

// CloseWrite passes a half-close on, so proxy.Pipe still works through the counter.
func (c *countedConn) CloseWrite() error {
	type closeWriter interface{ CloseWrite() error }
	if cw, ok := c.Conn.(closeWriter); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}

func (c *countedConn) Close() error {
	c.once.Do(func() {
		c.f.mu.Lock()
		c.f.Open = false
		c.f.end = c.now()
		c.f.mu.Unlock()
		atomic.AddInt64(&c.tot.Open, -1)
	})
	return c.Conn.Close()
}

// route returns the proxies of a named route, saved or not.
func (g *Gateway) route(desktop string, rules Rules, name string) ([]string, bool) {
	if ps, ok := rules.Routes[name]; ok {
		return ps, true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	ps, ok := g.extra[desktop][name]
	return ps, ok
}

// AddRoute adds a route that is not saved with the rules, such as a browser context's, and
// returns a func that removes it again.
func (g *Gateway) AddRoute(desktop, name string, proxies []string) (remove func(), err error) {
	ps, err := normProxies(proxies)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	if g.extra == nil {
		g.extra = map[string]map[string][]string{}
	}
	if g.extra[desktop] == nil {
		g.extra[desktop] = map[string][]string{}
	}
	g.extra[desktop][name] = ps
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			delete(g.extra[desktop], name)
			if len(g.extra[desktop]) == 0 {
				delete(g.extra, desktop)
			}
			g.mu.Unlock()
		})
	}, nil
}

// RouteNames lists a desktop's routes, saved and not, sorted.
func (g *Gateway) RouteNames(desktop string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	seen := map[string]bool{}
	for name := range g.rules[desktop].Routes {
		seen[name] = true
	}
	for name := range g.extra[desktop] {
		seen[name] = true
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
