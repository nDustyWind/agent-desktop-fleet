package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress/proxy"
)

func TestParseUpstream(t *testing.T) {
	for _, c := range []struct {
		in, want, url string
		err           bool
	}{
		{in: "", want: "direct", url: "direct"},
		{in: "direct", want: "direct", url: "direct"},
		{in: "proxy.example:3128", want: "http://proxy.example:3128", url: "http://proxy.example:3128"},
		{in: "http://u:p%40ss@proxy.example", want: "http://u:****@proxy.example:80", url: "http://u:p%40ss@proxy.example:80"},
		{in: "https://proxy.example", want: "https://proxy.example:443", url: "https://proxy.example:443"},
		{in: "socks5h://u@10.0.0.1", want: "socks5://u@10.0.0.1:1080", url: "socks5://u@10.0.0.1:1080"},
		{in: "SOCKS5://[::1]:9050", want: "socks5://[::1]:9050", url: "socks5://[::1]:9050"},
		{in: "ftp://x", err: true},
		{in: "http://", err: true},
	} {
		u, err := ParseUpstream(c.in)
		if c.err {
			if !errors.Is(err, ErrBadProxy) {
				t.Errorf("ParseUpstream(%q): err %v, want ErrBadProxy", c.in, err)
			}
			continue
		}
		if err != nil || u.String() != c.want || u.URL() != c.url {
			t.Errorf("ParseUpstream(%q) = %s / %s, %v; want %s / %s", c.in, u, u.URL(), err, c.want, c.url)
		}
	}
	u, _ := ParseUpstream("http://user:secret@h:1")
	if u.User != "user" || u.Password != "secret" || !u.HasAuth {
		t.Fatalf("login: %+v", u)
	}
}

func TestRedact(t *testing.T) {
	for in, want := range map[string]string{
		"http://u:secret@h:1":    "http://u:****@h:1",
		"ftp://u:secret@h":       "ftp://u:****@h", // does not parse as a proxy; still hidden
		"socks5://h:1080":        "socks5://h:1080",
		"http://u:se:cr@et@h:80": "http://u:****@h:80",
	} {
		if got := Redact(in); got != want || strings.Contains(got, "secret") {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}

// echoServer answers each line with "echo: " and the line, and starts with a greeting so a
// client can see bytes the target sends before it writes anything.
func echoServer(t *testing.T) string {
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

// proxy runs a local Server that dials directly, except where connect says otherwise, and
// records the requests it saw.
type testProxy struct {
	addr string
	mu   sync.Mutex
	reqs []proxy.Request
}

func (p *testProxy) seen() []proxy.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]proxy.Request(nil), p.reqs...)
}

func startProxy(t *testing.T, connect proxy.ConnectFunc) *testProxy {
	t.Helper()
	if connect == nil {
		connect = func(ctx context.Context, r proxy.Request) (net.Conn, error) { return Dial(ctx, nil, Direct, r.Target) }
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &testProxy{addr: l.Addr().String()}
	s := &proxy.Server{Connect: func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		p.mu.Lock()
		p.reqs = append(p.reqs, r)
		p.mu.Unlock()
		return connect(ctx, r)
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Serve(ctx, l); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return p
}

func roundTrip(t *testing.T, c net.Conn) {
	t.Helper()
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(c)
	if line, err := br.ReadString('\n'); err != nil || line != "hello\n" {
		t.Fatalf("greeting %q, %v", line, err)
	}
	io.WriteString(c, "ping\n")
	if line, err := br.ReadString('\n'); err != nil || line != "echo: ping\n" {
		t.Fatalf("reply %q, %v", line, err)
	}
}

func ctx5s(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestDialThroughEachKindOfProxy(t *testing.T) {
	target := echoServer(t)
	p := startProxy(t, nil)
	for _, raw := range []string{"direct", "http://" + p.addr, "http://u:pw@" + p.addr, "socks5://" + p.addr, "socks5://u:pw@" + p.addr} {
		t.Run(raw, func(t *testing.T) {
			u, err := ParseUpstream(raw)
			if err != nil {
				t.Fatal(err)
			}
			c, err := Dial(ctx5s(t), nil, u, target)
			if err != nil {
				t.Fatal(err)
			}
			roundTrip(t, c)
		})
	}
	var logins []string
	for _, r := range p.seen() {
		if r.Target != target {
			t.Errorf("proxy saw target %q, want %q", r.Target, target)
		}
		logins = append(logins, r.User+":"+r.Password)
	}
	if strings.Join(logins, ",") != ":,u:pw,:,u:pw" {
		t.Fatalf("logins the proxy saw: %q", logins)
	}
}

func TestHostNamesReachTheProxyUnresolved(t *testing.T) {
	target := echoServer(t)
	_, port, _ := net.SplitHostPort(target)
	p := startProxy(t, func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		return Dial(ctx, nil, Direct, target) // the name is fake: only the proxy knows it
	})
	for _, scheme := range []string{"http", "socks5"} {
		u, _ := ParseUpstream(scheme + "://" + p.addr)
		c, err := Dial(ctx5s(t), nil, u, "only-the-proxy-knows.invalid:"+port)
		if err != nil {
			t.Fatalf("%s: %v", scheme, err)
		}
		roundTrip(t, c)
	}
	for _, r := range p.seen() {
		if r.Target != "only-the-proxy-knows.invalid:"+port {
			t.Fatalf("proxy saw %q", r.Target)
		}
	}
}

func TestDialThroughHTTPSProxy(t *testing.T) {
	target := echoServer(t)
	p := startProxy(t, nil)
	// A TLS front for the local proxy, trusted for this test only.
	ts := httptest.NewUnstartedServer(nil)
	ts.StartTLS()
	cert := ts.TLS.Certificates[0]
	pool := ts.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	ts.Close()
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				up, err := net.Dial("tcp", p.addr)
				if err != nil {
					c.Close()
					return
				}
				proxy.Pipe(c, up)
				c.Close()
				up.Close()
			}()
		}
	}()
	old := proxyTLS
	proxyTLS = func(string) *tls.Config { return &tls.Config{RootCAs: pool, ServerName: "example.com"} }
	defer func() { proxyTLS = old }()
	u, _ := ParseUpstream("https://u:pw@" + l.Addr().String())
	c, err := Dial(ctx5s(t), nil, u, target)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c)
	if s := p.seen(); len(s) != 1 || s[0].User != "u" || s[0].Password != "pw" {
		t.Fatalf("proxy saw %+v", s)
	}
}

func TestRefusalsAreReportedAsSuch(t *testing.T) {
	p := startProxy(t, func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		if r.User != "" && r.User != "good" {
			return nil, proxy.ErrLogin
		}
		return nil, &proxy.DeniedError{Reason: "no"}
	})
	cases := []struct {
		raw  string
		auth bool
	}{
		{"http://" + p.addr, false},
		{"http://bad:x@" + p.addr, true},
		{"socks5://" + p.addr, false},
	}
	for _, c := range cases {
		u, _ := ParseUpstream(c.raw)
		_, err := Dial(ctx5s(t), nil, u, "example.com:443")
		var pe *ProxyError
		if !errors.As(err, &pe) || pe.Auth != c.auth {
			t.Errorf("%s: got %v, want a ProxyError with Auth=%v", c.raw, err, c.auth)
		}
		if strings.Contains(fmtErr(err), ":x@") {
			t.Errorf("%s: the error shows the password: %v", c.raw, err)
		}
	}
}

func fmtErr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestAProxyThatSaysNothingDoesNotHang(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			defer c.Close() // accept, then stay silent
		}
	}()
	for _, scheme := range []string{"http", "socks5"} {
		u, _ := ParseUpstream(scheme + "://" + l.Addr().String())
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		start := time.Now()
		_, err := Dial(ctx, nil, u, "example.com:443")
		cancel()
		if err == nil || time.Since(start) > 3*time.Second {
			t.Fatalf("%s: err %v after %s", scheme, err, time.Since(start))
		}
	}
}

func TestPlainHTTPRequestsAreForwarded(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("the proxy login reached the site")
		}
		io.WriteString(w, "path="+r.URL.Path)
	}))
	defer origin.Close()
	p := startProxy(t, nil)
	pu, _ := url.Parse("http://u:pw@" + p.addr)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: 5 * time.Second}
	resp, err := client.Get(origin.URL + "/a/b")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "path=/a/b" {
		t.Fatalf("body %q", body)
	}
	if s := p.seen(); len(s) != 1 || s[0].User != "u" || s[0].Target != strings.TrimPrefix(origin.URL, "http://") {
		t.Fatalf("proxy saw %+v", s)
	}
}

func TestHTTPProxyAnswers407ForAnUnknownLogin(t *testing.T) {
	p := startProxy(t, func(context.Context, proxy.Request) (net.Conn, error) { return nil, proxy.ErrLogin })
	c, err := net.Dial("tcp", p.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusProxyAuthRequired || resp.Header.Get("Proxy-Authenticate") == "" {
		t.Fatalf("status %d, Proxy-Authenticate %q", resp.StatusCode, resp.Header.Get("Proxy-Authenticate"))
	}
}

func TestLargeTransferThroughTheProxy(t *testing.T) {
	const size = 8 << 20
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
		n, _ := io.Copy(io.Discard, c) // read the upload, then send it back as a count of zeros
		io.CopyN(c, zeros{}, n)
		c.Close()
	}()
	p := startProxy(t, nil)
	u, _ := ParseUpstream("socks5://" + p.addr)
	c, err := Dial(ctx5s(t), nil, u, l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	go func() {
		io.CopyN(c, zeros{}, size)
		c.(*net.TCPConn).CloseWrite() // half-close: the server must still be able to answer
	}()
	n, err := io.Copy(io.Discard, c)
	if err != nil || n != size {
		t.Fatalf("got %d bytes back, %v; want %d", n, err, size)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
