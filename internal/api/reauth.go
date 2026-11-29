package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
)

// Reauth returns the daemon's current address and token. A client calls it when the daemon
// refuses its token or does not answer, which is what a restarted daemon looks like to a
// long-running client such as 'adf mcp'.
type Reauth func(ctx context.Context) (baseURL, token string, err error)

// reauthTransport sends each request to the daemon's current address with its current token,
// and when that fails because the daemon was restarted, asks for the new ones and tries once more.
type reauthTransport struct {
	next http.RoundTripper
	fn   Reauth

	mu    sync.Mutex
	base  *url.URL // nil until the first refresh: requests go where they were built for
	token string
}

func (t *reauthTransport) current() (*url.URL, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.base, t.token
}

// aim returns a copy of req sent to base with token (either may be empty to keep the original).
func aim(req *http.Request, base *url.URL, token string) (*http.Request, error) {
	r := req.Clone(req.Context())
	if base != nil {
		u := *r.URL
		u.Scheme, u.Host = base.Scheme, base.Host
		r.URL, r.Host = &u, base.Host
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		r.Body = body
	}
	return r, nil
}

// restartedDaemon reports whether a failed request looks like one to a daemon that has gone.
// A reset connection can come after the old daemon began the request, and a Go client cannot
// tell that from a stale keep-alive connection; it is still retried, but only when the daemon
// really was replaced (see RoundTrip), which is the case this transport exists for. A POST
// carries an Idempotency-Key that the daemon honours (see idempotent), so when the same
// daemon answers the retry it returns the first result instead of running the request twice.
// A daemon that was replaced has forgotten the key, so a command it had already started
// before dying can still run again on the new one; no client can know that.
func restartedDaemon(resp *http.Response, err error) bool {
	if err != nil {
		return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
			strings.Contains(err.Error(), "actively refused") // Windows' wording
	}
	return resp.StatusCode == http.StatusUnauthorized
}

func (t *reauthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && req.Header.Get(IdempotencyHeader) == "" {
		// Both attempts carry the same key, so a daemon that already ran the first one
		// answers the second with the first result instead of running it again.
		var kb [16]byte
		if _, err := rand.Read(kb[:]); err == nil {
			req = req.Clone(req.Context())
			req.Header.Set(IdempotencyHeader, hex.EncodeToString(kb[:]))
		}
	}
	base, token := t.current()
	first, err := aim(req, base, token)
	if err != nil {
		return nil, err
	}
	resp, err := t.next.RoundTrip(first)
	if !restartedDaemon(resp, err) || (req.Body != nil && req.GetBody == nil) {
		return resp, err
	}
	nb, nt, rerr := t.fn(req.Context())
	if rerr != nil {
		return resp, err
	}
	nu, perr := url.Parse(strings.TrimRight(nb, "/"))
	if perr != nil || (base != nil && nu.Host == base.Host && nt == token) ||
		(base == nil && nu.Host == req.URL.Host && nt == strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")) {
		return resp, err // nothing changed, so a retry would fail the same way
	}
	t.mu.Lock()
	t.base, t.token = nu, nt
	t.mu.Unlock()
	second, aerr := aim(req, nu, nt)
	if aerr != nil {
		return resp, err
	}
	if resp != nil {
		resp.Body.Close()
	}
	return t.next.RoundTrip(second)
}

// SetReauth makes the client follow a restarted daemon: when the daemon refuses its token or
// refuses the connection, it calls fn for the daemon's current address and token and retries
// the request once.
func (c *Client) SetReauth(fn Reauth) {
	next := c.HTTP.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	c.HTTP.Transport = &reauthTransport{next: next, fn: fn}
}
