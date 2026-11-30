package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress/proxy"
)

// fakeNet stands in for the internet: names resolve to documentation addresses, and dials
// to those addresses reach local listeners.
type fakeNet struct {
	mu    sync.Mutex
	names map[string][]string // host name to addresses
	route map[string]string   // "ip:port" to a local address
	dials []string

	cnames     map[string]string // host name to its next CNAME target
	cnameErr   bool              // LookupCNAME fails
	cnameSlow  bool              // LookupCNAME blocks until its context ends
	cnameCalls int
}

func (n *fakeNet) LookupCNAME(ctx context.Context, host string) (string, error) {
	n.mu.Lock()
	n.cnameCalls++
	fail, slow, to := n.cnameErr, n.cnameSlow, n.cnames[host]
	n.mu.Unlock()
	if slow {
		<-ctx.Done()
		return "", ctx.Err()
	}
	if fail {
		return "", errors.New("servfail")
	}
	if to == "" {
		return host + ".", nil
	}
	return to + ".", nil
}

func (n *fakeNet) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	ips, ok := n.names[host]
	if !ok {
		return nil, fmt.Errorf("no such host %s", host)
	}
	var out []netip.Addr
	for _, s := range ips {
		out = append(out, netip.MustParseAddr(s))
	}
	return out, nil
}

func (n *fakeNet) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	n.mu.Lock()
	n.dials = append(n.dials, addr)
	to, ok := n.route[addr]
	n.mu.Unlock()
	if !ok {
		host, _, _ := net.SplitHostPort(addr)
		if a, err := netip.ParseAddr(host); err == nil && a.IsLoopback() {
			to = addr // test proxies on loopback are reachable as they are
		} else {
			return nil, fmt.Errorf("dial %s: unreachable", addr)
		}
	}
	var d net.Dialer
	return d.DialContext(ctx, network, to)
}

func (n *fakeNet) dialed() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.dials...)
}

func newGateway(t *testing.T) (*Gateway, *fakeNet, string) {
	t.Helper()
	echo := echoServer(t)
	fn := &fakeNet{
		names: map[string][]string{
			"site.test":     {"203.0.113.5"},
			"sneaky.test":   {"127.0.0.1"},
			"meta.test":     {"169.254.169.254"},
			"lan.test":      {"10.1.2.3"},
			"mixed.test":    {"127.0.0.1", "203.0.113.5"},
			"x.bad.test":    {"203.0.113.5"},
			"allowed.test":  {"203.0.113.5"},
			"other.test":    {"198.51.100.7"},
			"inrange.test":  {"203.0.113.9"},
			"proxyonly.www": {},
		},
		route: map[string]string{"203.0.113.5:80": echo, "203.0.113.9:80": echo, "10.1.2.3:80": echo, "198.51.100.7:80": echo},
	}
	g := &Gateway{Dialer: fn, Resolver: fn}
	return g, fn, echo
}

func connectOK(t *testing.T, g *Gateway, desktop string, r proxy.Request) net.Conn {
	t.Helper()
	c, err := g.Connect(ctx5s(t), desktop, r)
	if err != nil {
		t.Fatalf("%s %+v: %v", desktop, r, err)
	}
	return c
}

func wantDenied(t *testing.T, g *Gateway, desktop string, r proxy.Request, why string) {
	t.Helper()
	_, err := g.Connect(ctx5s(t), desktop, r)
	var d *proxy.DeniedError
	if !errors.As(err, &d) || !strings.Contains(d.Reason, why) {
		t.Fatalf("%+v: got %v, want a refusal mentioning %q", r, err, why)
	}
}

func TestDirectConnectionsAreGuarded(t *testing.T) {
	g, _, _ := newGateway(t)
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "site.test:80"}))
	wantDenied(t, g, "d", proxy.Request{Target: "sneaky.test:80"}, "loopback")
	wantDenied(t, g, "d", proxy.Request{Target: "127.0.0.1:7400"}, "loopback")
	wantDenied(t, g, "d", proxy.Request{Target: "[::1]:7400"}, "loopback")
	wantDenied(t, g, "d", proxy.Request{Target: "meta.test:80"}, "link-local")
	wantDenied(t, g, "d", proxy.Request{Target: "169.254.169.254:80"}, "link-local")
	wantDenied(t, g, "d", proxy.Request{Target: "0.0.0.0:80"}, "not a destination")
	wantDenied(t, g, "d", proxy.Request{Target: "site.test"}, "host:port")
	// A name with a good and a bad address uses only the good one.
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "mixed.test:80"}))
	// Private networks are reachable unless the desktop blocks them.
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "lan.test:80"}))
	if _, err := g.Set("d", Rules{BlockPrivate: true}); err != nil {
		t.Fatal(err)
	}
	wantDenied(t, g, "d", proxy.Request{Target: "lan.test:80"}, "private")
}

func TestAllowAndDenyLists(t *testing.T) {
	g, _, _ := newGateway(t)
	if _, err := g.Set("d", Rules{Deny: []string{"*.bad.test"}}); err != nil {
		t.Fatal(err)
	}
	wantDenied(t, g, "d", proxy.Request{Target: "x.bad.test:80"}, "deny list")
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "site.test:80"}))

	if _, err := g.Set("d", Rules{Allow: []string{"allowed.test", "203.0.113.8/29"}}); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "allowed.test:80"}))
	wantDenied(t, g, "d", proxy.Request{Target: "other.test:80"}, "allow list")
	// Allowed by range once resolved (203.0.113.9 is in 203.0.113.8/29).
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "inrange.test:80"}))

	if _, err := g.Set("d", Rules{Deny: []string{"203.0.113.0/24"}}); err != nil {
		t.Fatal(err)
	}
	wantDenied(t, g, "d", proxy.Request{Target: "site.test:80"}, "deny list")
}

func TestProxiesGetNamesAndAllowListsStillApply(t *testing.T) {
	g, fn, _ := newGateway(t)
	p := startProxy(t, func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		return fn.DialContext(ctx, "tcp", "203.0.113.5:80") // the proxy resolves on its side
	})
	if _, err := g.Set("d", Rules{Proxies: []string{"http://u:pw@" + p.addr}, Allow: []string{"proxyonly.www"}}); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "proxyonly.www:80"}))
	if s := p.seen(); len(s) != 1 || s[0].Target != "proxyonly.www:80" || s[0].User != "u" {
		t.Fatalf("proxy saw %+v", s)
	}
	wantDenied(t, g, "d", proxy.Request{Target: "site.test:80"}, "allow list")
	// The loopback rule is for direct connections: through a proxy, "localhost" is the proxy's.
	for _, d := range fn.dialed() {
		if strings.HasPrefix(d, "203.0.113.5") && len(p.seen()) == 0 {
			t.Fatal("the gateway dialed the target itself")
		}
	}
}

func TestStickyFailoverAndRoundRobin(t *testing.T) {
	g, fn, _ := newGateway(t)
	viaEcho := func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		return fn.DialContext(ctx, "tcp", "203.0.113.5:80")
	}
	a, b := startProxy(t, viaEcho), startProxy(t, viaEcho)
	dead := "127.0.0.1:1" // nothing listens there
	// Round robin starts at the dead proxy, so the first connection has to fail over; after
	// that the dead one is tried last.
	if _, err := g.Set("d", Rules{Proxies: []string{"http://" + dead, "http://" + a.addr}, Rotate: RotateRoundRobin}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "site.test:80"}))
	}
	if len(a.seen()) != 3 {
		t.Fatalf("the live proxy carried %d of 3", len(a.seen()))
	}
	if h := g.ProxyHealth(); len(h) != 1 {
		t.Fatalf("health: %v", h)
	}

	if _, err := g.Set("d", Rules{Proxies: []string{"http://" + a.addr, "http://" + b.addr}, Rotate: "round-robin"}); err != nil {
		t.Fatal(err)
	}
	before := len(a.seen())
	for range 4 {
		roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "site.test:80"}))
	}
	if len(a.seen())-before != 2 || len(b.seen()) != 2 {
		t.Fatalf("round robin split %d/%d, want 2/2", len(a.seen())-before, len(b.seen()))
	}

	// Sticky sends one desktop to one proxy every time.
	if _, err := g.Set("e", Rules{Proxies: []string{"http://" + a.addr, "http://" + b.addr}}); err != nil {
		t.Fatal(err)
	}
	na, nb := len(a.seen()), len(b.seen())
	for range 4 {
		roundTrip(t, connectOK(t, g, "e", proxy.Request{Target: "site.test:80"}))
	}
	if da, db := len(a.seen())-na, len(b.seen())-nb; !(da == 4 && db == 0 || da == 0 && db == 4) {
		t.Fatalf("sticky split %d/%d", da, db)
	}
}

func TestARefusingProxyIsNotSkipped(t *testing.T) {
	g, _, _ := newGateway(t)
	refuser := startProxy(t, func(context.Context, proxy.Request) (net.Conn, error) {
		return nil, &proxy.DeniedError{Reason: "site blocked upstream"}
	})
	other := startProxy(t, nil)
	if _, err := g.Set("d", Rules{Proxies: []string{"http://" + refuser.addr, "http://" + other.addr}, Rotate: RotateRoundRobin}); err != nil {
		t.Fatal(err)
	}
	_, err := g.Connect(ctx5s(t), "d", proxy.Request{Target: "site.test:80"})
	var pe *ProxyError
	if !errors.As(err, &pe) || len(other.seen()) != 0 {
		t.Fatalf("got %v; the other proxy saw %d", err, len(other.seen()))
	}
}

func TestRoutes(t *testing.T) {
	g, fn, _ := newGateway(t)
	viaEcho := func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		return fn.DialContext(ctx, "tcp", "203.0.113.5:80")
	}
	main, ctxProxy := startProxy(t, viaEcho), startProxy(t, viaEcho)
	_, err := g.Set("d", Rules{
		Proxies: []string{"http://" + main.addr},
		Routes:  map[string][]string{"ctx-1": {"socks5://" + ctxProxy.addr}, "plain": {"direct"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "site.test:80"}))
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "site.test:80", Route: "ctx-1"}))
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "site.test:80", User: "ctx-1"}))
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "site.test:80", Route: "plain"}))
	if len(main.seen()) != 1 || len(ctxProxy.seen()) != 2 {
		t.Fatalf("main carried %d, ctx-1 carried %d", len(main.seen()), len(ctxProxy.seen()))
	}
	wantDenied(t, g, "d", proxy.Request{Target: "site.test:80", Route: "nope"}, "no route")
	if _, err := g.Connect(ctx5s(t), "d", proxy.Request{Target: "site.test:80", User: "nope"}); !errors.Is(err, proxy.ErrLogin) {
		t.Fatalf("unknown login: %v", err)
	}
}

func TestFlowsAndTotals(t *testing.T) {
	g, _, _ := newGateway(t)
	g.FlowLog = 3
	for range 4 {
		roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "site.test:80"}))
	}
	wantDenied(t, g, "d", proxy.Request{Target: "sneaky.test:80"}, "loopback")
	open := connectOK(t, g, "d", proxy.Request{Target: "site.test:80"})
	defer open.Close()
	flows := g.Flows("d", 0)
	if len(flows) != 3 {
		t.Fatalf("%d flows kept, want 3", len(flows))
	}
	if !flows[0].Open || flows[0].Via != "direct" {
		t.Fatalf("newest flow: %+v", flows[0])
	}
	if !flows[1].Denied || flows[1].Error == "" {
		t.Fatalf("denied flow: %+v", flows[1])
	}
	if f := flows[2]; f.Open || f.Sent != int64(len("ping\n")) || f.Received != int64(len("hello\necho: ping\n")) {
		t.Fatalf("finished flow: %+v", f)
	}
	tot := g.Totals("d")
	if tot.Flows != 6 || tot.Denied != 1 || tot.Open != 1 || tot.Sent != 4*5 {
		t.Fatalf("totals: %+v", tot)
	}
	if got := g.Flows("d", 1); len(got) != 1 || got[0].ID != flows[0].ID {
		t.Fatalf("Flows(1): %+v", got)
	}
}

func TestRulesNormalizeAndRedact(t *testing.T) {
	r, err := Rules{
		Proxies: []string{"user:secret@proxy.test:3128", "direct"},
		Rotate:  "RR",
		Routes:  map[string][]string{"c1": {"socks5h://p.test"}},
		Allow:   []string{"*.Example.COM.", "10.0.0.7/8", "example.com"},
	}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(r.Proxies, ",") != "http://user:secret@proxy.test:3128" || r.Rotate != RotateRoundRobin ||
		r.Routes["c1"][0] != "socks5://p.test:1080" || strings.Join(r.Allow, ",") != "10.0.0.0/8,example.com" {
		t.Fatalf("normalized: %+v", r)
	}
	red := r.Redacted()
	if strings.Contains(fmt.Sprint(red), "secret") || strings.Contains(r.Summary(), "secret") {
		t.Fatalf("a password shows: %+v / %s", red, r.Summary())
	}
	if r.Proxies[0] != "http://user:secret@proxy.test:3128" {
		t.Fatal("Redacted changed the original")
	}
	for _, bad := range []Rules{
		{Rotate: "random"}, {Proxies: []string{"ftp://x"}}, {Allow: []string{"10.0.0.0/99"}},
		{Routes: map[string][]string{"a b": nil}}, {Deny: []string{"user@host"}},
	} {
		if _, err := bad.Normalize(); err == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
}

func TestPersistAndLoad(t *testing.T) {
	store := FileStore{Path: filepath.Join(t.TempDir(), "sub", "egress.json")}
	g := &Gateway{Persist: store.Save}
	if _, err := g.Set("a", Rules{Proxies: []string{"http://u:p@h:1"}, Strict: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Set("b", Rules{}); err != nil {
		t.Fatal(err)
	}
	if err := g.Delete("b"); err != nil {
		t.Fatal(err)
	}
	all, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	g2 := &Gateway{}
	if err := g2.Load(all); err != nil {
		t.Fatal(err)
	}
	r, ok := g2.Rules("a")
	if !ok || !r.Strict || r.Proxies[0] != "http://u:p@h:1" {
		t.Fatalf("loaded %+v, %v", r, ok)
	}
	if _, ok := g2.Rules("b"); ok {
		t.Fatal("a deleted desktop came back")
	}
	// A failed save leaves the rules as they were.
	g.Persist = func(map[string]Rules) error { return errors.New("disk full") }
	if _, err := g.Set("a", Rules{}); err == nil {
		t.Fatal("Set succeeded although the save failed")
	}
	if r, _ := g.Rules("a"); !r.Strict {
		t.Fatal("the failed Set changed the rules")
	}
}

func TestMissingStoreIsEmpty(t *testing.T) {
	all, err := FileStore{Path: filepath.Join(t.TempDir(), "none.json")}.Load()
	if err != nil || len(all) != 0 {
		t.Fatalf("%v, %v", all, err)
	}
}

func TestUnsavedRoutes(t *testing.T) {
	g, fn, _ := newGateway(t)
	p := startProxy(t, func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		return fn.DialContext(ctx, "tcp", "203.0.113.5:80")
	})
	saved := 0
	g.Persist = func(map[string]Rules) error { saved++; return nil }
	if _, err := g.Set("d", Rules{Routes: map[string][]string{"keep": nil}}); err != nil {
		t.Fatal(err)
	}
	remove, err := g.AddRoute("d", "ctx-1", []string{"http://u:pw@" + p.addr})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(g.RouteNames("d"), ","); got != "ctx-1,keep" {
		t.Fatalf("routes %q", got)
	}
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "site.test:80", Route: "ctx-1"}))
	if s := p.seen(); len(s) != 1 || s[0].User != "u" {
		t.Fatalf("proxy saw %+v", s)
	}
	if saved != 1 {
		t.Fatalf("an unsaved route was saved (%d saves)", saved)
	}
	remove()
	remove()
	wantDenied(t, g, "d", proxy.Request{Target: "site.test:80", Route: "ctx-1"}, "no route")
	if got := strings.Join(g.RouteNames("d"), ","); got != "keep" {
		t.Fatalf("routes after remove %q", got)
	}
}

func TestKeepSecrets(t *testing.T) {
	old, _ := Rules{Proxies: []string{"http://u:secret@h:1"}, Routes: map[string][]string{"r": {"socks5://v:pw2@s:1080"}}}.Normalize()
	shown := old.Redacted()
	shown.Strict = true
	back, err := shown.KeepSecrets(old)
	if err != nil {
		t.Fatal(err)
	}
	if back.Proxies[0] != "http://u:secret@h:1" || back.Routes["r"][0] != "socks5://v:pw2@s:1080" || !back.Strict {
		t.Fatalf("restored: %+v", back)
	}
	if _, err := (Rules{Proxies: []string{"http://other:****@h:1"}}).KeepSecrets(old); !errors.Is(err, ErrBadRules) {
		t.Fatalf("unknown hidden password: %v", err)
	}
	fresh, err := (Rules{Proxies: []string{"http://u:new@h:1"}}).KeepSecrets(old)
	if err != nil || fresh.Proxies[0] != "http://u:new@h:1" {
		t.Fatalf("a new password was replaced: %+v, %v", fresh, err)
	}
}

func TestBlockTrackers(t *testing.T) {
	g, _, _ := newGateway(t)
	// Not blocked until the desktop asks for it.
	g.Dialer.(*fakeNet).names["ads.doubleclick.net"] = []string{"203.0.113.5"}
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "ads.doubleclick.net:80"}))
	if _, err := g.Set("d", Rules{BlockTrackers: true}); err != nil {
		t.Fatal(err)
	}
	wantDenied(t, g, "d", proxy.Request{Target: "ads.doubleclick.net:80"}, "tracker block list")
	wantDenied(t, g, "d", proxy.Request{Target: "doubleclick.net:80"}, "tracker block list")
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "site.test:80"}))
	if s := (Rules{BlockTrackers: true}).Summary(); !strings.Contains(s, "trackers") {
		t.Fatalf("summary = %q", s)
	}
}

func TestIsTracker(t *testing.T) {
	for host, want := range map[string]bool{
		"doubleclick.net":                   true,
		"ad.doubleclick.net":                true,
		"AD.DoubleClick.NET.":               true,
		"ep1.adtrafficquality.google":       true,
		"securepubads.g.doubleclick.net":    true,
		"notdoubleclick.net":                false, // a lookalike is not a subdomain
		"doubleclick.net.example.com":       false,
		"example.com":                       false,
		"cdnjs.cloudflare.com":              false,
		"fonts.gstatic.com":                 false,
		"cdn.cookielaw.org":                 false, // consent tools stay reachable
		"fundingchoicesmessages.google.com": false,
		"www.googletagmanager.com":          false, // sites use it to run their own code
		"google.com":                        false,
		"":                                  false,
	} {
		if got := IsTracker(host); got != want {
			t.Errorf("IsTracker(%q) = %v, want %v", host, got, want)
		}
	}
	if n := TrackerCount(); n < 80 {
		t.Fatalf("the built-in list has %d hosts; was it embedded?", n)
	}
}

func TestBlockTrackersCNAMECloaking(t *testing.T) {
	g, fn, _ := newGateway(t)
	fn.names["metrics.example.test"] = []string{"203.0.113.5"}
	fn.names["hop.example.test"] = []string{"203.0.113.5"}
	fn.names["slow.example.test"] = []string{"203.0.113.5"}
	fn.cnames = map[string]string{
		"metrics.example.test": "edge.clean.test",
		"hop.example.test":     "mid.cdn.test",
		"mid.cdn.test":         "ads.doubleclick.net",
	}
	if _, err := g.Set("d", Rules{BlockTrackers: true}); err != nil {
		t.Fatal(err)
	}
	// A chain ending at a listed host is refused, naming both hosts.
	wantDenied(t, g, "d", proxy.Request{Target: "hop.example.test:80"}, "hop.example.test is an alias of ads.doubleclick.net")
	// Vendors that hide behind a first-party looking name: Adobe Analytics and Criteo.
	fn.names["smetrics.shop.test"] = []string{"203.0.113.5"}
	fn.names["track.shop.test"] = []string{"203.0.113.5"}
	fn.names["tt.omtrdc.net"] = []string{"203.0.113.5"}
	fn.cnames["smetrics.shop.test"] = "shop.test.102.122.2o7.net"
	fn.cnames["track.shop.test"] = "dnsdelegation.io"
	wantDenied(t, g, "d", proxy.Request{Target: "smetrics.shop.test:80"}, "smetrics.shop.test is an alias of shop.test.102.122.2o7.net")
	wantDenied(t, g, "d", proxy.Request{Target: "track.shop.test:80"}, "alias of dnsdelegation.io")
	// Asked for directly, an Adobe host is not refused: only the disguised use is.
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "tt.omtrdc.net:80"}))
	// A clean alias and a plain name pass.
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "metrics.example.test:80"}))
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "site.test:80"}))

	// Results are cached: a repeat adds no lookup.
	fn.mu.Lock()
	before := fn.cnameCalls
	fn.mu.Unlock()
	wantDenied(t, g, "d", proxy.Request{Target: "hop.example.test:80"}, "alias of")
	fn.mu.Lock()
	after := fn.cnameCalls
	fn.mu.Unlock()
	if after != before {
		t.Fatalf("repeat connection did a CNAME lookup (%d -> %d)", before, after)
	}

	// Lookup failure and timeout allow the connection.
	fn.mu.Lock()
	fn.cnameErr = true
	fn.mu.Unlock()
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "other.test:80"}))
	fn.mu.Lock()
	fn.cnameErr, fn.cnameSlow = false, true
	fn.mu.Unlock()
	start := time.Now()
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "slow.example.test:80"}))
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("slow CNAME lookup took %v", d)
	}

	// Without BlockTrackers no CNAME lookup is made.
	fn.mu.Lock()
	fn.cnameSlow = false
	before = fn.cnameCalls
	fn.mu.Unlock()
	if _, err := g.Set("e", Rules{}); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, connectOK(t, g, "e", proxy.Request{Target: "hop.example.test:80"}))
	fn.mu.Lock()
	defer fn.mu.Unlock()
	if fn.cnameCalls != before {
		t.Fatal("CNAME lookup made without BlockTrackers")
	}
}
