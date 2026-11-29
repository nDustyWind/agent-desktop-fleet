// Command adf runs a fleet of sandboxed Linux desktops for AI agents.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"time"

	"github.com/spf13/cobra"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/activity"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentbin"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentclient"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/api"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/daemon"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/host"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

var version = "0.0.0-dev"

// app holds what commands need. It is built on first use so --help works without smolvm.
type app struct {
	smolvmPath string

	fleet  service.Fleet     // the daemon, or a local fleet with ADF_DAEMON=off
	rec    activity.Recorder // where front ends record their actions
	client *api.Client       // set when fleet is the daemon
	local  *fleet.Manager    // set when fleet runs in this process
	eg     *daemon.Egress    // egress for the fleet in this process, when it has guest agents
	rt     *smolvm.Client    // the runtime of the fleet in this process
}

// localMode reports whether commands run the fleet in-process instead of through the daemon.
func localMode() bool { return os.Getenv("ADF_DAEMON") == "off" }

// setup connects to the daemon, starting it if needed, or builds a local fleet.
func (a *app) setup() error {
	if a.fleet != nil {
		return nil
	}
	if localMode() {
		m, err := a.newManager(os.Stderr)
		if err != nil {
			return err
		}
		a.fleet, a.local = service.NewLocal(m), m
		if log := activityLog(); log != nil {
			a.rec = log // assigned only when non-nil, so the interface is never a typed nil
		}
		return nil
	}
	if _, err := findSmolvm(a.smolvmPath); err != nil {
		return err // say so now rather than as a daemon that exits at once
	}
	dir, err := daemon.Dir()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	opts := daemon.StartOptions{}
	if a.smolvmPath != "" {
		opts.Args = []string{"daemon", "run", "--smolvm", a.smolvmPath}
	}
	c, _, err := daemon.Connect(ctx, dir, opts)
	if err != nil {
		return fmt.Errorf("%w (set ADF_DAEMON=off to run without the daemon)", err)
	}
	a.fleet, a.rec, a.client = c, c, c
	return nil
}

// progress returns ctx with the daemon's progress messages printed to w. A local fleet
// already prints them through its log.
func (a *app) progress(ctx context.Context, w io.Writer) context.Context {
	if a.client == nil {
		return ctx
	}
	return fleet.WithProgress(ctx, func(msg string) { fmt.Fprintln(w, msg) })
}

// newManager builds the fleet that runs in this process: in the daemon, or everywhere
// with ADF_DAEMON=off.
func (a *app) newManager(log io.Writer) (*fleet.Manager, error) {
	bin, err := findSmolvm(a.smolvmPath)
	if err != nil {
		return nil, err
	}
	rt := smolvm.New(bin, runner.Exec{})
	a.rt = rt
	m := fleet.NewManager(rt, log)
	m.Host = host.Read
	m.PauseUnsupported = pauseUnsupported()
	m.FreezeSource = freezeSource()
	m.Forkable = os.Getenv("ADF_FORKABLE") != "0"
	m.PrebuiltImage = prebuiltImage()
	if m.Limits, err = limitsFromEnv(fleet.DefaultLimits()); err != nil {
		return nil, err
	}
	if os.Getenv("ADF_AGENT") != "off" {
		pool := &agentclient.Pool{Dial: agentclient.SmolvmExecDialer(bin), Log: log}
		tcp := agentTransport() == "tcp"
		if tcp {
			dir, err := activity.Dir()
			if err != nil {
				return nil, err
			}
			secret, err := agentclient.LoadSecret(filepath.Join(dir, "agent.key"))
			if err != nil {
				return nil, fmt.Errorf("guest agent secret: %w", err)
			}
			m.AgentPort = agentproto.GuestPort
			t := &agentclient.TCPAgent{
				Port:   m.AgentHostPort,
				Secret: secret,
				Exec: func(ctx context.Context, machine string, argv ...string) error {
					_, err := rt.Exec(ctx, machine, nil, argv...)
					return err
				},
				Detach: rt.ExecDetached,
			}
			pool.Dial = agentclient.EitherDialer(t, nil)
		}
		if agentbin.Available() {
			install := func(ctx context.Context, machine string, exec fleet.GuestExec) error {
				if !tcp {
					return agentclient.Install(ctx, exec, agentbin.Binary)
				}
				return agentclient.InstallWith(ctx, exec, copyInto(rt, machine), agentbin.Binary)
			}
			pool.Install = func(ctx context.Context, machine string) error {
				exec := func(ctx context.Context, stdin io.Reader, argv ...string) ([]byte, error) {
					return rt.Exec(ctx, machine, stdin, argv...)
				}
				return install(ctx, machine, exec)
			}
			m.PrepareGuest = func(ctx context.Context, exec fleet.GuestExec) error {
				return install(ctx, fleet.TemplateName, exec)
			}
		}
		m.Agents = pool
		if a.eg, err = newEgress(m, pool, rt, log); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// newEgress loads every desktop's egress rules from adf's data folder and returns the
// service that applies them.
func newEgress(m *fleet.Manager, pool *agentclient.Pool, rt *smolvm.Client, log io.Writer) (*daemon.Egress, error) {
	dir, err := activity.Dir()
	if err != nil {
		return nil, err
	}
	store := egress.FileStore{Path: filepath.Join(dir, "egress.json")}
	all, err := store.Load()
	if err != nil {
		return nil, fmt.Errorf("egress rules: %w", err)
	}
	gw := &egress.Gateway{Persist: store.Save}
	if err := gw.Load(all); err != nil && log != nil {
		fmt.Fprintf(log, "egress: some saved rules were skipped: %v\n", err)
	}
	return daemon.NewEgress(m, pool, gw, rt.UpdateEgress, log), nil
}

// egress returns the egress service: the daemon's, or this process's. Nil means none.
func (a *app) egress() service.Egress {
	if a.client != nil {
		return a.client
	}
	if a.eg != nil {
		return a.eg
	}
	return nil
}

// agentTransport is how adf reaches guest agents: "tcp" (a listening agent on a published
// port) on Windows, whose smolvm does not forward stdin to an exec, and "exec" (a long-lived
// `smolvm machine exec -i`) elsewhere. ADF_AGENT_TRANSPORT overrides it.
func agentTransport() string {
	switch t := os.Getenv("ADF_AGENT_TRANSPORT"); t {
	case "tcp", "exec":
		return t
	}
	if runtime.GOOS == "windows" {
		return "tcp"
	}
	return "exec"
}

// copyInto copies bytes into machine with `smolvm machine cp`, through a temp file.
func copyInto(rt *smolvm.Client, machine string) agentclient.CopyFunc {
	return func(ctx context.Context, data []byte, guestPath string) error {
		f, err := os.CreateTemp("", "adf-copy-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if _, err := f.Write(data); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		return rt.CopyTo(ctx, machine, f.Name(), guestPath)
	}
}

// freezeSource reports whether desktops branch from a paused template, which smolvm needs
// on Windows. ADF_FREEZE_SOURCE=1 or 0 overrides the platform default.
func freezeSource() bool {
	switch os.Getenv("ADF_FREEZE_SOURCE") {
	case "1":
		return true
	case "0":
		return false
	}
	return runtime.GOOS == "windows"
}

// findSmolvm returns the flag value, then smolvm on PATH, then the usual install locations.
func findSmolvm(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if p, err := exec.LookPath("smolvm"); err == nil {
		return p, nil
	}
	for _, p := range smolvmCandidates() {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, nil
		}
	}
	if runtime.GOOS == "windows" {
		return "", errors.New("smolvm not found: run install.ps1, or unzip smolvm's windows-x86_64 release from https://github.com/smol-machines/smolvm/releases and add it to PATH (or pass --smolvm C:\\path\\to\\smolvm.exe)")
	}
	return "", errors.New("smolvm not found: install it from https://github.com/smol-machines/smolvm or pass --smolvm PATH")
}

// smolvmCandidates lists where installers put smolvm when it is not on PATH.
func smolvmCandidates() []string {
	var out []string
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "windows" {
		if la := os.Getenv("LOCALAPPDATA"); la != "" {
			out = append(out,
				filepath.Join(la, "Programs", "adf", "smolvm", "smolvm.exe"), // install.ps1
				filepath.Join(la, "Programs", "smolvm", "smolvm.exe"),
				filepath.Join(la, "smolvm", "smolvm.exe"))
		}
		if home != "" {
			out = append(out, filepath.Join(home, ".smolvm", "smolvm.exe"))
		}
		return out
	}
	if home != "" {
		out = append(out, filepath.Join(home, ".smolvm", "smolvm"))
	}
	return out
}

func newRootCmd() *cobra.Command {
	a := &app{}
	root := &cobra.Command{
		Use:           "adf",
		Short:         "Run a fleet of sandboxed Linux desktops for AI agents",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&a.smolvmPath, "smolvm", os.Getenv("ADF_SMOLVM"), "path to the smolvm binary (env ADF_SMOLVM)")
	root.AddCommand(lifecycleCommands(a)...)
	root.AddCommand(actionCommands(a)...)
	root.AddCommand(daemonCommand(a))
	root.AddCommand(mcpCommand(a))
	root.AddCommand(browserCommand(a))
	root.AddCommand(egressCommand(a))
	root.AddCommand(forkCommand(a))
	root.AddCommand(profileCommand(a))
	root.AddCommand(recordCommand(a))
	root.AddCommand(cuaServerCommand(a))
	root.AddCommand(consoleCommand(a))
	root.AddCommand(skillCommand())
	return root
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := newRootCmd().ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "adf:", err)
		var ec *exitCodeError
		if errors.As(err, &ec) {
			os.Exit(ec.code)
		}
		os.Exit(1)
	}
}

// browser returns the browser service: the daemon's, or one in this process when the
// fleet runs here with guest agents. Nil means there is none.
func (a *app) browser() service.Browser {
	if a.client != nil {
		return a.client
	}
	if a.local != nil {
		if pool, ok := a.local.Agents.(*agentclient.Pool); ok && pool != nil {
			return daemon.NewBrowser(a.local, pool, a.eg, os.Stderr)
		}
	}
	return nil
}
