package browser

import (
	"context"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress/proxy"
)

func serveProxy(t *testing.T, connect proxy.ConnectFunc) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { (&proxy.Server{Connect: connect}).Serve(ctx, l); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return l.Addr().String()
}

// A context's proxy can be taken over by ContextProxy, as the egress gateway does: Chromium
// then talks to a route port with no login, and the login is used on the host side only.
func TestContextProxyHookKeepsTheLoginOutOfTheBrowser(t *testing.T) {
	srv := site(t)
	siteAddr := strings.TrimPrefix(srv.URL, "http://")
	var upstreamHits atomic.Int32
	upstream := serveProxy(t, func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		if r.User != "user" || r.Password != "secret" {
			return nil, proxy.ErrLogin
		}
		upstreamHits.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, "tcp", siteAddr) // the upstream resolves the made-up name
	})
	var mu sync.Mutex
	var routeLogins []string
	var released atomic.Int32
	var gotKey, gotURL string

	m := directManager(t)
	m.opts.ContextProxy = func(ctx context.Context, desktop, key, proxyURL string) (string, func(), error) {
		gotKey, gotURL = key, proxyURL
		up, err := egress.ParseUpstream(proxyURL)
		if err != nil {
			return "", nil, err
		}
		route := serveProxy(t, func(ctx context.Context, r proxy.Request) (net.Conn, error) {
			mu.Lock()
			routeLogins = append(routeLogins, r.User)
			mu.Unlock()
			return egress.Dial(ctx, nil, up, r.Target)
		})
		return "http://" + route, func() { released.Add(1) }, nil
	}
	ctx := context.Background()
	pu := url.URL{Scheme: "http", User: url.UserPassword("user", "secret"), Host: upstream}
	tab, err := m.Open(ctx, "d", OpenRequest{URL: "http://shop.adf-test.invalid/item3", NewContext: &ContextRequest{Proxy: pu.String()}})
	if err != nil {
		t.Fatal(err)
	}
	if tab.Title != "Page /item3" || upstreamHits.Load() == 0 {
		t.Fatalf("tab %+v, %d upstream connections", tab, upstreamHits.Load())
	}
	if !strings.HasPrefix(gotKey, "ctx-") || gotURL != pu.String() {
		t.Fatalf("hook got key %q, url %q", gotKey, gotURL)
	}
	mu.Lock()
	for _, l := range routeLogins {
		if l != "" {
			t.Fatalf("Chromium sent a login to the route port: %q", l)
		}
	}
	mu.Unlock()
	list, _ := m.Contexts(ctx, "d")
	for _, c := range list {
		if strings.Contains(c.Proxy, "secret") {
			t.Fatalf("listing shows the password: %+v", c)
		}
	}
	// The tab's context was made for it, so closing the tab closes the context and gives
	// the route back.
	if err := m.CloseTab(ctx, "d", tab.ID); err != nil {
		t.Fatal(err)
	}
	if released.Load() != 1 {
		t.Fatalf("route released %d times, want 1", released.Load())
	}
}
