// Package cdp is a small Chrome DevTools Protocol client: one WebSocket to a browser, with
// flattened sessions for its pages. It knows nothing about particular domains; callers
// send methods and receive events by name.
package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// DialFunc opens a TCP connection to the browser's DevTools address.
type DialFunc func(ctx context.Context, addr string) (net.Conn, error)

// Version is the browser's /json/version document.
type Version struct {
	Browser         string `json:"Browser"`
	ProtocolVersion string `json:"Protocol-Version"`
	UserAgent       string `json:"User-Agent"`
	WebSocketURL    string `json:"webSocketDebuggerUrl"`
}

// Error is a protocol error returned by the browser.
type Error struct {
	Method  string
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("%s: %s", e.Method, e.Message)
	if e.Data != "" {
		msg += " (" + e.Data + ")"
	}
	return msg
}

// ErrClosed is returned by calls on a connection that has ended.
var ErrClosed = errors.New("devtools connection closed")

// Event is a message the browser pushed.
type Event struct {
	Method    string
	SessionID string
	Params    json.RawMessage
}

// Conn is one connection to a browser. It is safe for concurrent use.
type Conn struct {
	ws      *websocket.Conn
	version Version

	wmu sync.Mutex

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan reply
	subs    map[int]func(Event)
	nextSub int
	err     error
	done    chan struct{}
}

type reply struct {
	Result json.RawMessage
	Error  *Error
}

type message struct {
	ID        int64           `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *Error          `json:"error,omitempty"`
}

// HTTPClient returns an HTTP client whose connections go through dial.
func HTTPClient(dial DialFunc) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) { return dial(ctx, addr) },
		Proxy:       nil,
		// Each request is a fresh tunnel, which is cheap; idle ones would only hold it open.
		DisableKeepAlives: true,
	}}
}

// FetchVersion reads /json/version from the DevTools HTTP endpoint at addr (host:port).
func FetchVersion(ctx context.Context, dial DialFunc, addr string) (Version, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/json/version", nil)
	if err != nil {
		return Version{}, err
	}
	res, err := HTTPClient(dial).Do(req)
	if err != nil {
		return Version{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return Version{}, fmt.Errorf("devtools /json/version: %s: %s", res.Status, strings.TrimSpace(string(b)))
	}
	var v Version
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil {
		return Version{}, fmt.Errorf("devtools /json/version: %w", err)
	}
	if v.WebSocketURL == "" {
		return Version{}, errors.New("devtools /json/version has no webSocketDebuggerUrl")
	}
	return v, nil
}

// dialTimeout bounds Dial when its context has no deadline: a Chromium that is hung accepts
// the connection and never answers.
var dialTimeout = 30 * time.Second

// Dial connects to the browser whose DevTools HTTP endpoint is at addr.
func Dial(ctx context.Context, dial DialFunc, addr string) (*Conn, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, dialTimeout)
		defer cancel()
	}
	v, err := FetchVersion(ctx, dial, addr)
	if err != nil {
		return nil, err
	}
	ws, _, err := websocket.Dial(ctx, v.WebSocketURL, &websocket.DialOptions{HTTPClient: HTTPClient(dial)})
	if err != nil {
		return nil, fmt.Errorf("devtools websocket: %w", err)
	}
	ws.SetReadLimit(512 << 20) // full-page screenshots arrive as one message
	c := &Conn{ws: ws, version: v, pending: map[int64]chan reply{}, subs: map[int]func(Event){}, done: make(chan struct{})}
	go c.readLoop()
	return c, nil
}

// Version returns what the browser said about itself.
func (c *Conn) Version() Version { return c.version }

// Done is closed when the connection ends.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err returns why the connection ended, or nil while it is open.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Close ends the connection.
func (c *Conn) Close() error {
	err := c.ws.Close(websocket.StatusNormalClosure, "")
	c.shutdown(ErrClosed)
	return err
}

func (c *Conn) shutdown(cause error) {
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
	close(c.done)
}

func (c *Conn) readLoop() {
	ctx := context.Background()
	for {
		_, data, err := c.ws.Read(ctx)
		if err != nil {
			_ = c.ws.CloseNow()
			c.shutdown(fmt.Errorf("%w: %v", ErrClosed, err))
			return
		}
		var m message
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		if m.ID != 0 {
			c.mu.Lock()
			ch := c.pending[m.ID]
			delete(c.pending, m.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- reply{Result: m.Result, Error: m.Error}
			}
			continue
		}
		if m.Method == "" {
			continue
		}
		ev := Event{Method: m.Method, SessionID: m.SessionID, Params: m.Params}
		c.mu.Lock()
		fns := make([]func(Event), 0, len(c.subs))
		for _, fn := range c.subs {
			fns = append(fns, fn)
		}
		c.mu.Unlock()
		for _, fn := range fns {
			fn(ev)
		}
	}
}

// Subscribe calls fn for every event until the returned function is called. fn runs on
// the connection's reader: it must not block, and must not wait for a Call.
func (c *Conn) Subscribe(fn func(Event)) (cancel func()) {
	c.mu.Lock()
	c.nextSub++
	id := c.nextSub
	c.subs[id] = fn
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.subs, id)
		c.mu.Unlock()
	}
}

// defaultCallTimeout bounds a call whose context has no deadline. Chromium that is out of
// memory or hung accepts calls and never answers, which would block the caller for good.
var defaultCallTimeout = 2 * time.Minute

// Call sends method to the browser (sessionID "") or to an attached session, and decodes
// the result into result unless it is nil. A call whose context has no deadline gives up
// after defaultCallTimeout.
func (c *Conn) Call(ctx context.Context, sessionID, method string, params, result any) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultCallTimeout)
		defer cancel()
		err := c.call(ctx, sessionID, method, params, result)
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%s: the browser did not answer within %s (it may be hung or out of memory): %w",
				method, defaultCallTimeout, err)
		}
		return err
	}
	return c.call(ctx, sessionID, method, params, result)
}

func (c *Conn) call(ctx context.Context, sessionID, method string, params, result any) error {
	var p json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		p = b
	}
	ch := make(chan reply, 1)
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return err
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	c.mu.Unlock()

	b, err := json.Marshal(message{ID: id, Method: method, Params: p, SessionID: sessionID})
	if err != nil {
		return err
	}
	c.wmu.Lock()
	werr := c.ws.Write(ctx, websocket.MessageText, b)
	c.wmu.Unlock()
	if werr != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("%s: %w", method, werr)
	}
	select {
	case r, ok := <-ch:
		if !ok {
			return fmt.Errorf("%s: %w", method, c.Err())
		}
		if r.Error != nil {
			r.Error.Method = method
			return r.Error
		}
		if result != nil && len(r.Result) > 0 {
			if err := json.Unmarshal(r.Result, result); err != nil {
				return fmt.Errorf("%s: decode result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

// WaitEvent waits for the first event that match accepts. Register it before triggering
// the event (call it in a goroutine, or use Expect).
func (c *Conn) WaitEvent(ctx context.Context, match func(Event) bool) (Event, error) {
	w := c.Expect(match)
	return w.Wait(ctx)
}

// Waiter is a pending wait for one event.
type Waiter struct {
	ch     chan Event
	cancel func()
	conn   *Conn
}

// Expect starts listening for the first event that match accepts, so a caller can
// trigger the event afterwards without missing it.
func (c *Conn) Expect(match func(Event) bool) *Waiter {
	w := &Waiter{ch: make(chan Event, 1), conn: c}
	var once sync.Once
	w.cancel = c.Subscribe(func(ev Event) {
		if match(ev) {
			once.Do(func() { w.ch <- ev })
		}
	})
	return w
}

// Wait returns the event, or an error when ctx ends or the connection closes first.
func (w *Waiter) Wait(ctx context.Context) (Event, error) {
	defer w.cancel()
	select {
	case ev := <-w.ch:
		return ev, nil
	case <-ctx.Done():
		return Event{}, ctx.Err()
	case <-w.conn.done:
		return Event{}, w.conn.Err()
	}
}

// Cancel stops listening.
func (w *Waiter) Cancel() { w.cancel() }

// WaitTimeout is Wait with a timeout instead of a context.
func (w *Waiter) WaitTimeout(d time.Duration) (Event, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return w.Wait(ctx)
}

// Send writes a call now and returns a channel that receives its outcome. Calls sent one
// after another reach the browser in that order, even though their replies are awaited
// later, which matters for a page held until it is set up: its setup calls must precede
// the call that resumes it, but some only reply once it runs.
func (c *Conn) Send(ctx context.Context, sessionID, method string, params any) <-chan error {
	out := make(chan error, 1)
	var p json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			out <- err
			return out
		}
		p = b
	}
	ch := make(chan reply, 1)
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		out <- err
		return out
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	c.mu.Unlock()
	b, _ := json.Marshal(message{ID: id, Method: method, Params: p, SessionID: sessionID})
	c.wmu.Lock()
	werr := c.ws.Write(ctx, websocket.MessageText, b)
	c.wmu.Unlock()
	if werr != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		out <- fmt.Errorf("%s: %w", method, werr)
		return out
	}
	go func() {
		select {
		case r, ok := <-ch:
			switch {
			case !ok:
				out <- fmt.Errorf("%s: %w", method, c.Err())
			case r.Error != nil:
				r.Error.Method = method
				out <- r.Error
			default:
				out <- nil
			}
		case <-ctx.Done():
			c.mu.Lock()
			delete(c.pending, id)
			c.mu.Unlock()
			out <- fmt.Errorf("%s: %w", method, ctx.Err())
		}
	}()
	return out
}
