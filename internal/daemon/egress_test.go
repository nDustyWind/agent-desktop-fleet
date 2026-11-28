package daemon

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agent"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentclient"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress/proxy"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
)

// greeter is a site: it says hello and echoes one line.
func greeter(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.WriteString(c, "hello\n")
				if line, err := bufio.NewReader(c).ReadString('\n'); err == nil {
					io.WriteString(c, "echo: "+line)
				}
			}()
		}
	}()
	return l.Addr().String()
}

// upstreamProxy needs the login user:secret and sends every connection to target.
func upstreamProxy(t *testing.T, target string) (addr string, logins func() []string) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []string
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = (&proxy.Server{Connect: func(ctx context.Context, r proxy.Request) (net.Conn, error) {
			mu.Lock()
			seen = append(seen, r.User+":"+r.Password)
			mu.Unlock()
			if r.User != "user" || r.Password != "secret" {
				return nil, proxy.ErrLogin
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", target)
		}}).Serve(ctx, l)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return l.Addr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// allowListLog records the runtime allow-list changes, and can refuse the first live one
// the way smolvm does for a machine started without a list.
type allowListLog struct {
	mu        sync.Mutex
	calls     []string
	refuseOne bool
}

func (a *allowListLog) set(_ context.Context, machine string, allowAll bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	what := "loopback-only"
	if allowAll {
		what = "all"
	}
	a.calls = append(a.calls, machine+" "+what)
	if a.refuseOne && !allowAll {
		a.refuseOne = false
		return errors.New("machine was not started with an allow list")
	}
	return nil
}

func (a *allowListLog) log() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return strings.Join(a.calls, ", ")
}

func agentDialer() agentclient.Dialer {
	return func(_ context.Context, machine string) (io.ReadWriteCloser, error) {
		h2aR, h2aW := io.Pipe()
		a2hR, a2hW := io.Pipe()
		go func() {
			_ = agent.Serve(context.Background(), h2aR, a2hW, agent.Options{Capture: solidScreen{},
				Exec: func(context.Context, []string, []string, []byte) ([]byte, []byte, int, error) {
					return nil, nil, 0, nil
				}})
			_ = a2hW.Close()
		}()
		return pipeConnForTest{Reader: a2hR, Writer: h2aW, closers: []io.Closer{h2aW, a2hR}}, nil
	}
}

// fromDesktop connects to target the way an app in the desktop does: through its local proxy.
func fromDesktop(t *testing.T, localProxy, target string) error {
	t.Helper()
	u, err := egress.ParseUpstream("socks5://" + localProxy)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := egress.Dial(ctx, nil, u, target)
	if err != nil {
		return err
	}
	defer c.Close()
	br := bufio.NewReader(c)
	if l, _ := br.ReadString('\n'); l != "hello\n" {
		t.Fatalf("greeting %q", l)
	}
	io.WriteString(c, "ping\n")
	if l, _ := br.ReadString('\n'); l != "echo: ping\n" {
		t.Fatalf("echo %q", l)
	}
	return nil
}

func TestEgressThroughTheDaemon(t *testing.T) {
	site := greeter(t)
	up, logins := upstreamProxy(t, site)
	rt := newRuntime()
	m := testManager(rt)
	pool := &agentclient.Pool{Dial: agentDialer()}
	gw := &egress.Gateway{}
	al := &allowListLog{refuseOne: true}
	eg := NewEgress(m, pool, gw, al.set, nil)
	eg.ProxyListen = "127.0.0.1:0"
	c := startDaemonWith(t, Config{Manager: m, Pool: pool, Egress: eg})
	ctx := context.Background()
	if _, err := c.CreateDesktop(ctx, "e"); err != nil {
		t.Fatal(err)
	}

	// No rules: no local proxy, and the status says so.
	st, err := c.EgressStatus(ctx, "e")
	if err != nil || st.Enabled || st.Proxy != "" {
		t.Fatalf("before: %+v, %v", st, err)
	}

	st, err = c.SetEgress(ctx, "e", egress.Rules{Proxies: []string{"http://user:secret@" + up}, Allow: []string{"site.test"}})
	if err != nil {
		t.Fatal(err)
	}
	if !st.Enabled || st.Proxy == "" || strings.Contains(st.Summary+strings.Join(st.Rules.Proxies, ""), "secret") {
		t.Fatalf("after set: %+v", st)
	}
	_, port, _ := net.SplitHostPort(site)
	if err := fromDesktop(t, st.Proxy, "site.test:"+port); err != nil {
		t.Fatalf("an app in the desktop could not get out: %v", err)
	}
	if err := fromDesktop(t, st.Proxy, "elsewhere.test:"+port); err == nil {
		t.Fatal("a destination off the allow list was reached")
	}
	if got := logins(); len(got) != 1 || got[0] != "user:secret" {
		t.Fatalf("the upstream saw logins %q", got)
	}
	flows, err := c.EgressFlows(ctx, "e", 10)
	if err != nil || len(flows) != 2 || !flows[0].Denied || flows[1].Via == "" || strings.Contains(flows[1].Via, "secret") {
		t.Fatalf("flows: %+v, %v", flows, err)
	}

	// Strict on a desktop started without an allow list: restarted once, then narrowed.
	st.Rules.Strict = true // the rules as shown, password hidden: SetEgress keeps the saved one
	st, err = c.SetEgress(ctx, "e", st.Rules)
	if err != nil {
		t.Fatal(err)
	}
	want := "adf-e loopback-only, adf-e all, adf-e loopback-only"
	if al.log() != want || !strings.Contains(st.Note, "restarted") {
		t.Fatalf("allow list calls %q (want %q), note %q", al.log(), want, st.Note)
	}
	calls := strings.Join(rt.Calls(), "\n")
	if !strings.Contains(calls, "stop adf-e") || !strings.Contains(calls, "start adf-e") {
		t.Fatalf("the desktop was not restarted: %s", calls)
	}
	// After the restart the agent reconnected and its proxy runs again, with the password.
	if err := fromDesktop(t, st.Proxy, "site.test:"+port); err != nil {
		t.Fatalf("after strict: %v", err)
	}

	// Strict off is live now.
	st.Rules.Strict = false
	if _, err := c.SetEgress(ctx, "e", st.Rules); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(al.log(), "adf-e all") {
		t.Fatalf("strict off: %q", al.log())
	}

	// Clearing stops the local proxy.
	addr := st.Proxy
	if err := c.ClearEgress(ctx, "e"); err != nil {
		t.Fatal(err)
	}
	if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		conn.Close()
		t.Fatal("the local proxy still listens after clear")
	}
	if _, ok := gw.Rules("e"); ok {
		t.Fatal("the gateway kept the rules")
	}

	// A deleted desktop takes its rules with it.
	if _, err := c.SetEgress(ctx, "e", egress.Rules{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "e"); err != nil {
		t.Fatal(err)
	}
	if _, ok := gw.Rules("e"); ok {
		t.Fatal("rules outlived their desktop")
	}
	if _, err := c.EgressStatus(ctx, "e"); !errors.Is(err, fleet.ErrNotFound) {
		t.Fatalf("status of a deleted desktop: %v", err)
	}
}

func TestBadEgressRulesAreRefused(t *testing.T) {
	rt := newRuntime()
	m := testManager(rt)
	pool := &agentclient.Pool{Dial: agentDialer()}
	eg := NewEgress(m, pool, &egress.Gateway{}, nil, nil)
	eg.ProxyListen = "127.0.0.1:0"
	c := startDaemonWith(t, Config{Manager: m, Pool: pool, Egress: eg})
	ctx := context.Background()
	if _, err := c.CreateDesktop(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SetEgress(ctx, "b", egress.Rules{Proxies: []string{"ftp://nope"}}); !errors.Is(err, egress.ErrBadProxy) {
		t.Fatalf("bad proxy: %v", err)
	}
	if _, err := c.SetEgress(ctx, "b", egress.Rules{Strict: true}); err == nil || !strings.Contains(err.Error(), "allow lists") {
		t.Fatalf("strict without allow lists: %v", err)
	}
	if _, err := c.SetEgress(ctx, "nobody", egress.Rules{}); !errors.Is(err, fleet.ErrNotFound) {
		t.Fatalf("unknown desktop: %v", err)
	}
}
