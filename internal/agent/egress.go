package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress/proxy"
)

// ErrHostGone means no host connection can carry a proxied connection right now.
var ErrHostGone = errors.New("adf is not connected to this desktop")

// EgressHub is the desktop's local proxy: a main port and one port per route. It outlives
// any one host connection: a listening agent may be reconnected, and the proxy then carries
// on over the newest connection that enabled it. One per process; Serve makes its own when
// Options.Egress is nil.
type EgressHub struct {
	Log io.Writer

	mu    sync.Mutex
	ports map[string]*hubPort // by route; "" is the main port
	owner *server
}

type hubPort struct {
	want string // the address asked for
	addr string // where it listens
	stop context.CancelFunc
	done chan struct{}
}

// enable makes the proxy listen on main and on a port per route, closing ports no longer
// wanted, and routes it through s.
func (h *EgressHub) enable(main string, routes []string, s *server) (agentproto.EgressResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.owner = s
	want := map[string]string{"": main}
	for _, r := range routes {
		if r != "" {
			want[r] = "127.0.0.1:0"
		}
	}
	for route, p := range h.ports {
		if a, ok := want[route]; !ok || (route == "" && a != p.want) {
			p.close()
			delete(h.ports, route)
		}
	}
	if h.ports == nil {
		h.ports = map[string]*hubPort{}
	}
	res := agentproto.EgressResult{}
	for route, addr := range want {
		p := h.ports[route]
		if p == nil {
			var err error
			if p, err = h.listen(route, addr); err != nil {
				return agentproto.EgressResult{}, err
			}
			h.ports[route] = p
		}
		if route == "" {
			res.Listen = p.addr
			continue
		}
		if res.Routes == nil {
			res.Routes = map[string]string{}
		}
		res.Routes[route] = p.addr
	}
	return res, nil
}

func (h *EgressHub) listen(route, addr string) (*hubPort, error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("local proxy on %s: %w", addr, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &hubPort{want: addr, addr: l.Addr().String(), stop: cancel, done: make(chan struct{})}
	srv := &proxy.Server{
		Connect: func(ctx context.Context, r proxy.Request) (net.Conn, error) {
			r.Route = route
			return h.connect(ctx, r)
		},
		Log: func(format string, args ...any) {
			if h.Log != nil {
				fmt.Fprintf(h.Log, "adf-agent: "+format+"\n", args...)
			}
		},
	}
	go func() {
		defer close(p.done)
		_ = srv.Serve(ctx, l)
	}()
	return p, nil
}

func (p *hubPort) close() {
	p.stop()
	<-p.done
}

// disable closes every port.
func (h *EgressHub) disable() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for route, p := range h.ports {
		p.close()
		delete(h.ports, route)
	}
}

// Close stops the proxy for good.
func (h *EgressHub) Close() { h.disable() }

// Addr returns where the main port listens, or "" when the proxy is off.
func (h *EgressHub) Addr() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if p := h.ports[""]; p != nil {
		return p.addr
	}
	return ""
}

// detach forgets s when its connection ends, so proxied connections fail fast instead of
// waiting on a dead stream.
func (h *EgressHub) detach(s *server) {
	h.mu.Lock()
	if h.owner == s {
		h.owner = nil
	}
	h.mu.Unlock()
}

func (h *EgressHub) connect(ctx context.Context, r proxy.Request) (net.Conn, error) {
	h.mu.Lock()
	s := h.owner
	h.mu.Unlock()
	if s == nil {
		return nil, ErrHostGone
	}
	return s.open(ctx, r)
}

// openState tracks the agent's own requests (MethodOpen) until the host answers.
type openState struct {
	mu      sync.Mutex
	next    atomic.Uint64
	pending map[uint64]chan agentproto.Header
	closed  bool
}

// open asks the host to connect r.Target and returns the channel to it.
func (s *server) open(ctx context.Context, r proxy.Request) (net.Conn, error) {
	id := agentproto.GuestIDBit | s.opens.next.Add(1)
	wait := make(chan agentproto.Header, 1)
	s.opens.mu.Lock()
	if s.opens.closed {
		s.opens.mu.Unlock()
		return nil, ErrHostGone
	}
	if s.opens.pending == nil {
		s.opens.pending = map[uint64]chan agentproto.Header{}
	}
	s.opens.pending[id] = wait
	s.opens.mu.Unlock()
	forget := func() {
		s.opens.mu.Lock()
		delete(s.opens.pending, id)
		s.opens.mu.Unlock()
	}
	// Registered before the request goes out, so data the host sends after its answer
	// always finds the channel.
	ch := agentproto.NewChannel(id, s.send, func() { s.chans.Remove(id) })
	s.chans.Add(ch)
	p := mustJSON(agentproto.OpenParams{Target: r.Target, Route: r.Route, User: r.User, Password: r.Password})
	if err := s.send(agentproto.Header{Type: agentproto.TypeRequest, ID: id, Method: agentproto.MethodOpen, Params: p}, nil); err != nil {
		forget()
		ch.Fail(err)
		return nil, fmt.Errorf("%w: %v", ErrHostGone, err)
	}
	select {
	case h, ok := <-wait:
		if !ok {
			ch.Fail(ErrHostGone)
			return nil, ErrHostGone
		}
		if h.Error != nil {
			_ = ch.Close()
			switch h.Error.Code {
			case agentproto.CodeDenied:
				return nil, &proxy.DeniedError{Reason: h.Error.Message}
			case agentproto.CodeLogin:
				return nil, proxy.ErrLogin
			}
			return nil, errors.New(h.Error.Message)
		}
		return ch, nil
	case <-ctx.Done():
		forget()
		_ = ch.Close() // a late success is closed again when its answer arrives
		return nil, ctx.Err()
	}
}

// answered routes the host's response to an open request. A response nobody waits for any
// more was given up on: if the host connected it anyway, it is closed.
func (s *server) answered(h agentproto.Header) {
	s.opens.mu.Lock()
	wait := s.opens.pending[h.ID]
	delete(s.opens.pending, h.ID)
	s.opens.mu.Unlock()
	if wait != nil {
		wait <- h
		return
	}
	if h.Error == nil {
		_ = s.send(agentproto.Header{Type: agentproto.TypeClose, ID: h.ID}, nil)
	}
}

// failOpens wakes every waiting open when the connection ends.
func (s *server) failOpens() {
	s.opens.mu.Lock()
	defer s.opens.mu.Unlock()
	s.opens.closed = true
	for id, wait := range s.opens.pending {
		close(wait)
		delete(s.opens.pending, id)
	}
}

func (s *server) egress(id uint64, raw json.RawMessage) {
	var p agentproto.EgressParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			s.fail(id, agentproto.CodeBadRequest, "params for egress: %v", err)
			return
		}
	}
	if !p.Enabled {
		s.hub.disable()
		s.reply(id, agentproto.EgressResult{}, nil)
		return
	}
	addr := p.Listen
	if addr == "" {
		addr = agentproto.DefaultProxyAddr
	}
	res, err := s.hub.enable(addr, p.Routes, s)
	if err != nil {
		s.fail(id, agentproto.CodeFailed, "%v", err)
		return
	}
	s.reply(id, res, nil)
}

// ProxyEnv points programs at the local proxy at addr, in the spellings common tools read.
// Loopback stays direct: it is the desktop's own.
func ProxyEnv(addr string) []string {
	httpURL, socksURL := "http://"+addr, "socks5h://"+addr
	noProxy := "localhost,127.0.0.1,::1"
	return []string{
		"http_proxy=" + httpURL, "HTTP_PROXY=" + httpURL,
		"https_proxy=" + httpURL, "HTTPS_PROXY=" + httpURL,
		"all_proxy=" + socksURL, "ALL_PROXY=" + socksURL,
		"no_proxy=" + noProxy, "NO_PROXY=" + noProxy,
	}
}
