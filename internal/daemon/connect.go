package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/api"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/proc"
)

// Find returns a client for the running daemon, or an error if none answers.
func Find(ctx context.Context, dir string) (*api.Client, api.Info, error) {
	return find(ctx, dir, nil)
}

// find is Find with restart, when not nil, called to bring the daemon back if none runs.
func find(ctx context.Context, dir string, restart func(context.Context) error) (*api.Client, api.Info, error) {
	st, err := ReadState(dir)
	if err != nil {
		return nil, api.Info{}, err
	}
	c := api.NewClient(st.APIURL, st.Token)
	c.SetReauth(func(ctx context.Context) (string, string, error) {
		cur, err := ReadState(dir) // a restarted daemon publishes a new token
		if restart != nil && (err != nil || gone(ctx, cur)) {
			// The daemon is gone (it was stopped, which removes its state file, or crashed and
			// left it): a command line would start a new one, so a long-running client such
			// as 'adf mcp' does too. A daemon that is only slow is not gone (see gone). A
			// deliberate 'adf daemon stop' looks the same as a crash from here: the next
			// call starts the daemon again, which is what a command line does as well.
			if err = restart(ctx); err == nil {
				cur, err = ReadState(dir)
			}
		}
		if err != nil {
			return "", "", err
		}
		return cur.APIURL, cur.Token, nil
	})
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	info, err := c.Info(pctx)
	if err != nil {
		return nil, api.Info{}, fmt.Errorf("the adf daemon at %s (pid %d) does not answer: %w", st.APIURL, st.PID, err)
	}
	return c, info, nil
}

// StartOptions says how to start a daemon in the background.
type StartOptions struct {
	Exe  string   // the adf executable; empty means this one
	Args []string // arguments that run the daemon; empty means "daemon run"
	// Wait bounds how long to wait for it to answer; 0 means 20 seconds.
	Wait time.Duration
}

// Connect returns a client for the daemon, starting one in the background if none runs. A
// started daemon keeps running after this process exits and logs to LogPath(dir).
func Connect(ctx context.Context, dir string, o StartOptions) (*api.Client, api.Info, error) {
	restart := func(ctx context.Context) error {
		if _, _, err := Find(ctx, dir); err == nil {
			return nil // another client already brought it back
		}
		_, _, err := start(ctx, dir, o, nil)
		return err
	}
	if c, info, err := find(ctx, dir, restart); err == nil {
		return c, info, nil
	}
	return start(ctx, dir, o, restart)
}

// start spawns a daemon in the background and waits for it to answer.
func start(ctx context.Context, dir string, o StartOptions, restart func(context.Context) error) (*api.Client, api.Info, error) {
	if o.Exe == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, api.Info{}, err
		}
		o.Exe = exe
	}
	if len(o.Args) == 0 {
		o.Args = []string{"daemon", "run"}
	}
	if o.Wait == 0 {
		o.Wait = 20 * time.Second
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, api.Info{}, err
	}
	logf, err := os.OpenFile(LogPath(dir), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, api.Info{}, err
	}
	defer logf.Close()
	exited, err := spawnDaemon(o.Exe, o.Args, logf)
	if err != nil {
		return nil, api.Info{}, fmt.Errorf("start the adf daemon: %w", err)
	}

	deadline := time.Now().Add(o.Wait)
	for {
		if c, info, err := find(ctx, dir, restart); err == nil {
			return c, info, nil
		}
		select {
		case err := <-exited:
			// Another client may have started a daemon at the same moment; this one then
			// exits with ErrRunning, and the other one is the one to use.
			if c, info, ferr := waitFind(ctx, dir, restart, 5*time.Second); ferr == nil {
				return c, info, nil
			}
			return nil, api.Info{}, fmt.Errorf("the adf daemon exited (%v): %s", err, tail(LogPath(dir)))
		case <-ctx.Done():
			return nil, api.Info{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return nil, api.Info{}, fmt.Errorf("the adf daemon did not answer within %s; see %s", o.Wait, LogPath(dir))
		}
	}
}

func waitFind(ctx context.Context, dir string, restart func(context.Context) error, d time.Duration) (*api.Client, api.Info, error) {
	deadline := time.Now().Add(d)
	for {
		c, info, err := find(ctx, dir, restart)
		if err == nil || time.Now().After(deadline) {
			return c, info, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// spawnDaemon is spawn; tests replace it with a daemon that runs in the test process.
var spawnDaemon = spawn

// spawn starts the daemon detached from this process and its console. On Windows it first
// tries to leave this process's job object too, because terminals and agent hosts often kill
// their whole job when they close; when the job forbids that, it starts inside the job.
func spawn(exe string, args []string, log *os.File) (<-chan error, error) {
	start := func(breakaway bool) (*exec.Cmd, error) {
		cmd := exec.Command(exe, args...)
		cmd.Stdout, cmd.Stderr, cmd.Stdin = log, log, nil
		proc.Detach(cmd, breakaway)
		return cmd, cmd.Start()
	}
	cmd, err := start(true)
	if err != nil {
		cmd, err = start(false)
	}
	if err != nil {
		return nil, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	return exited, nil
}

// tail returns the last line of the daemon log, for error messages.
func tail(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "no log"
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// Stop asks the running daemon to shut down and waits for it to go.
func Stop(ctx context.Context, dir string) error {
	c, _, err := Find(ctx, dir)
	if err != nil {
		return err
	}
	if err := c.Shutdown(ctx); err != nil {
		return err
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, err := Find(ctx, dir); err != nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("the adf daemon did not stop within 10 s")
}

// answers reports whether the daemon described by st answers right now.
func answers(ctx context.Context, st State) bool {
	ctx, cancel := context.WithTimeout(ctx, answerTimeout)
	defer cancel()
	_, err := api.NewClient(st.APIURL, st.Token).Info(ctx)
	return err == nil
}

// answerTimeout bounds one /info probe; goneProbes is the wait before each probe.
var (
	answerTimeout = 2 * time.Second
	goneProbes    = []time.Duration{0, 250 * time.Millisecond, 750 * time.Millisecond, 1500 * time.Millisecond}
)

// gone reports whether the daemon described by st is really gone, so that a new one may be
// started. A daemon that is busy can be slow to answer /info while a client sees a reset, and
// starting a second one then only makes it exit with ErrRunning after a wait. So a process
// that no longer exists is gone at once; one that exists is probed with backoff, and when it
// still does not answer it counts as busy, not gone, as long as its port accepts connections.
func gone(ctx context.Context, st State) bool {
	if !proc.Alive(st.PID) {
		return true
	}
	for _, wait := range goneProbes {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
		if answers(ctx, st) {
			return false
		}
		if !proc.Alive(st.PID) {
			return true
		}
	}
	u, err := url.Parse(st.APIURL)
	if err != nil {
		return true
	}
	conn, err := net.DialTimeout("tcp", u.Host, time.Second)
	if err != nil {
		return true
	}
	conn.Close()
	return false
}
