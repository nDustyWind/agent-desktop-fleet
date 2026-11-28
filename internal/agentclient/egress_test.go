package agentclient

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agent"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress/proxy"
)

// echoTarget greets, then echoes each line, like a site the desktop talks to.
func echoTarget(t *testing.T) string {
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
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					io.WriteString(c, "echo: "+sc.Text()+"\n")
				}
			}()
		}
	}()
	return l.Addr().String()
}

// withEgress starts an agent whose local proxy goes through opener on the host side.
func withEgress(t *testing.T, opener Opener) (c *Client, proxyAddr string) {
	t.Helper()
	c, stop := startAgent(t, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}})
	t.Cleanup(stop)
	c.SetOpener(opener)
	res, err := c.Egress(ctx, agentproto.EgressParams{Enabled: true, Listen: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	return c, res.Listen
}

func direct(ctx context.Context, r proxy.Request) (net.Conn, error) {
	return egress.Dial(ctx, nil, egress.Direct, r.Target)
}

func TestDesktopAppReachesTheNetworkThroughTheHost(t *testing.T) {
	target := echoTarget(t)
	var mu sync.Mutex
	var seen []proxy.Request
	_, addr := withEgress(t, func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		mu.Lock()
		seen = append(seen, r)
		mu.Unlock()
		return direct(ctx, r)
	})
	for _, scheme := range []string{"socks5://route-a:pw@", "http://route-b:pw@"} {
		u, _ := egress.ParseUpstream(scheme + addr)
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		conn, err := egress.Dial(cctx, nil, u, target)
		cancel()
		if err != nil {
			t.Fatalf("%s: %v", scheme, err)
		}
		br := bufio.NewReader(conn)
		if l, _ := br.ReadString('\n'); l != "hello\n" {
			t.Fatalf("%s: greeting %q", scheme, l)
		}
		io.WriteString(conn, "ping\n")
		if l, _ := br.ReadString('\n'); l != "echo: ping\n" {
			t.Fatalf("%s: reply %q", scheme, l)
		}
		conn.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0].User != "route-a" || seen[1].User != "route-b" || seen[0].Target != target {
		t.Fatalf("the host saw %+v", seen)
	}
}

func TestDesktopAppSeesRefusals(t *testing.T) {
	_, addr := withEgress(t, func(_ context.Context, r proxy.Request) (net.Conn, error) {
		if r.User == "nobody" {
			return nil, proxy.ErrLogin
		}
		return nil, &proxy.DeniedError{Reason: "example.com is not allowed"}
	})
	pu, _ := url.Parse("http://" + addr)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: 5 * time.Second}
	resp, err := client.Get("http://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(resp.Header.Get("X-Adf-Egress"), "not allowed") {
		t.Fatalf("status %d, %q", resp.StatusCode, resp.Header.Get("X-Adf-Egress"))
	}
	u, _ := egress.ParseUpstream("http://nobody:x@" + addr)
	_, err = egress.Dial(ctx, nil, u, "example.com:443")
	var pe *egress.ProxyError
	if !errors.As(err, &pe) || !pe.Auth {
		t.Fatalf("got %v, want a login refusal", err)
	}
}

func TestEgressWithoutAnOpenerIsRefused(t *testing.T) {
	_, addr := withEgress(t, nil)
	u, _ := egress.ParseUpstream("socks5://" + addr)
	if _, err := egress.Dial(ctx, nil, u, "example.com:443"); err == nil {
		t.Fatal("a connection went out with no egress set up")
	}
}

// A large upload with a half-close, answered after it: the channel must carry the end of
// one direction without ending the other.
func TestHalfCloseThroughTheAgent(t *testing.T) {
	const size = 6 << 20
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		n, _ := io.Copy(io.Discard, c)
		io.CopyN(c, zeroReader{}, n)
		c.Close()
	}()
	c, addr := withEgress(t, direct)
	u, _ := egress.ParseUpstream("socks5://" + addr)
	conn, err := egress.Dial(ctx, nil, u, l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	go func() {
		io.CopyN(conn, zeroReader{}, size)
		conn.(*net.TCPConn).CloseWrite()
	}()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	n, err := io.Copy(io.Discard, conn)
	if err != nil || n != size {
		t.Fatalf("got %d bytes back, %v; want %d", n, err, size)
	}
	deadline := time.Now().Add(5 * time.Second)
	for c.Tunnels() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if c.Tunnels() != 0 {
		t.Fatalf("%d channels left open", c.Tunnels())
	}
}

func TestStoppingEgressClosesTheProxy(t *testing.T) {
	c, addr := withEgress(t, direct)
	if _, err := c.Egress(ctx, agentproto.EgressParams{}); err != nil {
		t.Fatal(err)
	}
	if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		conn.Close()
		t.Fatal("the local proxy still listens")
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestRoutePortsTagTheirConnections(t *testing.T) {
	target := echoTarget(t)
	var mu sync.Mutex
	routes := map[string]bool{}
	c, _ := withEgress(t, func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		mu.Lock()
		routes[r.Route] = true
		mu.Unlock()
		return direct(ctx, r)
	})
	res, err := c.Egress(ctx, agentproto.EgressParams{Enabled: true, Listen: "127.0.0.1:0", Routes: []string{"ctx-a", "ctx-b"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Routes) != 2 || res.Routes["ctx-a"] == "" || res.Routes["ctx-a"] == res.Routes["ctx-b"] {
		t.Fatalf("routes: %+v", res)
	}
	for _, name := range []string{"ctx-a", "ctx-b"} {
		u, _ := egress.ParseUpstream("http://" + res.Routes[name])
		conn, err := egress.Dial(ctx, nil, u, target)
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
	}
	// Dropping a route closes its port and keeps the others.
	res2, err := c.Egress(ctx, agentproto.EgressParams{Enabled: true, Listen: "127.0.0.1:0", Routes: []string{"ctx-a"}})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Routes["ctx-a"] != res.Routes["ctx-a"] || len(res2.Routes) != 1 {
		t.Fatalf("after dropping ctx-b: %+v (was %+v)", res2, res)
	}
	if conn, err := net.DialTimeout("tcp", res.Routes["ctx-b"], time.Second); err == nil {
		conn.Close()
		t.Fatal("the dropped route still listens")
	}
	mu.Lock()
	defer mu.Unlock()
	if !routes["ctx-a"] || !routes["ctx-b"] || routes[""] {
		t.Fatalf("routes the host saw: %v", routes)
	}
}

func TestCommandsGetTheProxyWhileEgressIsOn(t *testing.T) {
	c, addr := withEgress(t, direct)
	out, err := c.Exec(ctx, nil, "env")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "HTTPS_PROXY=http://"+addr) || !strings.Contains(string(out), "ALL_PROXY=socks5h://"+addr) {
		t.Fatalf("env: %s", out)
	}
	if _, err := c.Egress(ctx, agentproto.EgressParams{}); err != nil {
		t.Fatal(err)
	}
	out, _ = c.Exec(ctx, nil, "env")
	if strings.Contains(string(out), "PROXY") {
		t.Fatalf("proxy env after egress stopped: %s", out)
	}
}
