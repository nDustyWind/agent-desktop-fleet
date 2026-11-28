package agentclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
)

// Dialer opens a byte stream to the agent in a machine, starting the agent if needed.
type Dialer func(ctx context.Context, machine string) (io.ReadWriteCloser, error)

// Pool keeps one agent connection per machine and hands it out to callers. When a machine
// cannot be reached it backs off, so callers fall back to the runtime quickly instead of
// waiting for a handshake on every action.
type Pool struct {
	Dial Dialer
	// Install, when set, is tried once per machine after the first failed connection, to
	// install or update the agent (for desktops created before adf shipped it).
	Install func(ctx context.Context, machine string) error
	// HelloTimeout bounds the handshake; 0 means 5 seconds.
	HelloTimeout time.Duration
	// Backoff is how long a machine that could not be reached is left alone; 0 means 20 s.
	Backoff time.Duration
	// Log receives one line per connection change; nil discards them.
	Log io.Writer
	// OnConnect, when set, runs on each new connection before anyone else gets it, for
	// example to start the desktop's local proxy. Its error is logged, not returned.
	OnConnect func(ctx context.Context, machine string, c *Client) error

	mu    sync.Mutex
	conns map[string]*entry
	// installed records machines Install was tried on. It survives Forget, so a desktop that
	// restarts is not probed again.
	installed map[string]bool
}

type entry struct {
	client   *Client
	dialing  chan struct{} // closed when the dial in progress ends
	failedAt time.Time
	failures int // consecutive failed dials; each doubles the backoff, up to maxBackoff
	lastErr  error
}

var _ fleet.AgentPool = (*Pool)(nil)

func (p *Pool) helloTimeout() time.Duration {
	if p.HelloTimeout > 0 {
		return p.HelloTimeout
	}
	return 5 * time.Second
}

// maxBackoff caps how long a machine without a working agent is left alone.
const maxBackoff = 5 * time.Minute

func (p *Pool) backoff() time.Duration {
	if p.Backoff > 0 {
		return p.Backoff
	}
	return 20 * time.Second
}

// wait is how long to leave e alone after its latest failure.
func (p *Pool) wait(e *entry) time.Duration {
	d := p.backoff()
	for i := 1; i < e.failures && d < maxBackoff; i++ {
		d *= 2
	}
	return min(d, max(maxBackoff, p.backoff()))
}

func (p *Pool) logf(format string, args ...any) {
	if p.Log != nil {
		fmt.Fprintf(p.Log, format+"\n", args...)
	}
}

// Get implements fleet.AgentPool. It never waits for a handshake: without a live connection
// it starts one in the background and returns nil, so this action takes the exec path and
// later ones use the agent.
func (p *Pool) Get(_ context.Context, machine string) fleet.Agent {
	p.mu.Lock()
	var e *entry
	if p.conns != nil {
		e = p.conns[machine]
	}
	if e != nil && e.client != nil {
		select {
		case <-e.client.Done():
		default:
			c := e.client
			p.mu.Unlock()
			return c
		}
	}
	idle := e == nil || (e.dialing == nil && (e.failedAt.IsZero() || time.Since(e.failedAt) >= p.wait(e)))
	p.mu.Unlock()
	if idle {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			p.Client(ctx, machine)
		}()
	}
	return nil // not a typed nil inside the interface
}

// Client returns the connected client for machine, dialing it if needed, or nil.
func (p *Pool) Client(ctx context.Context, machine string) *Client {
	for {
		p.mu.Lock()
		if p.conns == nil {
			p.conns = map[string]*entry{}
		}
		e := p.conns[machine]
		if e == nil {
			e = &entry{}
			p.conns[machine] = e
		}
		if e.client != nil {
			select {
			case <-e.client.Done():
				e.client = nil // the connection died; dial again below
			default:
				c := e.client
				p.mu.Unlock()
				return c
			}
		}
		if e.dialing != nil {
			wait := e.dialing
			p.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil
			}
		}
		if !e.failedAt.IsZero() && time.Since(e.failedAt) < p.wait(e) {
			p.mu.Unlock()
			return nil
		}
		done := make(chan struct{})
		e.dialing = done
		tryInstall := !p.installed[machine] && p.Install != nil
		p.mu.Unlock()

		c, err := p.connect(ctx, machine)
		if err == nil && tryInstall && c.Hello().Version != agentproto.AgentVersion {
			// An older agent: replace it once, then connect to the new one.
			p.logf("guest agent in %s is version %s; installing %s", machine, c.Hello().Version, agentproto.AgentVersion)
			_ = c.Close()
			c, err = nil, errors.New("agent outdated")
		}
		if err != nil && tryInstall && ctx.Err() == nil {
			p.mu.Lock()
			if p.installed == nil {
				p.installed = map[string]bool{}
			}
			p.installed[machine] = true
			p.mu.Unlock()
			if ierr := p.Install(ctx, machine); ierr != nil {
				err = fmt.Errorf("%v; installing the agent also failed: %w", err, ierr)
			} else {
				c, err = p.connect(ctx, machine)
			}
		}

		p.mu.Lock()
		e.dialing = nil
		if err != nil {
			e.failures++
			e.failedAt, e.lastErr = time.Now(), err
			p.logf("guest agent unavailable in %s (using exec instead for %s): %v", machine, p.wait(e), err)
		} else {
			e.client, e.failedAt, e.failures, e.lastErr = c, time.Time{}, 0, nil
			p.logf("guest agent connected in %s (version %s, capture %s)", machine, c.Hello().Version, c.Hello().Capture)
		}
		close(done)
		p.mu.Unlock()
		return c
	}
}

func (p *Pool) connect(ctx context.Context, machine string) (*Client, error) {
	if p.Dial == nil {
		return nil, errors.New("no dialer")
	}
	rwc, err := p.Dial(ctx, machine)
	if err != nil {
		return nil, err
	}
	c, err := Connect(ctx, rwc, p.helloTimeout())
	if err != nil || p.OnConnect == nil {
		return c, err
	}
	if err := p.OnConnect(ctx, machine, c); err != nil {
		p.logf("guest agent in %s: %v", machine, err)
	}
	return c, nil
}

// Forget implements fleet.AgentPool.
func (p *Pool) Forget(machine string) {
	p.mu.Lock()
	e := p.conns[machine]
	delete(p.conns, machine)
	p.mu.Unlock()
	if e != nil && e.client != nil {
		_ = e.client.Close()
	}
}

// Close drops every connection.
func (p *Pool) Close() {
	p.mu.Lock()
	conns := p.conns
	p.conns = nil
	p.mu.Unlock()
	for _, e := range conns {
		if e.client != nil {
			_ = e.client.Close()
		}
	}
}

// Status is one machine's agent connection, for diagnostics.
type Status struct {
	Machine   string `json:"machine"`
	Connected bool   `json:"connected"`
	Version   string `json:"version,omitempty"`
	Capture   string `json:"capture,omitempty"`
	LastError string `json:"last_error,omitempty"`
}

// Statuses lists the machines the pool knows about.
func (p *Pool) Statuses() []Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []Status
	for name, e := range p.conns {
		s := Status{Machine: name}
		if e.client != nil {
			select {
			case <-e.client.Done():
			default:
				s.Connected, s.Version, s.Capture = true, e.client.Hello().Version, e.client.Hello().Capture
			}
		}
		if e.lastErr != nil {
			s.LastError = e.lastErr.Error()
		}
		out = append(out, s)
	}
	return out
}

// ErrNoAgent means a desktop's guest agent is not connected, so features that need it
// (such as the browser tunnel) are unavailable there for now.
var ErrNoAgent = errors.New("the desktop's guest agent is not connected")

// Tunnel opens a TCP connection to address inside machine through its guest agent, waiting
// for the agent to connect if needed.
func (p *Pool) Tunnel(ctx context.Context, machine, address string) (net.Conn, error) {
	c := p.Client(ctx, machine)
	if c == nil {
		p.mu.Lock()
		var last error
		if e := p.conns[machine]; e != nil {
			last = e.lastErr
		}
		p.mu.Unlock()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if last != nil {
			return nil, fmt.Errorf("%w in %s: %v", ErrNoAgent, machine, last)
		}
		return nil, fmt.Errorf("%w in %s", ErrNoAgent, machine)
	}
	return c.Dial(ctx, address)
}
