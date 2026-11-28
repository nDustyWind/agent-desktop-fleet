// Package egress routes a desktop's outbound connections: through an upstream proxy (HTTP,
// HTTPS or SOCKS5, with or without a login), or directly, subject to allow and deny rules.
//
// It runs on the host. In the desktop, apps point at a local proxy (package proxy) in the
// guest agent, which hands each connection to the host over the agent's connection; here
// Gateway decides it and dials it, so rules and proxy logins never enter the desktop.
package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Upstream is where connections go: a proxy, or Direct.
type Upstream struct {
	Scheme   string // "http", "https", "socks5" or "direct"
	Host     string // host:port of the proxy
	User     string
	Password string
	HasAuth  bool
}

// Direct dials targets without a proxy.
var Direct = Upstream{Scheme: "direct"}

// ErrBadProxy reports a proxy URL adf cannot use.
var ErrBadProxy = errors.New("bad proxy")

// ParseUpstream parses a proxy URL such as http://user:pass@host:port or socks5://host:1080.
// "direct" (or "") means no proxy. socks5h is accepted as socks5: names are always resolved
// by the proxy, so lookups never leave from this computer.
func ParseUpstream(s string) (Upstream, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "direct") {
		return Direct, nil
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return Upstream{}, fmt.Errorf("%w %q: %v", ErrBadProxy, redactRaw(s), err)
	}
	up := Upstream{Scheme: strings.ToLower(u.Scheme), Host: u.Host}
	switch up.Scheme {
	case "http", "https", "socks5":
	case "socks5h":
		up.Scheme = "socks5"
	default:
		return Upstream{}, fmt.Errorf("%w %q: scheme %q (want http, https or socks5)", ErrBadProxy, redactRaw(s), u.Scheme)
	}
	if u.Hostname() == "" {
		return Upstream{}, fmt.Errorf("%w %q: no host", ErrBadProxy, redactRaw(s))
	}
	if u.Port() == "" {
		port := map[string]string{"http": "80", "https": "443", "socks5": "1080"}[up.Scheme]
		up.Host = net.JoinHostPort(u.Hostname(), port)
	}
	if u.User != nil {
		up.HasAuth = true
		up.User = u.User.Username()
		up.Password, _ = u.User.Password()
	}
	return up, nil
}

// String is the URL with the password hidden, for logs and status.
func (u Upstream) String() string {
	if u.Scheme == "direct" || u.Scheme == "" {
		return "direct"
	}
	auth := ""
	if u.HasAuth {
		auth = url.User(u.User).String()
		if u.Password != "" {
			auth += ":****"
		}
		auth += "@"
	}
	return u.Scheme + "://" + auth + u.Host
}

// URL is the full URL, password included.
func (u Upstream) URL() string {
	if u.Scheme == "direct" || u.Scheme == "" {
		return "direct"
	}
	auth := ""
	if u.HasAuth {
		auth = url.UserPassword(u.User, u.Password).String() + "@"
		if u.Password == "" {
			auth = url.User(u.User).String() + "@"
		}
	}
	return u.Scheme + "://" + auth + u.Host
}

// IsDirect reports whether u dials without a proxy.
func (u Upstream) IsDirect() bool { return u.Scheme == "direct" || u.Scheme == "" }

// Redact hides the password in a proxy URL that may not parse.
func Redact(s string) string {
	if u, err := ParseUpstream(s); err == nil {
		return u.String()
	}
	return redactRaw(s)
}

func redactRaw(s string) string {
	if i := strings.Index(s, "://"); i >= 0 {
		rest := s[i+3:]
		if at := strings.LastIndex(rest, "@"); at >= 0 {
			if c := strings.Index(rest[:at], ":"); c >= 0 {
				return s[:i+3] + rest[:c] + ":****" + rest[at:]
			}
		}
	}
	return s
}

// Dialer opens TCP connections; net.Dialer satisfies it.
type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

// Dial connects to target (host:port) through u. Host names reach the proxy as names.
func Dial(ctx context.Context, d Dialer, u Upstream, target string) (net.Conn, error) {
	if d == nil {
		d = &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	}
	if _, _, err := net.SplitHostPort(target); err != nil {
		return nil, fmt.Errorf("target %q: %w", target, err)
	}
	if u.IsDirect() {
		return d.DialContext(ctx, "tcp", target)
	}
	conn, err := d.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, fmt.Errorf("proxy %s: %w", u, err)
	}
	// The handshake honours ctx: a proxy that accepts and then says nothing cannot hang us.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	var out net.Conn
	switch u.Scheme {
	case "http":
		out, err = httpConnect(conn, u, target)
	case "https":
		host, _, _ := net.SplitHostPort(u.Host)
		tc := tls.Client(conn, proxyTLS(host))
		if err = tc.HandshakeContext(ctx); err == nil {
			out, err = httpConnect(tc, u, target)
		}
	case "socks5":
		out, err = socks5Connect(conn, u, target)
	default:
		err = fmt.Errorf("%w: scheme %q", ErrBadProxy, u.Scheme)
	}
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("proxy %s: %w", u, ctx.Err())
		}
		return nil, fmt.Errorf("proxy %s: %w", u, err)
	}
	_ = conn.SetDeadline(time.Time{})
	return out, nil
}

// proxyTLS configures TLS to an https:// proxy. Tests replace it to trust their own server.
var proxyTLS = func(host string) *tls.Config {
	return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
}

// ProxyError is a proxy's refusal, as opposed to a network failure.
type ProxyError struct {
	Status string // the HTTP status line, or the SOCKS reply
	Auth   bool   // the proxy wants (other) credentials
}

func (e *ProxyError) Error() string {
	if e.Auth {
		return "proxy refused the login: " + e.Status
	}
	return "proxy refused: " + e.Status
}

func basicAuth(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

func httpConnect(conn net.Conn, u Upstream, target string) (net.Conn, error) {
	req := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if u.HasAuth {
		req += "Proxy-Authorization: " + basicAuth(u.User, u.Password) + "\r\n"
	}
	req += "\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, fmt.Errorf("read CONNECT reply: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		_ = resp.Body.Close()
		return nil, &ProxyError{Status: resp.Status, Auth: resp.StatusCode == http.StatusProxyAuthRequired}
	}
	if br.Buffered() > 0 { // bytes the target sent right away
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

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

var socksReplies = map[byte]string{
	1: "general failure", 2: "connection not allowed by ruleset", 3: "network unreachable",
	4: "host unreachable", 5: "connection refused", 6: "TTL expired", 7: "command not supported",
	8: "address type not supported",
}

func socks5Connect(conn net.Conn, u Upstream, target string) (net.Conn, error) {
	methods := []byte{socksNoAuth}
	if u.HasAuth {
		methods = []byte{socksUserPass}
	}
	if _, err := conn.Write(append([]byte{socksVersion, byte(len(methods))}, methods...)); err != nil {
		return nil, err
	}
	var choice [2]byte
	if _, err := io.ReadFull(conn, choice[:]); err != nil {
		return nil, fmt.Errorf("socks greeting: %w", err)
	}
	if choice[0] != socksVersion {
		return nil, fmt.Errorf("not a SOCKS5 proxy (version %d)", choice[0])
	}
	switch choice[1] {
	case socksNoAuth:
	case socksUserPass:
		if len(u.User) > 255 || len(u.Password) > 255 {
			return nil, errors.New("socks login longer than 255 bytes")
		}
		msg := []byte{1, byte(len(u.User))}
		msg = append(msg, u.User...)
		msg = append(msg, byte(len(u.Password)))
		msg = append(msg, u.Password...)
		if _, err := conn.Write(msg); err != nil {
			return nil, err
		}
		var st [2]byte
		if _, err := io.ReadFull(conn, st[:]); err != nil {
			return nil, fmt.Errorf("socks login: %w", err)
		}
		if st[1] != 0 {
			return nil, &ProxyError{Status: "SOCKS login rejected", Auth: true}
		}
	case socksNoMethods:
		return nil, &ProxyError{Status: "SOCKS proxy accepts none of our login methods", Auth: true}
	default:
		return nil, fmt.Errorf("socks proxy chose unknown method %d", choice[1])
	}
	host, portStr, _ := net.SplitHostPort(target)
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("bad port in %q", target)
	}
	req := []byte{socksVersion, socksConnect, 0}
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(append(req, socksIPv4), ip4...)
		} else {
			req = append(append(req, socksIPv6), ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return nil, errors.New("host name longer than 255 bytes")
		}
		req = append(append(req, socksDomain, byte(len(host))), host...)
	}
	req = binary.BigEndian.AppendUint16(req, uint16(port))
	if _, err := conn.Write(req); err != nil {
		return nil, err
	}
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return nil, fmt.Errorf("socks reply: %w", err)
	}
	if hdr[1] != 0 {
		msg := socksReplies[hdr[1]]
		if msg == "" {
			msg = fmt.Sprintf("reply %d", hdr[1])
		}
		return nil, &ProxyError{Status: "SOCKS " + msg}
	}
	var skip int
	switch hdr[3] {
	case socksIPv4:
		skip = 4
	case socksIPv6:
		skip = 16
	case socksDomain:
		var l [1]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			return nil, err
		}
		skip = int(l[0])
	default:
		return nil, fmt.Errorf("socks reply has address type %d", hdr[3])
	}
	if _, err := io.ReadFull(conn, make([]byte, skip+2)); err != nil {
		return nil, err
	}
	return conn, nil
}
