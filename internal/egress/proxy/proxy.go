// Package proxy is the local proxy that apps in a desktop point at: SOCKS5 and HTTP on one
// port. It decides nothing itself. Every connection is handed to a ConnectFunc, which in adf
// carries it to the host's egress gateway over the guest agent's connection, so rules and
// proxy logins stay on the host.
//
// It uses only net and net/textproto, not net/http, to keep the guest agent small.
package proxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Request is one connection an app asked for.
type Request struct {
	Target   string `json:"target"`          // host:port as the app named it; a name is not resolved here
	Route    string `json:"route,omitempty"` // the route port it came in on; "" is the main port
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
}

// ConnectFunc opens the connection for a request, or refuses it.
type ConnectFunc func(ctx context.Context, r Request) (net.Conn, error)

// DeniedError is a refusal by rule, as opposed to a failure to connect.
type DeniedError struct{ Reason string }

func (e *DeniedError) Error() string { return "blocked by the desktop's egress rules: " + e.Reason }

// ErrLogin means the login an app gave names no route. HTTP clients get a 407, so they can
// ask for another.
var ErrLogin = errors.New("unknown proxy login")

// Server speaks SOCKS5 and HTTP on one port. HTTP covers CONNECT (any TCP, such as HTTPS)
// and plain http:// requests in absolute form.
type Server struct {
	Connect ConnectFunc
	// Log, if set, receives one line per failed connection.
	Log func(format string, args ...any)

	wg sync.WaitGroup
}

// Serve accepts connections on l until ctx is done or l fails.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()
	defer s.wg.Wait()
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handle(ctx, conn)
		}()
	}
}

func (s *Server) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log(format, args...)
	}
}

// handshakeTimeout bounds how long a client may take to say where it wants to go, and how
// long opening that connection may take.
const handshakeTimeout = 30 * time.Second

func (s *Server) handle(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	br := bufio.NewReader(conn)
	first, err := br.Peek(1)
	if err != nil {
		return
	}
	if first[0] == socksVersion {
		s.socks(ctx, conn, br)
		return
	}
	s.http(ctx, conn, br)
}

func (s *Server) open(ctx context.Context, r Request) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	up, err := s.Connect(ctx, r)
	if err != nil {
		s.logf("egress: %s: %v", r.Target, err)
	}
	return up, err
}

// hopHeaders are dropped from plain requests: they are for the proxy, or for one hop.
var hopHeaders = []string{"Proxy-Authorization", "Proxy-Connection", "Proxy-Authenticate", "Connection", "Keep-Alive"}

func (s *Server) http(ctx context.Context, conn net.Conn, br *bufio.Reader) {
	tp := textproto.NewReader(br)
	line, err := tp.ReadLine()
	if err != nil {
		return
	}
	method, rest, ok1 := strings.Cut(line, " ")
	uri, proto, ok2 := strings.Cut(rest, " ")
	if !ok1 || !ok2 || !strings.HasPrefix(proto, "HTTP/1.") {
		writeStatus(conn, 400, "not an HTTP/1 request")
		return
	}
	hdr, err := tp.ReadMIMEHeader()
	if err != nil {
		writeStatus(conn, 400, "bad request headers")
		return
	}
	user, pass := proxyLogin(hdr.Get("Proxy-Authorization"))
	if method == "CONNECT" {
		if _, _, err := net.SplitHostPort(uri); err != nil {
			writeStatus(conn, 400, "CONNECT needs host:port")
			return
		}
		up, err := s.open(ctx, Request{Target: uri, User: user, Password: pass})
		if err != nil {
			writeStatus(conn, statusFor(err), err.Error())
			return
		}
		defer up.Close()
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
			return
		}
		_ = conn.SetDeadline(time.Time{})
		Pipe(&prefixConn{Conn: conn, r: br}, up)
		return
	}
	// A plain http:// request goes to its origin as one request, after which both sides
	// close: a client reusing the connection for another site must not reach this one.
	u, err := url.Parse(uri)
	if err != nil || u.Host == "" || !strings.EqualFold(u.Scheme, "http") {
		writeStatus(conn, 400, "send https through CONNECT; plain requests need an absolute http:// URL")
		return
	}
	target := u.Host
	if u.Port() == "" {
		target = net.JoinHostPort(u.Hostname(), "80")
	}
	up, err := s.open(ctx, Request{Target: target, User: user, Password: pass})
	if err != nil {
		writeStatus(conn, statusFor(err), err.Error())
		return
	}
	defer up.Close()
	var b strings.Builder
	path := u.RequestURI()
	fmt.Fprintf(&b, "%s %s %s\r\n", method, path, proto)
	for _, h := range hopHeaders {
		hdr.Del(h)
	}
	if hdr.Get("Host") == "" {
		hdr.Set("Host", u.Host)
	}
	for k, vs := range hdr {
		for _, v := range vs {
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
	}
	b.WriteString("Connection: close\r\n\r\n")
	if _, err := io.WriteString(up, b.String()); err != nil {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	Pipe(&prefixConn{Conn: conn, r: br}, up) // the body, if any, and then the response
}

func proxyLogin(h string) (user, pass string) {
	const prefix = "Basic "
	if len(h) < len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return "", ""
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(h[len(prefix):]))
	if err != nil {
		return "", ""
	}
	user, pass, _ = strings.Cut(string(raw), ":")
	return user, pass
}

// StatusFor is the HTTP status the local proxy answers when opening a connection fails.
func StatusFor(err error) int { return statusFor(err) }

func statusFor(err error) int {
	var d *DeniedError
	var ne net.Error
	switch {
	case errors.Is(err, ErrLogin):
		return 407
	case errors.As(err, &d):
		return 403
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return 504
	}
	return 502
}

var statusText = map[int]string{400: "Bad Request", 403: "Forbidden", 407: "Proxy Authentication Required",
	502: "Bad Gateway", 504: "Gateway Timeout"}

func writeStatus(w io.Writer, code int, msg string) {
	body := msg + "\n"
	auth := ""
	if code == 407 {
		auth = "Proxy-Authenticate: Basic realm=\"adf\"\r\n"
	}
	fmt.Fprintf(w, "HTTP/1.1 %d %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\nX-Adf-Egress: %s\r\n%s\r\n%s",
		code, statusText[code], len(body), headerSafe(msg), auth, body)
}

func headerSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return ' '
		}
		return r
	}, s)
}

// SOCKS5 (RFC 1928, RFC 1929 for the login).
const (
	socksVersion   = 5
	socksNoAuth    = 0
	socksUserPass  = 2
	socksNoMethods = 0xff
	socksConnect   = 1
	socksIPv4      = 1
	socksDomain    = 3
	socksIPv6      = 4
)

func (s *Server) socks(ctx context.Context, conn net.Conn, br *bufio.Reader) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	choice := byte(socksNoMethods)
	for _, m := range methods { // prefer a login: it may select a route
		if m == socksUserPass {
			choice = socksUserPass
		}
	}
	if choice == socksNoMethods {
		for _, m := range methods {
			if m == socksNoAuth {
				choice = socksNoAuth
			}
		}
	}
	if _, err := conn.Write([]byte{socksVersion, choice}); err != nil || choice == socksNoMethods {
		return
	}
	var user, pass string
	if choice == socksUserPass {
		var v [2]byte
		if _, err := io.ReadFull(br, v[:]); err != nil {
			return
		}
		u := make([]byte, v[1])
		if _, err := io.ReadFull(br, u); err != nil {
			return
		}
		var pl [1]byte
		if _, err := io.ReadFull(br, pl[:]); err != nil {
			return
		}
		p := make([]byte, pl[0])
		if _, err := io.ReadFull(br, p); err != nil {
			return
		}
		user, pass = string(u), string(p)
		if _, err := conn.Write([]byte{1, 0}); err != nil { // the login is checked when routing
			return
		}
	}
	var req [4]byte
	if _, err := io.ReadFull(br, req[:]); err != nil {
		return
	}
	if req[1] != socksConnect {
		_, _ = conn.Write(socksReply(7))
		return
	}
	var host string
	switch req[3] {
	case socksIPv4, socksIPv6:
		n := 4
		if req[3] == socksIPv6 {
			n = 16
		}
		ip := make([]byte, n)
		if _, err := io.ReadFull(br, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	case socksDomain:
		var l [1]byte
		if _, err := io.ReadFull(br, l[:]); err != nil {
			return
		}
		name := make([]byte, l[0])
		if _, err := io.ReadFull(br, name); err != nil {
			return
		}
		host = string(name)
	default:
		_, _ = conn.Write(socksReply(8))
		return
	}
	var pb [2]byte
	if _, err := io.ReadFull(br, pb[:]); err != nil {
		return
	}
	target := net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(pb[:]))))
	up, err := s.open(ctx, Request{Target: target, User: user, Password: pass})
	if err != nil {
		_, _ = conn.Write(socksReply(socksCodeFor(err)))
		return
	}
	defer up.Close()
	if _, err := conn.Write(socksReply(0)); err != nil {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	Pipe(&prefixConn{Conn: conn, r: br}, up)
}

func socksReply(code byte) []byte { return []byte{socksVersion, code, 0, socksIPv4, 0, 0, 0, 0, 0, 0} }

func socksCodeFor(err error) byte {
	var d *DeniedError
	if errors.As(err, &d) || errors.Is(err, ErrLogin) {
		return 2 // not allowed by ruleset
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return 4
	}
	return 1
}

// prefixConn reads first what a bufio.Reader already took from the connection.
type prefixConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *prefixConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// Pipe copies both ways until both directions end, and returns the bytes sent from a to b
// and from b to a. When one direction ends, the other side's write half is closed if it can
// be, so half-closed protocols still finish.
func Pipe(a, b net.Conn) (aToB, bToA int64) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bToA, _ = io.Copy(a, b)
		closeWrite(a)
	}()
	aToB, _ = io.Copy(b, a)
	closeWrite(b)
	wg.Wait()
	return aToB, bToA
}

func closeWrite(c net.Conn) {
	type closeWriter interface{ CloseWrite() error }
	if pc, ok := c.(*prefixConn); ok {
		c = pc.Conn
	}
	if cw, ok := c.(closeWriter); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}
