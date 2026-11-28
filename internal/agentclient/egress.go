package agentclient

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress/proxy"
)

// Opener connects a target for an app in the desktop, as the host's egress gateway does. An
// error wrapping *proxy.DeniedError or proxy.ErrLogin is reported to the app as such.
type Opener func(ctx context.Context, r proxy.Request) (net.Conn, error)

// openTimeout bounds how long the host may take to connect a target for the desktop.
const openTimeout = 30 * time.Second

// SetOpener sets how the desktop's proxied connections are connected. Until it is set, or
// after it is set to nil, they are refused.
func (c *Client) SetOpener(o Opener) {
	c.mu.Lock()
	c.opener = o
	c.mu.Unlock()
}

// Egress starts, reconfigures or stops the desktop's local proxy and reports where its
// ports listen.
func (c *Client) Egress(ctx context.Context, p agentproto.EgressParams) (agentproto.EgressResult, error) {
	h, _, err := c.call(ctx, agentproto.MethodEgress, p, nil)
	if err != nil {
		return agentproto.EgressResult{}, err
	}
	var r agentproto.EgressResult
	err = json.Unmarshal(h.Result, &r)
	return r, err
}

// handleOpen answers an open request from the agent. It runs on its own goroutine.
func (c *Client) handleOpen(h agentproto.Header) {
	fail := func(code, msg string) {
		_ = c.send(agentproto.Header{Type: agentproto.TypeResponse, ID: h.ID,
			Error: &agentproto.Error{Code: code, Message: msg}}, nil)
	}
	var p agentproto.OpenParams
	if err := json.Unmarshal(h.Params, &p); err != nil {
		fail(agentproto.CodeBadRequest, err.Error())
		return
	}
	c.mu.Lock()
	open := c.opener
	c.mu.Unlock()
	if open == nil {
		fail(agentproto.CodeDenied, "egress is not set up for this desktop")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), openTimeout)
	defer cancel()
	go func() { // give up when the connection goes away
		select {
		case <-c.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	conn, err := open(ctx, proxy.Request{Target: p.Target, Route: p.Route, User: p.User, Password: p.Password})
	if err != nil {
		var d *proxy.DeniedError
		switch {
		case errors.As(err, &d):
			fail(agentproto.CodeDenied, d.Reason)
		case errors.Is(err, proxy.ErrLogin):
			fail(agentproto.CodeLogin, err.Error())
		default:
			fail(agentproto.CodeFailed, err.Error())
		}
		return
	}
	ch := agentproto.NewChannel(h.ID, c.send, func() { c.chans.Remove(h.ID) })
	c.chans.Add(ch)
	if err := c.send(agentproto.Header{Type: agentproto.TypeResponse, ID: h.ID, Result: json.RawMessage("{}")}, nil); err != nil {
		ch.Fail(err)
		_ = conn.Close()
		return
	}
	proxy.Pipe(ch, conn)
	_ = ch.Close()
	_ = conn.Close()
}
