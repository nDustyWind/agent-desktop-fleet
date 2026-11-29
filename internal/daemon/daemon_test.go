package daemon

import (
	"bytes"
	"context"
	"errors"
	"image"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/activity"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agent"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentclient"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/api"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet/fleettest"
	adfimage "github.com/CodeGeek04/agent-desktop-fleet/internal/image"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/mcpserver"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

var testPNG = append([]byte("\x89PNG\r\n\x1a\n"), "fake image"...)

func newRuntime() *fleettest.Fake {
	rt := fleettest.New()
	rt.Machines[fleet.TemplateName] = &smolvm.Machine{Name: fleet.TemplateName, State: "running", Branchable: true,
		Labels: map[string]string{fleet.LabelRole: fleet.RoleTemplate}}
	rt.ExecFunc = func(_, _ string, argv []string) ([]byte, error) {
		switch {
		case argv[0] == "cat":
			return []byte(adfimage.Version), nil
		case len(argv) > 2 && argv[2] == "sh":
			return testPNG, nil
		case argv[0] == "sh" && strings.Contains(argv[len(argv)-1], "exit 3"):
			return []byte("partial"), &runner.ExitError{Name: "sh", Code: 3, Stderr: []byte("boom")}
		}
		return nil, nil
	}
	return rt
}

// startDaemon runs a daemon on a free port with state in a temp dir and returns a client.
func startDaemon(t *testing.T, m *fleet.Manager, pool *agentclient.Pool) (*api.Client, string, *runResult) {
	t.Helper()
	dir := t.TempDir()
	ready := make(chan State, 1)
	res := &runResult{done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		select {
		case <-res.done:
		case <-time.After(5 * time.Second):
			t.Error("daemon did not stop")
		}
	})
	go func() {
		defer close(res.done)
		res.err = Run(ctx, Config{Manager: m, Pool: pool, Version: "test", Addr: "127.0.0.1:0", Dir: dir,
			Ready: func(s State) { ready <- s }})
	}()
	select {
	case <-ready:
	case <-res.done:
		t.Fatalf("daemon exited: %v", res.err)
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not start")
	}
	c, info, err := Find(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Version != "test" || info.PID != os.Getpid() {
		t.Fatalf("info = %+v", info)
	}
	return c, dir, res
}

// startDaemonWith runs a daemon with cfg, filling in what every test daemon needs.
func startDaemonWith(t *testing.T, cfg Config) *api.Client {
	t.Helper()
	dir := t.TempDir()
	ready := make(chan State, 1)
	res := &runResult{done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		select {
		case <-res.done:
		case <-time.After(20 * time.Second):
			t.Error("daemon did not stop")
		}
	})
	cfg.Version, cfg.Addr, cfg.Dir = "test", "127.0.0.1:0", dir
	cfg.Ready = func(s State) { ready <- s }
	go func() {
		defer close(res.done)
		res.err = Run(ctx, cfg)
	}()
	select {
	case <-ready:
	case <-res.done:
		t.Fatalf("daemon exited: %v", res.err)
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not start")
	}
	c, _, err := Find(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// runResult is the outcome of Run; done is closed when it returns.
type runResult struct {
	done chan struct{}
	err  error
}

func testManager(rt *fleettest.Fake) *fleet.Manager {
	m := fleet.NewManager(rt, nil)
	m.Poll, m.Settle, m.ReadyTimeout = time.Millisecond, 0, time.Second
	return m
}

func TestClientDrivesTheFleetThroughTheDaemon(t *testing.T) {
	rt := newRuntime()
	m := testManager(rt)
	m.Limits.MaxRunning = 2
	c, _, _ := startDaemon(t, m, nil)
	ctx := context.Background()

	if err := c.EnsureTemplate(ctx); err != nil {
		t.Fatal(err)
	}
	d, err := c.CreateDesktop(ctx, "a")
	if err != nil || d.Name != "a" || d.State != "running" {
		t.Fatalf("create = %+v, %v", d, err)
	}
	if _, err := c.CreateDesktop(ctx, "a"); !errors.Is(err, fleet.ErrExists) {
		t.Fatalf("duplicate create: %v, want ErrExists across the wire", err)
	}
	if _, err := c.CreateDesktop(ctx, "Bad Name"); !errors.Is(err, fleet.ErrInvalidName) {
		t.Fatalf("bad name: %v", err)
	}
	if _, err := c.CreateDesktop(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateDesktop(ctx, "c"); !errors.Is(err, fleet.ErrNoCapacity) {
		t.Fatalf("third create: %v, want ErrNoCapacity", err)
	}
	ds, err := c.List(ctx)
	if err != nil || len(ds) != 2 {
		t.Fatalf("list = %+v, %v", ds, err)
	}

	comp := c.Computer("a")
	if err := comp.Click(ctx, 10, 20, ""); err != nil {
		t.Fatal(err)
	}
	if err := comp.Click(ctx, 99999, 0, ""); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("an out-of-screen click must fail with the validation message: %v", err)
	}
	png, err := comp.Screenshot(ctx)
	if err != nil || !bytes.Equal(png, testPNG) {
		t.Fatalf("screenshot = %q, %v", png, err)
	}
	found := false
	for _, call := range rt.Calls() {
		if strings.Contains(call, "exec adf-a env DISPLAY=:1 xdotool mousemove 10 20 click 1") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the click did not reach the desktop: %q", rt.Calls())
	}

	out, err := c.ExecStdin(ctx, "a", strings.NewReader("in"), "sh", "-c", "exit 3")
	var ee *runner.ExitError
	if !errors.As(err, &ee) || ee.Code != 3 || string(ee.Stderr) != "boom" || string(out) != "partial" {
		t.Fatalf("exec = %q, %v", out, err)
	}
	if _, err := c.ExecStdin(ctx, "Bad!", nil, "true"); !errors.Is(err, fleet.ErrInvalidName) {
		t.Fatalf("exec with a bad name: %v, want ErrInvalidName", err)
	}

	how, err := c.Sleep(ctx, "b")
	if err != nil || how != "paused" {
		t.Fatalf("sleep = %q, %v", how, err)
	}
	if err := c.Delete(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "b"); !errors.Is(err, fleet.ErrNotFound) {
		t.Fatalf("second delete: %v, want ErrNotFound", err)
	}
	capacity, err := c.Capacity(ctx)
	if err != nil || capacity.Running != 1 {
		t.Fatalf("capacity = %+v, %v", capacity, err)
	}
	if c.PauseUnsupported() != "" {
		t.Fatal("pause is supported in this test")
	}
}

func TestProgressStreamsThroughTheDaemon(t *testing.T) {
	rt := fleettest.New() // no template yet: EnsureTemplate builds it and reports each step
	rt.ExecFunc = func(_, _ string, argv []string) ([]byte, error) {
		if argv[0] == "cat" {
			return nil, errors.New("no version file")
		}
		return nil, nil
	}
	c, _, _ := startDaemon(t, testManager(rt), nil)
	var mu sync.Mutex
	var steps []string
	ctx := fleet.WithProgress(context.Background(), func(msg string) {
		mu.Lock()
		steps = append(steps, msg)
		mu.Unlock()
	})
	if err := c.EnsureTemplate(ctx); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(steps, "\n")
	if !strings.Contains(joined, "creating template") || !strings.Contains(joined, "installing desktop packages") {
		t.Fatalf("progress steps:\n%s", joined)
	}
}

func TestEventsReachTheLogAndLiveSubscribers(t *testing.T) {
	c, dir, _ := startDaemon(t, testManager(newRuntime()), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/v1/events/stream", nil)
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	c.Record(activity.Event{Desktop: "a", Source: activity.SourceAgent, Action: "click", OK: true})
	buf := make([]byte, 4096)
	var got strings.Builder
	for !strings.Contains(got.String(), `"action":"click"`) {
		n, err := resp.Body.Read(buf)
		if err != nil {
			t.Fatalf("event stream ended before the event: %v (%q)", err, got.String())
		}
		got.Write(buf[:n])
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		evs, _, _ := activity.Recent(activityPath(dir), 10)
		if len(evs) == 1 && evs[0].Action == "click" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("event not in the activity log: %+v", evs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestOnlyOneDaemonPerUser(t *testing.T) {
	_, dir, _ := startDaemon(t, testManager(newRuntime()), nil)
	err := Run(context.Background(), Config{Manager: testManager(newRuntime()), Addr: "127.0.0.1:0", Dir: dir})
	if !errors.Is(err, ErrRunning) {
		t.Fatalf("second daemon: %v, want ErrRunning", err)
	}
}

func TestShutdownStopsTheDaemonAndRemovesItsState(t *testing.T) {
	c, dir, res := startDaemon(t, testManager(newRuntime()), nil)
	if err := c.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-res.done:
		if res.err != nil {
			t.Fatal(res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not stop")
	}
	if _, err := ReadState(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state file left behind: %v", err)
	}
	if _, _, err := Find(context.Background(), dir); err == nil {
		t.Fatal("Find succeeded after shutdown")
	}
}

func TestWrongTokenIsRefused(t *testing.T) {
	c, _, _ := startDaemon(t, testManager(newRuntime()), nil)
	bad := api.NewClient(c.BaseURL, "wrong")
	if _, err := bad.List(context.Background()); err == nil {
		t.Fatal("a wrong token was accepted")
	}
}

// bearer adds the daemon token to MCP requests.
type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

func TestDaemonServesMCPOverHTTP(t *testing.T) {
	c, _, _ := startDaemon(t, testManager(newRuntime()), nil)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	transport := &mcp.StreamableClientTransport{Endpoint: c.BaseURL + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{token: c.Token, next: http.DefaultTransport}}}
	ctx := context.Background()
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "create_desktop", Arguments: map[string]any{"name": "m"}})
	if err != nil || res.IsError {
		t.Fatalf("create_desktop over HTTP: %v %+v", err, res)
	}
	if len(res.Content) != 2 {
		t.Fatalf("create_desktop returned %d items, want a note and a screenshot", len(res.Content))
	}
}

// The MCP server that `adf mcp` runs works unchanged on top of the daemon client.
func TestMCPServerOnTheDaemonClient(t *testing.T) {
	c, dir, _ := startDaemon(t, testManager(newRuntime()), nil)
	server := mcpserver.New(c, mcpserver.Options{Version: "test", Activity: c})
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"create_desktop", map[string]any{"name": "x"}},
		{"click", map[string]any{"desktop": "x", "x": 5, "y": 6}},
		{"type_text", map[string]any{"desktop": "x", "text": "secret", "screenshot": false}},
		{"run_command", map[string]any{"desktop": "x", "command": "echo hi"}},
		{"fleet_status", map[string]any{}},
		{"delete_desktop", map[string]any{"name": "x"}},
	} {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: call.tool, Arguments: call.args})
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", call.tool, err, res)
		}
	}
	// The MCP server records its tool calls through the client, and the daemon logs them.
	deadline := time.Now().Add(3 * time.Second)
	for {
		evs, _, _ := activity.Recent(activityPath(dir), 50)
		actions := map[string]bool{}
		for _, e := range evs {
			actions[e.Action] = true
			if e.Action == "type_text" && strings.Contains(e.Detail, "secret") {
				t.Fatal("typed text must never be logged")
			}
		}
		if actions["create_desktop"] && actions["click"] && actions["delete_desktop"] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("tool calls not logged: %+v", evs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// solidScreen is a capturer for a real agent in tests.
type solidScreen struct{}

func (solidScreen) Capture(context.Context) (image.Image, error) {
	return image.NewRGBA(image.Rect(0, 0, 32, 20)), nil
}

func TestDaemonUsesGuestAgentsAndStreamsFrames(t *testing.T) {
	rt := newRuntime()
	m := testManager(rt)
	var agentExecs sync.Map
	dial := func(_ context.Context, machine string) (io.ReadWriteCloser, error) {
		h2aR, h2aW := io.Pipe()
		a2hR, a2hW := io.Pipe()
		exec := func(_ context.Context, argv, _ []string, _ []byte) ([]byte, []byte, int, error) {
			agentExecs.Store(machine+" "+strings.Join(argv, " "), true)
			return nil, nil, 0, nil
		}
		go func() {
			_ = agent.Serve(context.Background(), h2aR, a2hW, agent.Options{Exec: exec, Capture: solidScreen{}})
			_ = a2hW.Close()
		}()
		return pipeConnForTest{Reader: a2hR, Writer: h2aW, closers: []io.Closer{h2aW, a2hR}}, nil
	}
	pool := &agentclient.Pool{Dial: dial}
	c, _, _ := startDaemon(t, m, pool)
	ctx := context.Background()
	if _, err := c.CreateDesktop(ctx, "g"); err != nil {
		t.Fatal(err)
	}
	if pool.Client(ctx, "adf-g") == nil {
		t.Fatal("no agent connection")
	}
	if err := c.Computer("g").Click(ctx, 1, 2, ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := agentExecs.Load("adf-g env DISPLAY=:1 xdotool mousemove 1 2 click 1"); !ok {
		t.Fatal("the click did not go through the guest agent")
	}
	png, err := c.Computer("g").Screenshot(ctx)
	if err != nil || !bytes.HasPrefix(png, []byte("\x89PNG")) {
		t.Fatalf("screenshot through the agent: %v", err)
	}
	u, err := c.Usage(ctx, "g")
	if err == nil && u.MemTotalBytes < 0 {
		t.Fatalf("usage = %+v", u)
	}

	sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(sctx, http.MethodGet, c.BaseURL+"/v1/desktops/g/stream?fps=10", nil)
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "multipart/x-mixed-replace") {
		t.Fatalf("content type %q", resp.Header.Get("Content-Type"))
	}
	buf := make([]byte, 8192)
	var got bytes.Buffer
	for !bytes.Contains(got.Bytes(), []byte{0xFF, 0xD8, 0xFF}) {
		n, err := resp.Body.Read(buf)
		if err != nil {
			t.Fatalf("stream ended without a JPEG frame: %v", err)
		}
		got.Write(buf[:n])
	}
}

type pipeConnForTest struct {
	io.Reader
	io.Writer
	closers []io.Closer
}

func (p pipeConnForTest) Close() error {
	for _, c := range p.closers {
		_ = c.Close()
	}
	return nil
}

// A client that Connect returned follows its daemon even when it was stopped: the next call
// starts a new one, like a command line does, instead of failing until someone else does.
func TestConnectedClientRestartsAStoppedDaemon(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	var stops []func()
	starts := 0
	old := spawnDaemon
	defer func() { spawnDaemon = old }()
	spawnDaemon = func(string, []string, *os.File) (<-chan error, error) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		ready := make(chan State, 1)
		go func() {
			done <- Run(ctx, Config{Manager: testManager(newRuntime()), Version: "test", Addr: "127.0.0.1:0", Dir: dir,
				Ready: func(s State) { ready <- s }})
		}()
		mu.Lock()
		starts++
		var once sync.Once
		stops = append(stops, func() { once.Do(func() { cancel(); <-done }) })
		mu.Unlock()
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
		}
		return make(chan error), nil
	}
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, stop := range stops {
			stop()
		}
	}()

	ctx := context.Background()
	c, _, err := Connect(ctx, dir, StartOptions{Exe: "unused"})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	first := stops[0]
	mu.Unlock()
	first() // the daemon stops, and with it its state file
	if _, err := ReadState(dir); err == nil {
		t.Fatal("a stopped daemon left its state file")
	}
	if _, err := c.Info(ctx); err != nil {
		t.Fatalf("a call after the daemon stopped = %v, want the client to start a new daemon", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if starts != 2 {
		t.Fatalf("daemons started = %d, want 2", starts)
	}
}
