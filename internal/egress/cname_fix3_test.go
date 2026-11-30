package egress

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress/proxy"
)

func targets(p *testProxy) []string {
	var out []string
	for _, r := range p.seen() {
		out = append(out, r.Target)
	}
	return out
}

// With round-robin, the DoH query and the connection use the same proxy: the name reaches
// one proxy only.
func TestDoHUsesTheConnectionsProxy(t *testing.T) {
	g, fn, _ := newGateway(t)
	doh := startFakeDoH(t, &fakeNet{})
	dohAddr := doh.srv.Listener.Addr().String()
	handler := func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		if r.Target == "doh.test:443" {
			return fn.DialContext(ctx, "tcp", dohAddr)
		}
		return fn.DialContext(ctx, "tcp", "203.0.113.5:80")
	}
	p1, p2 := startProxy(t, handler), startProxy(t, handler)
	if _, err := g.Set("d", Rules{
		Proxies: []string{"http://" + p1.addr, "http://" + p2.addr}, Rotate: RotateRoundRobin,
		BlockTrackers: true, CNAMECheck: CNAMEDoHMode, CNAMEDoH: "https://doh.test/dns-query",
	}); err != nil {
		t.Fatal(err)
	}
	for i, host := range []string{"a.example.test", "b.example.test", "c.example.test", "d.example.test"} {
		n1, n2 := len(p1.seen()), len(p2.seen())
		roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: host + ":80"}))
		d1, d2 := targets(p1)[n1:], targets(p2)[n2:]
		if len(d1) > 0 && len(d2) > 0 {
			t.Fatalf("connection %d: both proxies were used: %v and %v", i, d1, d2)
		}
		got := append(d1, d2...)
		if len(got) != 2 || got[0] != "doh.test:443" || got[1] != host+":80" {
			t.Fatalf("connection %d: proxy saw %v, want the DoH host then %s:80", i, got, host)
		}
	}
	if len(p1.seen()) == 0 || len(p2.seen()) == 0 {
		t.Fatal("round-robin did not rotate")
	}
}

// The cache is per mode and endpoint: one desktop's resolver cannot vouch for a name to
// another, and a failure in one mode does not suppress another's lookup.
func TestCNAMECacheIsPerModeAndEndpoint(t *testing.T) {
	g, fn, _ := newGateway(t)
	fn.cnames = map[string]string{"cloak.example.test": "ads.doubleclick.net"}
	clean := startFakeDoH(t, &fakeNet{}) // answers "no CNAME" for everything
	cleanAddr := clean.srv.Listener.Addr().String()
	p := startProxy(t, func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		if r.Target == "doh.test:443" {
			return fn.DialContext(ctx, "tcp", cleanAddr)
		}
		return fn.DialContext(ctx, "tcp", "203.0.113.5:80")
	})
	via := "http://" + p.addr
	set := func(desktop string, r Rules) {
		t.Helper()
		r.BlockTrackers = true
		if _, err := g.Set(desktop, r); err != nil {
			t.Fatal(err)
		}
	}
	set("a", Rules{Proxies: []string{via}, CNAMECheck: CNAMEDoHMode, CNAMEDoH: "https://doh.test/dns-query"})
	set("b", Rules{Proxies: []string{via}, CNAMECheck: CNAMELocal})
	set("c", Rules{}) // direct
	set("e", Rules{Proxies: []string{via}, CNAMECheck: CNAMEDoHMode, CNAMEDoH: "https://other.test/dns-query"})

	// A's hostile endpoint says clean ...
	roundTrip(t, connectOK(t, g, "a", proxy.Request{Target: "cloak.example.test:80"}))
	// ... which must not let B (local resolver) or the direct path skip the check.
	wantDenied(t, g, "b", proxy.Request{Target: "cloak.example.test:80"}, "alias of ads.doubleclick.net")
	wantDenied(t, g, "c", proxy.Request{Target: "cloak.example.test:80"}, "alias of ads.doubleclick.net")
	// A different endpoint gets its own entry (and its own query), not A's.
	n := len(clean.queries())
	// other.test is unreachable: fails open. The connection must be closed, or the proxy's
	// Serve waits for it forever when the test cleans up.
	if c, err := g.Connect(ctx5s(t), "e", proxy.Request{Target: "cloak.example.test:80"}); err == nil && c != nil {
		c.Close()
	}
	if len(clean.queries()) != n {
		t.Fatal("endpoint e used A's endpoint")
	}

	// A failed DoH lookup (cached as a failure) does not hide the name from a local lookup.
	fail := startFakeDoH(t, &fakeNet{})
	fail.mu.Lock()
	fail.fail = true
	fail.mu.Unlock()
	failAddr := fail.srv.Listener.Addr().String()
	p2 := startProxy(t, func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		if r.Target == "doh.test:443" {
			return fn.DialContext(ctx, "tcp", failAddr)
		}
		return fn.DialContext(ctx, "tcp", "203.0.113.5:80")
	})
	fn.mu.Lock()
	fn.cnames["other2.example.test"] = "ads.doubleclick.net"
	fn.mu.Unlock()
	set("f", Rules{Proxies: []string{"http://" + p2.addr}, CNAMECheck: CNAMEDoHMode, CNAMEDoH: "https://doh.test/dns-query"})
	roundTrip(t, connectOK(t, g, "f", proxy.Request{Target: "other2.example.test:80"})) // fails open
	wantDenied(t, g, "b", proxy.Request{Target: "other2.example.test:80"}, "alias of ads.doubleclick.net")
	wantDenied(t, g, "c", proxy.Request{Target: "other2.example.test:80"}, "alias of ads.doubleclick.net")
}

// A DoH endpoint that redirects is a failure; the redirect target is never contacted.
func TestDoHDoesNotFollowRedirects(t *testing.T) {
	g, fn, _ := newGateway(t)
	var second atomic.Int32
	s2 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		second.Add(1)
		w.Write([]byte(`{"Status":0}`))
	}))
	defer s2.Close()
	s1 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://doh2.test/dns-query?name=x&type=A", http.StatusFound)
	}))
	defer s1.Close()
	old := dohTLS
	dohTLS = &tls.Config{InsecureSkipVerify: true}
	defer func() { dohTLS = old }()
	p := startProxy(t, func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		switch r.Target {
		case "doh.test:443":
			return fn.DialContext(ctx, "tcp", s1.Listener.Addr().String())
		case "doh2.test:443":
			return fn.DialContext(ctx, "tcp", s2.Listener.Addr().String())
		}
		return fn.DialContext(ctx, "tcp", "203.0.113.5:80")
	})
	if _, err := g.Set("d", Rules{Proxies: []string{"http://" + p.addr}, BlockTrackers: true,
		CNAMECheck: CNAMEDoHMode, CNAMEDoH: "https://doh.test/dns-query"}); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "r.example.test:80"})) // fails open
	if second.Load() != 0 {
		t.Fatal("the redirect was followed")
	}
	for _, tg := range targets(p) {
		if tg == "doh2.test:443" {
			t.Fatal("the proxy was asked to reach the redirect target")
		}
	}
}

func TestNumericHost(t *testing.T) {
	yes := map[string]string{
		"0x7f000001":      "127.0.0.1",
		"0X7F000001":      "127.0.0.1",
		"2130706433":      "127.0.0.1",
		"017700000001":    "127.0.0.1",
		"127.1":           "127.0.0.1",
		"0177.0.0.1":      "127.0.0.1",
		"0x7f.1":          "127.0.0.1",
		"0x7f.0x0.0x0.01": "127.0.0.1",
		"1.2.3":           "1.2.0.3",
		"127.0.0.1.":      "127.0.0.1",
		"01.2.3.4":        "1.2.3.4",
		"0":               "0.0.0.0",
		"0x":              "0.0.0.0",
		"4294967295":      "255.255.255.255",
		"10.0.0x101":      "10.0.1.1",
	}
	for h, want := range yes {
		a, ok := numericHost(h)
		if !ok || a.String() != want {
			t.Errorf("%q: got %v, %v; want %s", h, a, ok, want)
		}
	}
	// Numeric spellings that name no address: still literals (never hostnames), no address.
	for _, h := range []string{"4294967296", "256.1", "1.2.3.4.5", "09", "0x100000000", "1.2.3.256", "08.1", "example.123", "1..2"} {
		if a, ok := numericHost(h); !ok || a.IsValid() {
			t.Errorf("%q: got %v, %v; want numeric without an address", h, a, ok)
		}
	}
	for _, h := range []string{"1password.com", "0x.example.com", "123abc.net", "1e3.example", "example.com", "a.1.b", "0xg", "1.2.3.4", "::1", "2001:db8::1", "site.test", "x1", "1x", "0x7f000001.example.com", "1-2.com", ""} {
		if a, ok := numericHost(h); ok {
			t.Errorf("%q: treated as a numeric literal (%v)", h, a)
		}
	}
}

func TestNumericHostsAreIPLiterals(t *testing.T) {
	g, fn, _ := newGateway(t)
	doh := startFakeDoH(t, &fakeNet{})
	dohAddr := doh.srv.Listener.Addr().String()
	p := startProxy(t, func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		if r.Target == "doh.test:443" {
			return fn.DialContext(ctx, "tcp", dohAddr)
		}
		return fn.DialContext(ctx, "tcp", "203.0.113.5:80")
	})
	via := []string{"http://" + p.addr}
	rules := func(block bool, allow ...string) Rules {
		return Rules{Proxies: via, BlockTrackers: true, CNAMECheck: CNAMEDoHMode, CNAMEDoH: "https://doh.test/dns-query",
			BlockIPLiterals: block, Allow: allow}
	}
	const why = "connections to bare IP addresses are blocked"
	forms := []string{"0x7f000001", "2130706433", "017700000001", "127.1", "0177.0.0.1", "1.2.3", "0x7f.0.0.1", "0xcb007105", "256.1", "1.2.3.4.5"}

	if _, err := g.Set("d", rules(true)); err != nil {
		t.Fatal(err)
	}
	for _, h := range forms {
		wantDenied(t, g, "d", proxy.Request{Target: h + ":80"}, why)
	}
	if len(p.seen()) != 0 || len(doh.queries()) != 0 {
		t.Fatalf("a numeric literal reached the proxy %v or DoH %v", targets(p), doh.queries())
	}

	// An allow entry matches the canonical address, not the spelling.
	if _, err := g.Set("d", rules(true, "203.0.113.5")); err != nil {
		t.Fatal(err)
	}
	wantDenied(t, g, "d", proxy.Request{Target: "0x7f000001:80"}, why)
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "0xcb007105:80"}))
	if got := targets(p); len(got) != 1 || got[0] != "203.0.113.5:80" {
		t.Fatalf("proxy saw %v, want the canonical address", got)
	}
	if len(doh.queries()) != 0 {
		t.Fatal("a numeric literal was sent to DoH")
	}

	// Off: unchanged, but still never a DoH query.
	if _, err := g.Set("d", rules(false)); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "0x7f000001:80"}))
	if len(doh.queries()) != 0 {
		t.Fatalf("with block_ip_literals off a numeric host went to DoH: %v", doh.queries())
	}
	if got := targets(p); got[len(got)-1] != "0x7f000001:80" {
		t.Fatalf("proxy saw %v", got)
	}
	// Names that merely look numeric are names.
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "1password.com:80"}))
	if q := doh.queries(); len(q) != 1 || !strings.Contains(q[0], "name=1password.com") {
		t.Fatalf("DoH queries %v", q)
	}
	if _, err := g.Set("d", rules(true)); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "0x.example.com:80"}))
}
