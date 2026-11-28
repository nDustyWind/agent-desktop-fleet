// Package smolvm drives smolvm: through its HTTP API (`smolvm serve`) when the adf daemon runs
// one, and through the CLI otherwise and for what the API does not cover.
package smolvm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
)

// Machine is one entry of `smolvm machine ls --json`.
type Machine struct {
	Name          string            `json:"name"`
	State         string            `json:"state"`
	PID           int               `json:"pid"`
	Image         string            `json:"image"`
	CPUs          int               `json:"cpus"`
	MemoryMiB     int               `json:"memory_mib"`
	Labels        map[string]string `json:"labels"`
	Branchable    bool              `json:"branchable"`
	ParentMachine string            `json:"parent_machine"`
	CreatedAt     int64             `json:"created_at"`
}

// Client runs smolvm commands.
type Client struct {
	Bin    string
	Runner runner.Runner

	// VMsDir is smolvm's folder of per-machine folders, used to clear stale socket files
	// after a failed stop on Windows (see winfix.go). Empty skips that step.
	VMsDir string
	// Kill ends a process; nil uses os.Process.Kill. PollInterval paces the waits of the
	// Windows workarounds. Both are for tests.
	Kill         func(pid int) error
	PollInterval time.Duration
	// Log, if set, reports when a workaround is used.
	Log func(format string, args ...any)

	// API, when up, carries lists, lifecycle calls and execs instead of one CLI process per
	// call. The CLI still creates machines, sets labels and reads stats, and takes over
	// whenever the API cannot be reached.
	API *API

	labelsMu sync.Mutex
	labels   map[string]labelEntry // by machine name, from the last CLI list
	labelsAt time.Time
}

// New returns a client for the smolvm binary at bin.
func New(bin string, r runner.Runner) *Client {
	return &Client{Bin: bin, Runner: r, VMsDir: defaultVMsDir()}
}

// machine runs `smolvm machine SUB --error-format json ARGS...`.
func (c *Client) machine(ctx context.Context, stdin io.Reader, sub string, args ...string) ([]byte, error) {
	full := append([]string{"machine", sub, "--error-format", "json"}, args...)
	out, err := c.Runner.Run(ctx, stdin, c.Bin, full...)
	if err != nil {
		return out, parseError(err)
	}
	return out, nil
}

// List returns all machines.
func (c *Client) List(ctx context.Context) ([]Machine, error) {
	if c.API.Up() {
		ms, err := c.API.list(ctx)
		if err == nil {
			if out, ok := c.withLabels(ms); ok {
				return out, nil
			}
		} else if !errors.Is(err, errAPIDown) {
			return nil, err
		}
	}
	return c.cliList(ctx)
}

// cliList lists machines with the CLI, which also reports their labels, and remembers them.
func (c *Client) cliList(ctx context.Context) ([]Machine, error) {
	out, err := c.machine(ctx, nil, "ls", "--json")
	if err != nil {
		return nil, err
	}
	var ms []Machine
	if err := json.Unmarshal(out, &ms); err != nil {
		return nil, fmt.Errorf("parse smolvm machine ls: %w", err)
	}
	c.rememberLabels(ms)
	return ms, nil
}

// viaAPI runs api when the API is up, and cli when it is down or could not be reached.
func (c *Client) viaAPI(api, cli func() error) error {
	if c.API.Up() {
		if err := api(); !errors.Is(err, errAPIDown) {
			return err
		}
	}
	return cli()
}

// CreateOpts configures a new machine.
type CreateOpts struct {
	Name       string
	Image      string
	CPUs       int
	MemoryMiB  int
	OverlayGiB int
	Net        bool
	Labels     map[string]string
	// Ports publishes guest TCP ports on the host as "HOST:GUEST". A machine that publishes a
	// port gets a real network device instead of TSI, and only such a machine can be
	// branched into children that publish ports of their own.
	Ports []string
}

// BranchOpts configures a branch of a running branchable machine.
type BranchOpts struct {
	From   string
	Name   string
	Labels map[string]string
	// FreezeSource pauses the source and branches from its checkpoint. Windows hosts need
	// it: smolvm cannot keep a branch source running there.
	FreezeSource bool
	// Ports publishes the child's guest ports as "HOST:GUEST". The source must publish a
	// port itself (see CreateOpts.Ports).
	Ports []string
	// Branchable makes the child a branch source itself, so it can be forked in turn.
	Branchable bool
}

// labelArgs returns --label flags in a stable order.
func labelArgs(labels map[string]string) []string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var args []string
	for _, k := range keys {
		args = append(args, "--label", k+"="+labels[k])
	}
	return args
}

// Create defines a machine without starting it.
func (c *Client) Create(ctx context.Context, o CreateOpts) error {
	args := []string{"--name", o.Name, "--image", o.Image,
		"--cpus", strconv.Itoa(o.CPUs), "--mem", strconv.Itoa(o.MemoryMiB), "--overlay", strconv.Itoa(o.OverlayGiB)}
	if o.Net {
		args = append(args, "--net")
	}
	for _, p := range o.Ports {
		args = append(args, "-p", p)
	}
	args = append(args, labelArgs(o.Labels)...)
	_, err := c.machine(ctx, nil, "create", args...)
	c.forgetLabels(o.Name)
	return err
}

// Start boots a machine. A branchable machine can be branched while it runs.
func (c *Client) Start(ctx context.Context, name string, branchable bool) error {
	args := []string{"--name", name}
	if branchable {
		args = append(args, "--branchable")
	}
	start := func() error {
		return c.viaAPI(func() error { return c.API.start(ctx, name, branchable) }, func() error {
			_, err := c.machine(ctx, nil, "start", args...)
			return err
		})
	}
	err := start()
	// Windows: sockets left by a failed stop, or a launch record that is about to clear.
	for retry := 0; retry < 10 && (isCantAccess(err) || isLaunchOwned(err)); retry++ {
		if isCantAccess(err) {
			c.removeStaleSockets(name)
		}
		if serr := c.sleep(ctx, c.poll()*2); serr != nil {
			return serr
		}
		err = start()
	}
	return err
}

// Branch creates a running copy-on-write child of a running branchable machine.
func (c *Client) Branch(ctx context.Context, o BranchOpts) error {
	args := append([]string{"--from", o.From, "--name", o.Name}, labelArgs(o.Labels)...)
	if o.FreezeSource {
		args = append(args, "--freeze-source")
	}
	if o.Branchable {
		args = append(args, "--branchable")
	}
	for _, p := range o.Ports {
		args = append(args, "-p", p)
	}
	c.forgetLabels(o.Name)
	return c.viaAPI(func() error { return c.API.branch(ctx, o) }, func() error {
		_, err := c.machine(ctx, nil, "branch", args...)
		return err
	})
}

// Stop stops a machine. If smolvm's stop fails with the Windows socket error, the guest's
// disks are synced, the machine's process is ended if it is still running, and its stale
// sockets are removed, so the next start works.
func (c *Client) Stop(ctx context.Context, name string) error {
	err := c.viaAPI(func() error { return c.API.stop(ctx, name) }, func() error {
		_, err := c.machine(ctx, nil, "stop", "--name", name)
		return err
	})
	if !isCantAccess(err) {
		return err
	}
	if c.Log != nil {
		c.Log("smolvm: stop of %s failed (%v); finishing it", name, err)
	}
	syncCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	_, _ = c.machine(syncCtx, nil, "exec", "--name", name, "--", "sync")
	cancel()
	if err := c.forceStop(ctx, name); err != nil {
		return err
	}
	c.removeStaleSockets(name)
	return nil
}

// Delete removes a machine. cascade also removes children branched from it.
func (c *Client) Delete(ctx context.Context, name string, cascade bool) error {
	args := []string{"--name", name, "--force"}
	if cascade {
		args = append(args, "--cascade")
	}
	c.forgetLabels(name)
	err := c.viaAPI(func() error { return c.API.delete(ctx, name, cascade) }, func() error {
		_, err := c.machine(ctx, nil, "delete", args...)
		return err
	})
	if isCantAccess(err) {
		// Windows: deleting a running machine stops it first, which hits the same error.
		if ferr := c.forceStop(ctx, name); ferr != nil {
			return ferr
		}
		c.removeStaleSockets(name)
		_, err = c.machine(ctx, nil, "delete", args...)
	}
	return err
}

// Exec runs argv inside a running machine and returns its stdout. A non-zero exit of the
// guest command comes back as *runner.ExitError with the guest's stderr.
func (c *Client) Exec(ctx context.Context, name string, stdin io.Reader, argv ...string) ([]byte, error) {
	if c.API.Up() {
		var in []byte
		if stdin != nil {
			b, err := io.ReadAll(stdin)
			if err != nil {
				return nil, err
			}
			if b == nil {
				b = []byte{}
			}
			in, stdin = b, bytes.NewReader(b) // the CLI gets it if the API cannot take it
		}
		out, err := c.API.exec(ctx, name, in, false, argv)
		if !errors.Is(err, errAPIDown) && !errors.Is(err, errStdinNotText) {
			return out, err
		}
	}
	args := []string{"--name", name}
	if stdin != nil {
		args = append(args, "-i")
	}
	args = append(args, "--")
	args = append(args, argv...)
	return c.machine(ctx, stdin, "exec", args...)
}

// Version returns the output of `smolvm --version`, such as "smolvm 1.37.7".
func (c *Client) Version(ctx context.Context) (string, error) {
	out, err := c.Runner.Run(ctx, nil, c.Bin, "--version")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// MemoryStats is guest memory as reported by `smolvm machine stats`.
type MemoryStats struct {
	TotalBytes     int64 `json:"total_bytes"`
	UsedBytes      int64 `json:"used_bytes"`
	AvailableBytes int64 `json:"available_bytes"`
}

// Stats is a running machine's resource use, as seen inside the guest.
type Stats struct {
	CPUPercent float64     `json:"cpu_percent"`
	Memory     MemoryStats `json:"memory"`
}

// Stats samples a running machine's CPU and memory. It takes about half a second.
func (c *Client) Stats(ctx context.Context, name string) (Stats, error) {
	out, err := c.machine(ctx, nil, "stats", "--name", name, "--json")
	if err != nil {
		return Stats{}, err
	}
	var s Stats
	if err := json.Unmarshal(out, &s); err != nil {
		return Stats{}, fmt.Errorf("parse smolvm machine stats: %w", err)
	}
	return s, nil
}

// Pause saves a running machine's memory and disk, then stops it. Resume continues it
// exactly where it was. A paused machine uses no memory.
func (c *Client) Pause(ctx context.Context, name string) error {
	return c.viaAPI(func() error { return c.API.pause(ctx, name) }, func() error {
		_, err := c.machine(ctx, nil, "pause", "--name", name)
		return err
	})
}

// Resume continues a paused machine.
func (c *Client) Resume(ctx context.Context, name string) error {
	return c.viaAPI(func() error { return c.API.resume(ctx, name) }, func() error {
		_, err := c.machine(ctx, nil, "resume", "--name", name)
		return err
	})
}

// CopyTo copies a host file into a running machine. Unlike exec with stdin, it works on
// every host: smolvm on Windows does not forward stdin to `machine exec -i`.
func (c *Client) CopyTo(ctx context.Context, name, hostPath, guestPath string) error {
	_, err := c.Runner.Run(ctx, nil, c.Bin, "machine", "cp", "--error-format", "json", hostPath, name+":"+guestPath)
	if err != nil {
		return parseError(err)
	}
	return nil
}

// ExecDetached starts argv in a running machine and returns without waiting; the process
// keeps running after this call.
func (c *Client) ExecDetached(ctx context.Context, name string, argv ...string) error {
	return c.viaAPI(func() error {
		_, err := c.API.exec(ctx, name, nil, true, argv)
		return err
	}, func() error {
		args := append([]string{"--name", name, "-d", "--"}, argv...)
		_, err := c.machine(ctx, nil, "exec", args...)
		return err
	})
}

// UpdateEgress sets a machine's allow list. allowAll lets it reach everything, otherwise it
// may reach only its own loopback. On a running machine this applies at once, but only if
// the machine was started with an allow list; otherwise smolvm refuses until it is stopped.
func (c *Client) UpdateEgress(ctx context.Context, name string, allowAll bool) error {
	args := []string{"--name", name, "--reset-allow-list"}
	if allowAll {
		args = append(args, "--allow-cidr", "0.0.0.0/0", "--allow-cidr", "::/0")
	} else {
		args = append(args, "--outbound-localhost-only")
	}
	_, err := c.machine(ctx, nil, "update", args...)
	return err
}

// Label sets and removes labels on a machine. Labels are host-side metadata, so this works
// while the machine runs or is frozen.
func (c *Client) Label(ctx context.Context, name string, set map[string]string, remove []string) error {
	args := append([]string{"--name", name}, labelArgs(set)...)
	for _, k := range remove {
		args = append(args, "--remove-label", k)
	}
	_, err := c.machine(ctx, nil, "update", args...)
	c.forgetLabels(name)
	return err
}
