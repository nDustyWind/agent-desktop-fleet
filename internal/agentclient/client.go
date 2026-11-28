// Package agentclient is the host side of the guest agent: a multiplexed client for one
// connection, and a pool that keeps one connection per desktop.
package agentclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
)

// Client is one connection to a guest agent. It is safe for concurrent use: requests are
// matched to responses by ID, so many can be in flight at once.
type Client struct {
	rwc   io.ReadWriteCloser
	hello agentproto.Hello

	wmu sync.Mutex

	mu      sync.Mutex
	nextID  uint64
	pending map[uint64]chan response
	streams map[uint64]func(agentproto.CaptureResult, []byte)
	opener  Opener // answers the desktop's proxied connections; see SetOpener
	err     error  // set once the connection is gone
	chans   agentproto.Channels

	done chan struct{}
}

type response struct {
	h    agentproto.Header
	body []byte
}

var _ fleet.Agent = (*Client)(nil)

// Connect waits for the agent's hello on rwc and starts reading responses. It closes rwc
// when the hello does not arrive within timeout or is not one this host understands.
func Connect(ctx context.Context, rwc io.ReadWriteCloser, timeout time.Duration) (*Client, error) {
	br := bufio.NewReaderSize(rwc, 256<<10)
	type helloResult struct {
		h   agentproto.Hello
		err error
	}
	got := make(chan helloResult, 1)
	go func() {
		h, _, err := agentproto.ReadFrame(br)
		if err != nil {
			got <- helloResult{err: err}
			return
		}
		if h.Type != agentproto.TypeHello {
			got <- helloResult{err: fmt.Errorf("first frame is %q, not hello", h.Type)}
			return
		}
		var hello agentproto.Hello
		if err := json.Unmarshal(h.Result, &hello); err != nil {
			got <- helloResult{err: fmt.Errorf("bad hello: %w", err)}
			return
		}
		got <- helloResult{h: hello}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var hr helloResult
	select {
	case hr = <-got:
	case <-timer.C:
		hr.err = fmt.Errorf("no hello within %s", timeout)
	case <-ctx.Done():
		hr.err = ctx.Err()
	}
	if hr.err == nil && hr.h.Proto != agentproto.Proto {
		hr.err = fmt.Errorf("agent speaks protocol %d, this adf speaks %d", hr.h.Proto, agentproto.Proto)
	}
	if hr.err != nil {
		_ = rwc.Close()
		return nil, fmt.Errorf("%w: %v", agentproto.ErrNotSent, hr.err)
	}
	c := &Client{rwc: rwc, hello: hr.h, pending: map[uint64]chan response{},
		streams: map[uint64]func(agentproto.CaptureResult, []byte){}, done: make(chan struct{})}
	go c.readLoop(br)
	// A hello alone is not proof: a runtime may pass output but not input (smolvm on Windows
	// never forwards stdin to `machine exec -i`). One answered request is.
	pctx, cancel := context.WithTimeout(ctx, timeout)
	err := c.Ping(pctx)
	cancel()
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("%w: the agent said hello but does not answer requests: %v", agentproto.ErrNotSent, err)
	}
	return c, nil
}

// Hello returns what the agent said about itself.
func (c *Client) Hello() agentproto.Hello { return c.hello }

// Done is closed when the connection is gone.
func (c *Client) Done() <-chan struct{} { return c.done }

// Close ends the connection; requests in flight fail with ErrTransport.
func (c *Client) Close() error {
	err := c.rwc.Close()
	c.shutdown(errors.New("closed"))
	return err
}

func (c *Client) shutdown(cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	c.err = cause
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.streams = map[uint64]func(agentproto.CaptureResult, []byte){}
	close(c.done)
	go c.chans.FailAll(fmt.Errorf("%w: %v", agentproto.ErrTransport, cause))
}

func (c *Client) readLoop(br *bufio.Reader) {
	for {
		h, body, err := agentproto.ReadFrame(br)
		if err != nil {
			_ = c.rwc.Close()
			c.shutdown(err)
			return
		}
		if c.chans.Dispatch(h, body, c.send) {
			continue
		}
		switch h.Type {
		case agentproto.TypeRequest:
			// The agent's own requests: only opens for the desktop's local proxy.
			if h.Method == agentproto.MethodOpen && h.ID&agentproto.GuestIDBit != 0 {
				go c.handleOpen(h)
				continue
			}
			_ = c.send(agentproto.Header{Type: agentproto.TypeResponse, ID: h.ID,
				Error: &agentproto.Error{Code: agentproto.CodeUnknownMethod, Message: "unknown method " + h.Method}}, nil)
		case agentproto.TypeResponse:
			c.mu.Lock()
			ch := c.pending[h.ID]
			delete(c.pending, h.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- response{h: h, body: body}
			}
		case agentproto.TypeEvent:
			if h.Method != agentproto.EventFrame {
				continue
			}
			c.mu.Lock()
			fn := c.streams[h.ID]
			c.mu.Unlock()
			if fn != nil {
				var meta agentproto.CaptureResult
				_ = json.Unmarshal(h.Result, &meta)
				fn(meta, body)
			}
		}
	}
}

// call sends one request and waits for its response. An error wrapping ErrNotSent means
// nothing reached the agent; other transport errors mean the outcome is unknown.
func (c *Client) call(ctx context.Context, method string, params any, body []byte) (agentproto.Header, []byte, error) {
	return c.callWith(ctx, method, params, body, nil)
}

// callWith is call with a hook that runs, under the client lock, once the request ID is known
// and before the request is sent.
func (c *Client) callWith(ctx context.Context, method string, params any, body []byte, registered func(id uint64)) (agentproto.Header, []byte, error) {
	p, err := json.Marshal(params)
	if err != nil {
		return agentproto.Header{}, nil, err
	}
	ch := make(chan response, 1)
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return agentproto.Header{}, nil, fmt.Errorf("%w: %v", agentproto.ErrNotSent, c.err)
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	if registered != nil {
		registered(id)
	}
	c.mu.Unlock()

	err = c.send(agentproto.Header{Type: agentproto.TypeRequest, ID: id, Method: method, Params: p}, body)
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		_ = c.rwc.Close()
		c.shutdown(err)
		// A failed write may still have delivered part of the frame, but never a whole one:
		// the agent cannot have acted on it.
		return agentproto.Header{}, nil, fmt.Errorf("%w: %v", agentproto.ErrNotSent, err)
	}
	select {
	case r, ok := <-ch:
		if !ok {
			c.mu.Lock()
			cause := c.err
			c.mu.Unlock()
			return agentproto.Header{}, nil, fmt.Errorf("%w: connection lost while waiting for %s: %v", agentproto.ErrTransport, method, cause)
		}
		if r.h.Error != nil {
			return r.h, r.body, r.h.Error
		}
		return r.h, r.body, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return agentproto.Header{}, nil, ctx.Err()
	}
}

// Ping checks that the agent answers.
func (c *Client) Ping(ctx context.Context) error {
	_, _, err := c.call(ctx, agentproto.MethodPing, struct{}{}, nil)
	return err
}

// Exec runs argv in the desktop. A non-zero exit returns *runner.ExitError with the
// command's stderr, as the runtime does, so callers cannot tell the two paths apart.
func (c *Client) Exec(ctx context.Context, stdin io.Reader, argv ...string) ([]byte, error) {
	var in []byte
	if stdin != nil {
		b, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		in = b
		if in == nil {
			in = []byte{}
		}
	}
	p := agentproto.ExecParams{Argv: argv}
	if dl, ok := ctx.Deadline(); ok {
		p.TimeoutMS = int(max(time.Until(dl).Milliseconds(), 1))
	}
	h, out, err := c.call(ctx, agentproto.MethodExec, p, in)
	if err != nil {
		return nil, err
	}
	var res agentproto.ExecResult
	if err := json.Unmarshal(h.Result, &res); err != nil {
		return nil, fmt.Errorf("bad exec result: %w", err)
	}
	if res.ExitCode != 0 {
		return out, &runner.ExitError{Name: argv[0], Args: argv[1:], Code: res.ExitCode, Stderr: res.Stderr}
	}
	return out, nil
}

// Capture returns one screenshot as PNG or JPEG bytes.
func (c *Client) Capture(ctx context.Context, format string, quality int) ([]byte, error) {
	_, body, err := c.call(ctx, agentproto.MethodCapture, agentproto.CaptureParams{Format: format, Quality: quality}, nil)
	return body, err
}

// Stats returns the desktop's CPU and memory use.
func (c *Client) Stats(ctx context.Context) (fleet.Usage, error) {
	h, _, err := c.call(ctx, agentproto.MethodStats, struct{}{}, nil)
	if err != nil {
		return fleet.Usage{}, err
	}
	var st agentproto.StatsResult
	if err := json.Unmarshal(h.Result, &st); err != nil {
		return fleet.Usage{}, fmt.Errorf("bad stats result: %w", err)
	}
	return fleet.Usage{CPUPercent: st.CPUPercent, MemUsedBytes: st.MemUsedBytes, MemTotalBytes: st.MemTotalBytes}, nil
}

// ReadFile returns a file's content from the desktop.
func (c *Client) ReadFile(ctx context.Context, path string) ([]byte, error) {
	_, body, err := c.call(ctx, agentproto.MethodReadFile, agentproto.FileParams{Path: path}, nil)
	return body, err
}

// WriteFile replaces a file in the desktop.
func (c *Client) WriteFile(ctx context.Context, path string, data []byte, mode uint32) error {
	if data == nil {
		data = []byte{}
	}
	_, _, err := c.call(ctx, agentproto.MethodWriteFile, agentproto.FileParams{Path: path, Mode: mode}, data)
	return err
}

// Stream pushes screen frames to fn until ctx is done or the connection ends. Frames that
// did not change are not sent. fn runs on the connection's reader, so it must be quick.
func (c *Client) Stream(ctx context.Context, p agentproto.StreamParams, fn func(meta agentproto.CaptureResult, frame []byte)) error {
	// The ID is only known from the response, so a frame the agent pushes before the
	// response is read is dropped; the next change (or keepalive) delivers a fresh one.
	h, _, err := c.call(ctx, agentproto.MethodStreamStart, p, nil)
	if err != nil {
		return err
	}
	var res agentproto.StreamResult
	if err := json.Unmarshal(h.Result, &res); err != nil {
		return fmt.Errorf("bad stream result: %w", err)
	}
	c.mu.Lock()
	if c.err == nil {
		c.streams[res.StreamID] = fn
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.streams, res.StreamID)
		c.mu.Unlock()
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _, _ = c.call(stopCtx, agentproto.MethodStreamStop, agentproto.StreamStopParams{StreamID: res.StreamID}, nil)
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return fmt.Errorf("%w: stream ended", agentproto.ErrTransport)
	}
}

// pipeConn joins a reader and a writer into an io.ReadWriteCloser.
type pipeConn struct {
	io.Reader
	io.Writer
	close func() error
}

func (p pipeConn) Close() error { return p.close() }

// limitedBuffer keeps the last max bytes written to it, for diagnostics.
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Write(p)
	if over := b.buf.Len() - b.max; over > 0 {
		b.buf.Next(over)
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (c *Client) send(h agentproto.Header, body []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return agentproto.WriteFrame(c.rwc, h, body)
}

// Dial opens a TCP connection to address as the desktop sees it (such as 127.0.0.1:9222
// for a browser's DevTools port), tunnelled over the agent connection.
func (c *Client) Dial(ctx context.Context, address string) (net.Conn, error) {
	var ch *agentproto.Channel
	p := agentproto.DialParams{Address: address}
	if dl, ok := ctx.Deadline(); ok {
		p.TimeoutMS = int(max(time.Until(dl).Milliseconds(), 1))
	}
	_, _, err := c.callWith(ctx, agentproto.MethodDial, p, nil, func(id uint64) {
		ch = agentproto.NewChannel(id, c.send, func() { c.chans.Remove(id) })
		c.chans.Add(ch)
	})
	if err != nil {
		if ch != nil {
			// The agent may still open it after a cancelled wait; closing tells it to drop it.
			_ = ch.Close()
		}
		return nil, err
	}
	return ch, nil
}

// Tunnels returns the number of open tunnels.
func (c *Client) Tunnels() int { return c.chans.Len() }
