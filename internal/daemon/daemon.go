// Package daemon runs adfd: the one long-lived process that owns the fleet on this computer.
// Every front end (the CLI, each `adf mcp` started by an agent, `adf cua-server`, the web
// console) is a client of it, so capacity checks, the machine list and guest agent
// connections have a single owner instead of one per process.
//
// It serves, on one loopback address (127.0.0.1:7400 by default):
//
//	/v1/...  the API (package api), bearer token from the state file
//	/mcp     MCP over streamable HTTP, same token
//	/        the web console, with its own token in the link it prints
package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/activity"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentbin"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentclient"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/api"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/browser"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/console"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/events"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/httpauth"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/mcpserver"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/recording"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

// DefaultAddr is where the daemon listens unless told otherwise.
const DefaultAddr = "127.0.0.1:7400"

// Config configures the daemon.
type Config struct {
	Manager *fleet.Manager
	Pool    *agentclient.Pool // nil runs without guest agents
	// Egress routes desktops' connections through the host; nil leaves it out.
	Egress  *Egress
	Version string
	// Addr is the listen address. If it is taken by another program the daemon listens on a
	// free loopback port instead and publishes that.
	Addr      string
	Token     string // API token; empty generates one
	IdlePause time.Duration
	AdfPath   string // shown in the console's empty state
	Dir       string // state directory; empty means Dir()
	Log       io.Writer
	// Smolvm, when set, is the runtime client to give a `smolvm serve` API: the daemon starts
	// the server once it holds the lock, and the client uses it while it is up.
	Smolvm *smolvm.Client
	// Ready, when set, is called once the daemon serves.
	Ready func(State)
}

// Run serves until ctx is done or a client asks it to shut down. It returns ErrRunning if
// another daemon already runs for this user.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	if cfg.Addr == "" {
		cfg.Addr = DefaultAddr
	}
	if cfg.Dir == "" {
		d, err := Dir()
		if err != nil {
			return err
		}
		cfg.Dir = d
	}
	lock, err := acquire(cfg.Dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if cfg.Smolvm != nil {
		defer startSmolvmAPI(ctx, cfg)()
	}

	token := cfg.Token
	if token == "" {
		if token, err = httpauth.NewToken(); err != nil {
			return err
		}
	}
	consoleToken, err := stableToken(cfg.Dir, "console.token")
	if err != nil {
		return err
	}
	ln, err := listen(cfg.Addr, cfg.Log)
	if err != nil {
		return err
	}
	base := "http://" + ln.Addr().String()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	m := cfg.Manager
	if m.ListTTL == 0 {
		// This process is now the only one changing machines, so lists can be shared.
		m.ListTTL = 2 * time.Second
	}
	if cfg.Pool != nil {
		m.Agents = cfg.Pool
		defer cfg.Pool.Close()
	}
	logPath := activityPath(cfg.Dir)
	bus := &events.Bus{Log: &activity.Log{Path: logPath}}
	bus.Seed()
	raw := service.NewLocal(m)
	rec := &recording.Recorder{Dir: filepath.Join(cfg.Dir, "recordings"),
		Capture: func(ctx context.Context, desktop string) ([]byte, error) {
			return raw.Computer(desktop).ScreenshotJPEG(ctx, 70)
		}}
	if err := rec.Load(); err != nil && cfg.Log != nil {
		fmt.Fprintf(cfg.Log, "recordings: %v\n", err)
	}
	defer rec.StopAll(context.Background())
	prevDeleted := m.Deleted
	m.Deleted = func(name string) {
		_, _ = rec.Stop(context.Background(), name) // a recording ends with its desktop
		if prevDeleted != nil {
			prevDeleted(name)
		}
	}
	var svc service.Fleet = recordedFleet{Fleet: raw, rec: rec}
	started := time.Now()
	var br *browser.Manager
	if cfg.Pool != nil { // the browser is reached through the guest agent
		br = NewBrowser(m, cfg.Pool, cfg.Egress, cfg.Log)
		defer br.Close()
	}
	recs := recordings{rec: rec, m: m}

	info := func() api.Info {
		return api.Info{
			Version: cfg.Version, PID: os.Getpid(), OS: runtime.GOOS,
			PauseUnsupported: m.PauseBlocked(), FreezeSource: m.FreezeSource,
			ConsoleURL: base + "/?t=" + consoleToken, MCPURL: base + "/mcp",
			StartedAt: started.UTC().Format(time.RFC3339), AgentEmbedded: agentbin.Available(),
			SmolvmAPI: cfg.Smolvm != nil && cfg.Smolvm.API.Up(),
		}
	}
	apiOpts := api.ServerOptions{
		Fleet: svc, Token: token, Info: info, Recorder: bus, Touch: bus.Touch, Subscribe: bus.Subscribe,
		ActivityPath: logPath, IdempotencyDir: cfg.Dir, Stream: streamer(cfg.Manager, cfg.Pool), Shutdown: cancel,
		Agents: func() any {
			if cfg.Pool == nil {
				return []agentclient.Status{}
			}
			return cfg.Pool.Statuses()
		},
	}
	if br != nil {
		apiOpts.Browser = recordedBrowser{Manager: br, rec: rec}
	}
	apiOpts.Recordings = recs
	if cfg.Egress != nil {
		apiOpts.Egress = cfg.Egress
	}
	apiSrv := api.NewServer(apiOpts)
	mcpOpts := mcpserver.Options{Version: cfg.Version, Settle: mcpserver.DefaultSettle, Activity: bus}
	if br != nil {
		mcpOpts.Browser = recordedBrowser{Manager: br, rec: rec}
	}
	mcpOpts.Recordings = recs
	if cfg.Egress != nil {
		mcpOpts.Egress = cfg.Egress
	}
	mcpSrv := mcpserver.New(svc, mcpOpts)
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv },
		&mcp.StreamableHTTPOptions{Stateless: true})
	con := console.New(svc, console.Options{Token: consoleToken, ActivityPath: logPath, Recorder: bus,
		IdlePause: cfg.IdlePause, AdfPath: cfg.AdfPath})

	mux := http.NewServeMux()
	mux.Handle("/v1/", apiSrv.Handler())
	mux.Handle("/mcp", httpauth.RequireToken(token, mcpHandler))
	mux.Handle("/", con.Handler())

	go con.RunCollector(ctx)
	go runIdlePauser(ctx, m, bus, cfg.IdlePause)

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	st := State{PID: os.Getpid(), Version: cfg.Version, APIURL: base, Token: token,
		ConsoleURL: base + "/?t=" + consoleToken, StartedAt: started.UTC().Format(time.RFC3339)}
	if err := writeState(cfg.Dir, st); err != nil {
		_ = srv.Close()
		return fmt.Errorf("publish daemon state: %w", err)
	}
	defer removeState(cfg.Dir, st.PID)
	fmt.Fprintf(cfg.Log, "adf daemon %s serving %s (pid %d)\n", cfg.Version, base, st.PID)
	if cfg.Ready != nil {
		cfg.Ready(st)
	}

	select {
	case <-ctx.Done():
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	_ = srv.Shutdown(shutdownCtx)
	fmt.Fprintln(cfg.Log, "adf daemon stopped")
	return nil
}

func activityPath(dir string) string { return filepath.Join(dir, "activity.jsonl") }

// listen binds addr, or a free loopback port when addr is taken by something else.
func listen(addr string, log io.Writer) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err == nil {
		return ln, nil
	}
	ln, ferr := net.Listen("tcp", "127.0.0.1:0")
	if ferr != nil {
		return nil, fmt.Errorf("listen on %s: %w", addr, err)
	}
	fmt.Fprintf(log, "%s is in use (%v); serving on %s instead\n", addr, err, ln.Addr())
	return ln, nil
}

// runIdlePauser pauses idle desktops once a minute. Activity comes from the bus, which
// sees every front end's actions, so it works with or without the activity log.
func runIdlePauser(ctx context.Context, m *fleet.Manager, bus *events.Bus, idle time.Duration) {
	if idle <= 0 {
		return
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = m.PauseIdle(ctx, bus.LastActive(), idle, time.Now())
		}
	}
}

// streamer pushes frames from a desktop's guest agent, which skips unchanged frames. The
// latest frame wins: a slow viewer gets fewer frames rather than holding up the agent
// connection, which also carries that desktop's actions.
func streamer(m *fleet.Manager, pool *agentclient.Pool) func(ctx context.Context, desktop string, fps, quality int, fn func([]byte) error) error {
	if pool == nil {
		return nil
	}
	return func(ctx context.Context, desktop string, fps, quality int, fn func([]byte) error) error {
		machine, err := m.Machine(ctx, desktop)
		if err != nil {
			return err
		}
		c := pool.Client(ctx, machine)
		if c == nil {
			return errors.New("no guest agent")
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		latest := make(chan []byte, 1)
		go func() {
			_ = c.Stream(ctx, agentproto.StreamParams{Format: agentproto.FormatJPEG, Quality: quality, FPS: fps, KeepaliveMS: 2000},
				func(_ agentproto.CaptureResult, frame []byte) {
					select {
					case <-latest:
					default:
					}
					latest <- frame
				})
			cancel()
		}()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case frame := <-latest:
				if err := fn(frame); err != nil {
					return err
				}
			}
		}
	}
}
