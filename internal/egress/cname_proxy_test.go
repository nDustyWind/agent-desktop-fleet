package egress

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress/proxy"
)

// fakeDoH is a DoH JSON server that answers from fn.cnames and records what it was asked.
type fakeDoH struct {
	srv   *httptest.Server
	mu    sync.Mutex
	asked []string // the query strings seen
	uas   []string
	fail  bool
	slow  chan struct{} // closed on cleanup; requests wait on it when slowOn
	slowO bool
}

func startFakeDoH(t *testing.T, fn *fakeNet) *fakeDoH {
	t.Helper()
	d := &fakeDoH{slow: make(chan struct{})}
	d.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.asked = append(d.asked, r.URL.RawQuery)
		d.uas = append(d.uas, r.Header.Get("User-Agent"))
		fail, slow := d.fail, d.slowO
		d.mu.Unlock()
		if slow {
			select {
			case <-d.slow:
			case <-r.Context().Done():
			}
			return
		}
		if fail {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		type rr struct {
			Name string `json:"name"`
			Type int    `json:"type"`
			Data string `json:"data"`
		}
		var ans []rr
		fn.mu.Lock()
		cur := r.URL.Query().Get("name")
		for i := 0; i < 10; i++ {
			next, ok := fn.cnames[cur]
			if !ok {
				break
			}
			ans = append(ans, rr{cur + ".", 5, next + "."})
			cur = next
		}
		fn.mu.Unlock()
		ans = append(ans, rr{cur + ".", 1, "203.0.113.5"})
		w.Header().Set("Content-Type", "application/dns-json")
		_ = json.NewEncoder(w).Encode(map[string]any{"Status": 0, "Answer": ans})
	}))
	old := dohTLS
	dohTLS = &tls.Config{InsecureSkipVerify: true} // the test server's certificate is self-signed
	t.Cleanup(func() { dohTLS = old; close(d.slow); d.srv.Close() })
	return d
}

func (d *fakeDoH) queries() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.asked...)
}

func TestProxiedCNAMECheck(t *testing.T) {
	g, fn, _ := newGateway(t)
	fn.cnames = map[string]string{"smetrics.shop.test": "shop.test.102.122.2o7.net", "hop.example.test": "mid.cdn.test", "mid.cdn.test": "ads.doubleclick.net", "ok.example.test": "edge.clean.test"}
	doh := startFakeDoH(t, fn)
	dohAddr := doh.srv.Listener.Addr().String()
	p := startProxy(t, func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		if r.Target == "doh.test:443" {
			return fn.DialContext(ctx, "tcp", dohAddr)
		}
		return fn.DialContext(ctx, "tcp", "203.0.113.5:80")
	})
	via := "http://" + p.addr
	set := func(r Rules) {
		t.Helper()
		r.Proxies, r.BlockTrackers = []string{via}, true
		if _, err := g.Set("d", r); err != nil {
			t.Fatal(err)
		}
	}
	calls := func() int { fn.mu.Lock(); defer fn.mu.Unlock(); return fn.cnameCalls }
	sawDoH := func() bool {
		for _, r := range p.seen() {
			if r.Target == "doh.test:443" {
				return true
			}
		}
		return false
	}

	// Off (the default): a cloaked name goes through, and nothing is looked up anywhere.
	set(Rules{})
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "smetrics.shop.test:80"}))
	if calls() != 0 || len(doh.queries()) != 0 || sawDoH() {
		t.Fatal("a lookup was made with cname_check off")
	}

	// Local: refused, using the local resolver and no DoH.
	set(Rules{CNAMECheck: CNAMELocal})
	wantDenied(t, g, "d", proxy.Request{Target: "smetrics.shop.test:80"}, "smetrics.shop.test is an alias of shop.test.102.122.2o7.net")
	if calls() == 0 || len(doh.queries()) != 0 {
		t.Fatalf("local mode: %d local lookups, %d DoH queries", calls(), len(doh.queries()))
	}

	// DoH: the local resolver is never asked; the query goes through the proxy.
	g.mu.Lock()
	g.cnames = nil
	g.mu.Unlock()
	before := calls()
	set(Rules{CNAMECheck: CNAMEDoHMode, CNAMEDoH: "https://doh.test/dns-query"})
	wantDenied(t, g, "d", proxy.Request{Target: "hop.example.test:80"}, "hop.example.test is an alias of ads.doubleclick.net")
	if calls() != before {
		t.Fatal("doh mode asked the local resolver")
	}
	if !sawDoH() {
		t.Fatalf("the DoH query did not go through the proxy: %+v", p.seen())
	}
	qs := doh.queries()
	if len(qs) != 1 || !strings.Contains(qs[0], "name=hop.example.test") || strings.Count(qs[0], "&") != 1 {
		t.Fatalf("DoH queries %q: want exactly name and type", qs)
	}
	doh.mu.Lock()
	ua := doh.uas[0]
	doh.mu.Unlock()
	if ua != "" {
		t.Fatalf("user agent %q was sent", ua)
	}
	// A clean alias passes; a repeat of either needs no new query (cache).
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "ok.example.test:80"}))
	n := len(doh.queries())
	wantDenied(t, g, "d", proxy.Request{Target: "hop.example.test:80"}, "alias of")
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "ok.example.test:80"}))
	if len(doh.queries()) != n {
		t.Fatal("cached answers asked DoH again")
	}
	// An IP literal has no CNAME to check.
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "203.0.113.5:80"}))
	if len(doh.queries()) != n {
		t.Fatal("an IP literal was sent to DoH")
	}

	// A failing or hanging DoH server allows the connection.
	doh.mu.Lock()
	doh.fail = true
	doh.mu.Unlock()
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "fail.example.test:80"}))
	doh.mu.Lock()
	doh.fail, doh.slowO = false, true
	doh.mu.Unlock()
	start := time.Now()
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "slow.example.test:80"}))
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("slow DoH took %v", d)
	}
	// An endpoint the proxy answers with a non-TLS echo server also fails open.
	doh.mu.Lock()
	doh.slowO = false
	doh.mu.Unlock()
	set(Rules{CNAMECheck: CNAMEDoHMode, CNAMEDoH: "https://unreachable.test/dns-query"})
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "dead.example.test:80"}))
}

func TestCNAMECheckAndIPLiteralRules(t *testing.T) {
	bad := []Rules{
		{BlockTrackers: true, CNAMECheck: "remote"},
		{CNAMECheck: "local"},                                       // needs block_trackers
		{BlockTrackers: true, CNAMEDoH: "https://x.test/dns-query"}, // needs doh
		{BlockTrackers: true, CNAMECheck: "doh", CNAMEDoH: "http://x.test/dns-query"},
		{BlockTrackers: true, CNAMECheck: "doh", CNAMEDoH: "https://u:p@x.test/q"},
	}
	for _, r := range bad {
		if _, err := r.Normalize(); !errors.Is(err, ErrBadRules) {
			t.Errorf("%+v: got %v, want ErrBadRules", r, err)
		}
	}
	r, err := Rules{BlockTrackers: true, CNAMECheck: " DoH ", CNAMEDoH: "https://dns.example/resolve", BlockIPLiterals: true}.Normalize()
	if err != nil || r.CNAMECheck != "doh" {
		t.Fatalf("%+v, %v", r, err)
	}
	if s := r.Summary(); !strings.Contains(s, "cname check doh") || !strings.Contains(s, "bare IP") {
		t.Fatalf("summary %q", s)
	}
	if r, err = (Rules{BlockTrackers: true, CNAMECheck: "off"}).Normalize(); err != nil || r.CNAMECheck != "" {
		t.Fatalf("off: %+v, %v", r, err)
	}
	b, _ := json.Marshal(Rules{BlockTrackers: true, CNAMECheck: "local", BlockIPLiterals: true})
	var back Rules
	if err := json.Unmarshal(b, &back); err != nil || back.CNAMECheck != "local" || !back.BlockIPLiterals ||
		!strings.Contains(string(b), `"cname_check":"local"`) || !strings.Contains(string(b), `"block_ip_literals":true`) {
		t.Fatalf("%s -> %+v, %v", b, back, err)
	}
}

func TestBlockIPLiterals(t *testing.T) {
	g, fn, _ := newGateway(t)
	if _, err := g.Set("d", Rules{BlockIPLiterals: true}); err != nil {
		t.Fatal(err)
	}
	const why = "connections to bare IP addresses are blocked for this desktop"
	wantDenied(t, g, "d", proxy.Request{Target: "203.0.113.5:80"}, why)
	wantDenied(t, g, "d", proxy.Request{Target: "[2001:db8::1]:80"}, why)
	wantDenied(t, g, "d", proxy.Request{Target: "127.0.0.1:80"}, why)
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "site.test:80"})) // names are unaffected

	// An allow entry for the address or its range lets it through; a name entry does not.
	if _, err := g.Set("d", Rules{BlockIPLiterals: true, Allow: []string{"203.0.113.0/24", "site.test"}}); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "203.0.113.5:80"}))
	wantDenied(t, g, "d", proxy.Request{Target: "198.51.100.7:80"}, why)
	if _, err := g.Set("d", Rules{BlockIPLiterals: true, Allow: []string{"site.test"}}); err != nil {
		t.Fatal(err)
	}
	wantDenied(t, g, "d", proxy.Request{Target: "203.0.113.5:80"}, why)

	// Also through a proxy; and off by default.
	p := startProxy(t, func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		return fn.DialContext(ctx, "tcp", "203.0.113.5:80")
	})
	if _, err := g.Set("d", Rules{BlockIPLiterals: true, Proxies: []string{"http://" + p.addr}}); err != nil {
		t.Fatal(err)
	}
	wantDenied(t, g, "d", proxy.Request{Target: "203.0.113.5:80"}, why)
	if len(p.seen()) != 0 {
		t.Fatal("the proxy was asked for a blocked IP")
	}
	if _, err := g.Set("d", Rules{Proxies: []string{"http://" + p.addr}}); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, connectOK(t, g, "d", proxy.Request{Target: "203.0.113.5:80"}))
}
