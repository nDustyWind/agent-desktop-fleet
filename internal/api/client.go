package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/activity"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
)

// Client talks to the adf daemon. It implements service.Fleet and activity.Recorder.
type Client struct {
	BaseURL string // such as http://127.0.0.1:7400
	Token   string
	HTTP    *http.Client

	pauseMu  sync.Mutex
	pauseAt  time.Time // when pauseMsg was fetched; zero means not cached
	pauseMsg string

	evOnce sync.Once
	evCh   chan activity.Event
}

var (
	_ service.Fleet     = (*Client)(nil)
	_ activity.Recorder = (*Client)(nil)
)

// NewClient returns a client for the daemon at baseURL. Connections are kept alive and
// reused, which matters on Windows, where every new connection and process costs more.
func NewClient(baseURL, token string) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 64
	tr.MaxIdleConnsPerHost = 64
	tr.Proxy = nil // the daemon is on loopback; never send it through a system proxy
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Token: token, HTTP: &http.Client{Transport: tr}}
}

func (c *Client) url(path string, q url.Values) string {
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func (c *Client) newRequest(ctx context.Context, method, path string, q url.Values, body any) (*http.Request, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url(path, q), rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// readError turns a failed response into an error.
func readError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var we WireError
	if json.Unmarshal(b, &we) == nil && we.Kind != "" {
		return fromWire(we)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return &RemoteError{Kind: KindUnauthorized, Message: "the adf daemon refused the token; it was probably restarted, so run the command again (an 'adf mcp' server needs restarting only if this keeps happening)"}
	}
	return fmt.Errorf("adf daemon: %s: %s", resp.Status, strings.TrimSpace(string(b)))
}

// do sends a JSON request and decodes a JSON response into out (unless out is nil).
func (c *Client) do(ctx context.Context, method, path string, q url.Values, body, out any) error {
	req, err := c.newRequest(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("reach the adf daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return readError(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// doProgress is do for long calls: when ctx carries a progress function, the daemon's steps
// are passed to it as they happen.
func (c *Client) doProgress(ctx context.Context, method, path string, body, out any) error {
	progress := fleet.ProgressFrom(ctx)
	if progress == nil {
		return c.do(ctx, method, path, nil, body, out)
	}
	req, err := c.newRequest(ctx, method, path, nil, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/x-ndjson")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("reach the adf daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return readError(resp)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		var line struct {
			Progress *string         `json:"progress"`
			Result   json.RawMessage `json:"result"`
			Error    *WireError      `json:"error"`
		}
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			return fmt.Errorf("adf daemon sent a bad progress line: %w", err)
		}
		switch {
		case line.Progress != nil:
			progress(*line.Progress)
		case line.Error != nil:
			return fromWire(*line.Error)
		case line.Result != nil:
			if out == nil {
				return nil
			}
			return json.Unmarshal(line.Result, out)
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return errors.New("the adf daemon ended the response without a result")
}

func desktopPath(name string, rest string) string {
	return "/v1/desktops/" + url.PathEscape(name) + rest
}

// Info returns what the daemon says about itself.
func (c *Client) Info(ctx context.Context) (Info, error) {
	var info Info
	err := c.do(ctx, http.MethodGet, "/v1/info", nil, nil, &info)
	return info, err
}

// EnsureTemplate implements service.Fleet.
func (c *Client) EnsureTemplate(ctx context.Context) error {
	return c.doProgress(ctx, http.MethodPost, "/v1/template/ensure", nil, nil)
}

// WarmTemplate implements service.Fleet.
func (c *Client) WarmTemplate(ctx context.Context) error {
	return c.doProgress(ctx, http.MethodPost, "/v1/template/warm", nil, nil)
}

// TemplateState implements service.Fleet.
func (c *Client) TemplateState(ctx context.Context) (string, error) {
	var out struct {
		State string `json:"state"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/template", nil, nil, &out)
	return out.State, err
}

// List implements service.Fleet.
func (c *Client) List(ctx context.Context) ([]fleet.Desktop, error) {
	var out struct {
		Desktops []fleet.Desktop `json:"desktops"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/desktops", nil, nil, &out)
	return out.Desktops, err
}

// CreateDesktop implements service.Fleet.
func (c *Client) CreateDesktop(ctx context.Context, name string) (fleet.Desktop, error) {
	var d fleet.Desktop
	err := c.doProgress(ctx, http.MethodPost, "/v1/desktops", map[string]string{"name": name}, &d)
	return d, err
}

// Delete implements service.Fleet.
func (c *Client) Delete(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, desktopPath(name, ""), nil, nil, nil)
}

// Start implements service.Fleet.
func (c *Client) Start(ctx context.Context, name string) error {
	return c.doProgress(ctx, http.MethodPost, desktopPath(name, "/start"), nil, nil)
}

// Stop implements service.Fleet.
func (c *Client) Stop(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodPost, desktopPath(name, "/stop"), nil, nil, nil)
}

// Sleep implements service.Fleet.
func (c *Client) Sleep(ctx context.Context, name string) (string, error) {
	var out struct {
		Result string `json:"result"`
	}
	err := c.do(ctx, http.MethodPost, desktopPath(name, "/sleep"), nil, nil, &out)
	return out.Result, err
}

// Capacity implements service.Fleet.
func (c *Client) Capacity(ctx context.Context) (fleet.Capacity, error) {
	var out fleet.Capacity
	err := c.do(ctx, http.MethodGet, "/v1/capacity", nil, nil, &out)
	return out, err
}

// pauseTTL is how long a PauseUnsupported answer is reused. The daemon can learn at run time
// that pausing does not work, so the answer is not kept forever, but 'adf idle' and 'adf status'
// ask several times in a row and must not pay a round trip (up to 5 s) for each.
const pauseTTL = 30 * time.Second

// PauseUnsupported implements service.Fleet. When the daemon cannot be asked it returns a
// reason rather than "", which would claim that pausing works; that answer is not cached.
func (c *Client) PauseUnsupported() string {
	c.pauseMu.Lock()
	defer c.pauseMu.Unlock()
	if !c.pauseAt.IsZero() && time.Since(c.pauseAt) < pauseTTL {
		return c.pauseMsg
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	info, err := c.Info(ctx)
	if err != nil {
		return "the adf daemon did not say whether pausing works"
	}
	c.pauseAt, c.pauseMsg = time.Now(), info.PauseUnsupported
	return c.pauseMsg
}

// ExecStdin implements service.Fleet.
func (c *Client) ExecStdin(ctx context.Context, name string, stdin io.Reader, argv ...string) ([]byte, error) {
	req := ExecRequest{Argv: argv}
	if stdin != nil {
		b, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		req.Stdin, req.HasStdin = b, true
	}
	// A zero exit is ExecResponse; a non-zero exit is a WireError of KindExit that also
	// carries stdout. Both arrive with status 200, so read one struct holding either.
	var out WireError
	if err := c.do(ctx, http.MethodPost, desktopPath(name, "/exec"), nil, req, &out); err != nil {
		return nil, err
	}
	if out.Kind == "" {
		return out.Stdout, nil
	}
	err := fromWire(out)
	var ee *runner.ExitError
	if errors.As(err, &ee) {
		ee.Args = argv[1:]
	}
	return out.Stdout, err
}

// Usage implements service.Fleet.
func (c *Client) Usage(ctx context.Context, name string) (fleet.Usage, error) {
	var u fleet.Usage
	err := c.do(ctx, http.MethodGet, desktopPath(name, "/usage"), nil, nil, &u)
	return u, err
}

// Shutdown asks the daemon to stop.
func (c *Client) Shutdown(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/v1/shutdown", nil, nil, nil)
}

// Agents returns the daemon's guest agent connections.
func (c *Client) Agents(ctx context.Context) (json.RawMessage, error) {
	var out struct {
		Agents json.RawMessage `json:"agents"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/agents", nil, nil, &out)
	return out.Agents, err
}

// Record implements activity.Recorder. Events go to the daemon in order on a background
// sender, so recording never slows an action down; an event is dropped if the daemon is
// unreachable, as the activity log never fails an action either.
func (c *Client) Record(e activity.Event) {
	c.evOnce.Do(func() {
		c.evCh = make(chan activity.Event, 1024)
		go func() {
			for e := range c.evCh {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				_ = c.do(ctx, http.MethodPost, "/v1/events", nil, e, nil)
				cancel()
			}
		}()
	})
	select {
	case c.evCh <- e:
	default:
	}
}

// Computer implements service.Fleet.
func (c *Client) Computer(name string) computer.Actions { return &remoteComputer{c: c, name: name} }

type remoteComputer struct {
	c    *Client
	name string
}

var _ computer.Actions = (*remoteComputer)(nil)

func (r *remoteComputer) act(ctx context.Context, a Action) (ActResult, error) {
	var res ActResult
	err := r.c.do(ctx, http.MethodPost, desktopPath(r.name, "/act"), nil, a, &res)
	return res, err
}

func (r *remoteComputer) do(ctx context.Context, a Action) error {
	_, err := r.act(ctx, a)
	return err
}

func (r *remoteComputer) image(ctx context.Context, q url.Values) ([]byte, error) {
	req, err := r.c.newRequest(ctx, http.MethodGet, desktopPath(r.name, "/screenshot"), q, nil)
	if err != nil {
		return nil, err
	}
	resp, err := r.c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reach the adf daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, readError(resp)
	}
	return io.ReadAll(resp.Body)
}

func (r *remoteComputer) Screenshot(ctx context.Context) ([]byte, error) {
	return r.image(ctx, url.Values{"format": {"png"}})
}

func (r *remoteComputer) ScreenshotJPEG(ctx context.Context, quality int) ([]byte, error) {
	return r.image(ctx, url.Values{"format": {"jpeg"}, "quality": {strconv.Itoa(quality)}})
}

func (r *remoteComputer) CursorPosition(ctx context.Context) (int, int, error) {
	res, err := r.act(ctx, Action{Action: ActCursorPosition})
	return res.X, res.Y, err
}

func (r *remoteComputer) Move(ctx context.Context, x, y int) error {
	return r.do(ctx, Action{Action: ActMove, X: x, Y: y})
}

func (r *remoteComputer) Click(ctx context.Context, x, y int, b computer.Button) error {
	return r.do(ctx, Action{Action: ActClick, X: x, Y: y, Button: string(b)})
}

func (r *remoteComputer) DoubleClick(ctx context.Context, x, y int, b computer.Button) error {
	return r.do(ctx, Action{Action: ActDoubleClick, X: x, Y: y, Button: string(b)})
}

func (r *remoteComputer) ClickAt(ctx context.Context, at *computer.Point, b computer.Button, times int) error {
	return r.do(ctx, Action{Action: ActClickAt, At: at, Button: string(b), Times: times})
}

func (r *remoteComputer) MouseDown(ctx context.Context, at *computer.Point, b computer.Button) error {
	return r.do(ctx, Action{Action: ActMouseDown, At: at, Button: string(b)})
}

func (r *remoteComputer) MouseUp(ctx context.Context, at *computer.Point, b computer.Button) error {
	return r.do(ctx, Action{Action: ActMouseUp, At: at, Button: string(b)})
}

func (r *remoteComputer) Drag(ctx context.Context, x1, y1, x2, y2 int) error {
	return r.do(ctx, Action{Action: ActDrag, X: x1, Y: y1, ToX: x2, ToY: y2})
}

func (r *remoteComputer) DragPath(ctx context.Context, path []computer.Point, b computer.Button) error {
	return r.do(ctx, Action{Action: ActDragPath, Path: path, Button: string(b)})
}

func (r *remoteComputer) DragTo(ctx context.Context, x, y int, b computer.Button) error {
	return r.do(ctx, Action{Action: ActDragTo, X: x, Y: y, Button: string(b)})
}

func (r *remoteComputer) Scroll(ctx context.Context, x, y int, dir computer.Direction, amount int) error {
	return r.do(ctx, Action{Action: ActScroll, X: x, Y: y, Direction: string(dir), Amount: amount})
}

func (r *remoteComputer) ScrollAt(ctx context.Context, at *computer.Point, dir computer.Direction, amount int) error {
	return r.do(ctx, Action{Action: ActScrollAt, At: at, Direction: string(dir), Amount: amount})
}

func (r *remoteComputer) Type(ctx context.Context, text string) error {
	return r.do(ctx, Action{Action: ActType, Text: text})
}

func (r *remoteComputer) Key(ctx context.Context, combo string) error {
	return r.do(ctx, Action{Action: ActKey, Keys: combo})
}

func (r *remoteComputer) KeyDown(ctx context.Context, key string) error {
	return r.do(ctx, Action{Action: ActKeyDown, Keys: key})
}

func (r *remoteComputer) KeyUp(ctx context.Context, key string) error {
	return r.do(ctx, Action{Action: ActKeyUp, Keys: key})
}
