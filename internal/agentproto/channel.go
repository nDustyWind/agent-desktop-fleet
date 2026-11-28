package agentproto

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// Tunnels. A dial request opens a TCP connection inside the desktop; its ID becomes the
// channel ID, and both sides then exchange data frames on it. Each side may have at most
// Window bytes in flight that the other side has not acknowledged, so one slow reader
// never fills memory or stalls the other channels sharing the stream.
const (
	TypeData  = "data"  // body is bytes for the channel
	TypeAck   = "ack"   // N bytes were consumed; the sender may send that many more
	TypeClose = "close" // the sender closed the channel; no more frames follow on it
	TypeEOF   = "eof"   // the sender will write no more, but still reads (a half-close)
)

// MethodDial opens a tunnel; see DialParams.
const MethodDial = "dial"

// DialParams asks the agent to open a TCP connection inside the desktop.
type DialParams struct {
	Address   string `json:"address"` // host:port as the desktop sees it, such as 127.0.0.1:9222
	TimeoutMS int    `json:"timeout_ms,omitempty"`
}

// Window and chunk sizes for tunnels.
const (
	Window    = 2 << 20
	ChunkSize = 256 << 10
)

// ErrChannelClosed is returned by reads and writes on a closed channel.
var ErrChannelClosed = errors.New("tunnel closed")

// SendFunc writes one frame on the shared stream.
type SendFunc func(h Header, body []byte) error

// Channel is one tunnel over the shared stream. It implements net.Conn. The side that reads
// frames calls Deliver, Acked and RemoteClosed; the application uses Read, Write and Close.
type Channel struct {
	id      uint64
	send    SendFunc
	release func() // removes the channel from its owner's table; called once

	mu      sync.Mutex
	cond    *sync.Cond
	buf     bytes.Buffer
	credit  int64 // bytes this side may still send
	unacked int64 // bytes read by the application but not yet acknowledged
	remote  bool  // the other side closed
	local   bool  // this side closed
	rEOF    bool  // the other side will write no more
	wEOF    bool  // this side will write no more
	failed  error // the stream itself is gone

	rdead, wdead time.Time
	rtimer       *time.Timer
	wtimer       *time.Timer
	once         sync.Once
}

// NewChannel returns an open channel. release is called once when the channel is done.
func NewChannel(id uint64, send SendFunc, release func()) *Channel {
	c := &Channel{id: id, send: send, release: release, credit: Window}
	c.cond = sync.NewCond(&c.mu)
	return c
}

// ID returns the channel ID.
func (c *Channel) ID() uint64 { return c.id }

// Deliver queues bytes that arrived for the channel. It never blocks.
func (c *Channel) Deliver(b []byte) {
	c.mu.Lock()
	if !c.local {
		c.buf.Write(b)
	}
	c.mu.Unlock()
	c.cond.Broadcast()
}

// Acked returns send credit.
func (c *Channel) Acked(n int64) {
	c.mu.Lock()
	c.credit += n
	c.mu.Unlock()
	c.cond.Broadcast()
}

// RemoteClosed records that the other side closed the channel. Bytes already queued can
// still be read; then Read returns io.EOF.
func (c *Channel) RemoteClosed() {
	c.mu.Lock()
	c.remote = true
	c.mu.Unlock()
	c.cond.Broadcast()
	c.finish()
}

// Fail ends the channel because the stream under it is gone.
func (c *Channel) Fail(err error) {
	c.mu.Lock()
	if c.failed == nil {
		c.failed = err
	}
	c.mu.Unlock()
	c.cond.Broadcast()
	c.finish()
}

func (c *Channel) finish() {
	c.once.Do(func() {
		if c.release != nil {
			c.release()
		}
	})
}

func (c *Channel) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	for c.buf.Len() == 0 {
		switch {
		case c.local:
			c.mu.Unlock()
			return 0, ErrChannelClosed
		case c.remote || c.rEOF:
			c.mu.Unlock()
			return 0, io.EOF
		case c.failed != nil:
			err := c.failed
			c.mu.Unlock()
			return 0, err
		case !c.rdead.IsZero() && !time.Now().Before(c.rdead):
			c.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		c.cond.Wait()
	}
	n, _ := c.buf.Read(p)
	c.unacked += int64(n)
	var ack int64
	if c.unacked >= Window/4 || c.buf.Len() == 0 {
		ack, c.unacked = c.unacked, 0
	}
	open := !c.local && !c.remote && c.failed == nil
	c.mu.Unlock()
	if ack > 0 && open {
		_ = c.send(Header{Type: TypeAck, ID: c.id, N: ack}, nil)
	}
	return n, nil
}

func (c *Channel) Write(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		c.mu.Lock()
		for c.credit <= 0 && !c.local && !c.remote && !c.wEOF && c.failed == nil &&
			(c.wdead.IsZero() || time.Now().Before(c.wdead)) {
			c.cond.Wait()
		}
		switch {
		case c.local, c.remote, c.wEOF:
			c.mu.Unlock()
			return written, ErrChannelClosed
		case c.failed != nil:
			err := c.failed
			c.mu.Unlock()
			return written, err
		case c.credit <= 0:
			c.mu.Unlock()
			return written, os.ErrDeadlineExceeded
		}
		n := int64(len(p) - written)
		n = min(n, c.credit, ChunkSize)
		c.credit -= n
		c.mu.Unlock()
		if err := c.send(Header{Type: TypeData, ID: c.id}, p[written:written+int(n)]); err != nil {
			c.Fail(err)
			return written, err
		}
		written += int(n)
	}
	return written, nil
}

// CloseWrite tells the other side this one will write no more; reading goes on. Once both
// sides have done so the channel is finished.
func (c *Channel) CloseWrite() error {
	c.mu.Lock()
	if c.local || c.wEOF || c.remote || c.failed != nil {
		c.mu.Unlock()
		return nil
	}
	c.wEOF = true
	done := c.rEOF
	c.mu.Unlock()
	c.cond.Broadcast()
	err := c.send(Header{Type: TypeEOF, ID: c.id}, nil)
	if done {
		c.finish()
	}
	return err
}

// RemoteEOF records that the other side will write no more.
func (c *Channel) RemoteEOF() {
	c.mu.Lock()
	c.rEOF = true
	done := c.wEOF
	c.mu.Unlock()
	c.cond.Broadcast()
	if done {
		c.finish()
	}
}

// Close closes the channel and tells the other side.
func (c *Channel) Close() error {
	c.mu.Lock()
	if c.local {
		c.mu.Unlock()
		return nil
	}
	c.local = true
	notify := !c.remote && c.failed == nil
	c.buf.Reset()
	c.mu.Unlock()
	c.cond.Broadcast()
	if notify {
		_ = c.send(Header{Type: TypeClose, ID: c.id}, nil)
	}
	c.finish()
	return nil
}

type tunnelAddr struct{}

func (tunnelAddr) Network() string { return "adf-agent" }
func (tunnelAddr) String() string  { return "adf-agent" }

func (c *Channel) LocalAddr() net.Addr  { return tunnelAddr{} }
func (c *Channel) RemoteAddr() net.Addr { return tunnelAddr{} }

func (c *Channel) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}

func (c *Channel) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rdead = t
	c.rtimer = rearm(c.rtimer, t, c.cond)
	c.cond.Broadcast()
	return nil
}

func (c *Channel) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wdead = t
	c.wtimer = rearm(c.wtimer, t, c.cond)
	c.cond.Broadcast()
	return nil
}

// rearm makes cond wake its waiters at t, so they can see the deadline passed.
func rearm(timer *time.Timer, t time.Time, cond *sync.Cond) *time.Timer {
	if timer != nil {
		timer.Stop()
	}
	if t.IsZero() {
		return nil
	}
	return time.AfterFunc(time.Until(t), func() {
		cond.L.Lock()
		cond.L.Unlock() //nolint:staticcheck // taking the lock orders the wakeup after the waiter's check
		cond.Broadcast()
	})
}

// Channels is a table of open channels, for the side that reads frames.
type Channels struct {
	mu sync.Mutex
	m  map[uint64]*Channel
}

// Add registers c.
func (t *Channels) Add(c *Channel) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[uint64]*Channel{}
	}
	t.m[c.id] = c
}

// Remove forgets the channel with this ID.
func (t *Channels) Remove(id uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.m, id)
}

// Dispatch handles a data, ack or close frame. It reports false for any other frame. A
// frame for an unknown channel is answered with close, unless it is itself a close.
func (t *Channels) Dispatch(h Header, body []byte, send SendFunc) bool {
	switch h.Type {
	case TypeData, TypeAck, TypeClose, TypeEOF:
	default:
		return false
	}
	t.mu.Lock()
	c := t.m[h.ID]
	t.mu.Unlock()
	if c == nil {
		if h.Type != TypeClose && h.Type != TypeEOF {
			_ = send(Header{Type: TypeClose, ID: h.ID}, nil)
		}
		return true
	}
	switch h.Type {
	case TypeData:
		c.Deliver(body)
	case TypeAck:
		c.Acked(h.N)
	case TypeClose:
		c.RemoteClosed()
	case TypeEOF:
		c.RemoteEOF()
	}
	return true
}

// FailAll ends every channel, for when the stream is gone.
func (t *Channels) FailAll(err error) {
	t.mu.Lock()
	all := make([]*Channel, 0, len(t.m))
	for _, c := range t.m {
		all = append(all, c)
	}
	t.m = nil
	t.mu.Unlock()
	for _, c := range all {
		c.Fail(err)
	}
}

// Len returns the number of open channels.
func (t *Channels) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.m)
}

// Egress. MethodEgress (host to agent) starts or stops the desktop's local proxy. Each
// connection an app makes to it becomes a MethodOpen request from the agent to the host:
// the agent picks the ID, with GuestIDBit set so it never collides with the host's, and
// registers the channel before sending. The host connects the target, registers the same
// ID, and answers; only then does either side send data on it.
const (
	MethodEgress = "egress"
	MethodOpen   = "open"
	// GuestIDBit marks request and channel IDs the agent chose.
	GuestIDBit uint64 = 1 << 63
)

// EgressParams configures the desktop's local proxy. Routes are extra proxy ports, one per
// named route (such as a browser context with a proxy of its own): every connection made
// to one is opened with that Route, so it needs no login inside the desktop.
type EgressParams struct {
	Enabled bool     `json:"enabled"`
	Listen  string   `json:"listen,omitempty"` // default DefaultProxyAddr
	Routes  []string `json:"routes,omitempty"`
}

// EgressResult reports where the local proxy listens, if it runs, and each route's port.
type EgressResult struct {
	Listen string            `json:"listen,omitempty"`
	Routes map[string]string `json:"routes,omitempty"` // route name to host:port
}

// DefaultProxyAddr is where the local proxy listens inside the desktop.
const DefaultProxyAddr = "127.0.0.1:3128"

// OpenParams asks the host to connect a target for an app in the desktop. User and Password
// are the login the app gave the local proxy, which may select a route.
type OpenParams struct {
	Target   string `json:"target"`
	Route    string `json:"route,omitempty"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
}
