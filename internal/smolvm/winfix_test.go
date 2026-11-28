package smolvm

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
)

// winHost acts like smolvm 1.37.7 on Windows for one machine.
type winHost struct {
	mu       sync.Mutex
	running  bool
	pid      int
	stopErr  bool // stop fails with os error 1920
	stopDoes bool // ...after stopping the machine anyway
	owned    int  // starts that fail with "another launch still owns this machine"
	stale    func() bool
	calls    []string
}

func cantAccess() error {
	return &runner.ExitError{Name: "smolvm", Code: 1, Stderr: []byte(
		`{"error":{"code":"SMOLVM_ERROR","message":"io operation failed: The file cannot be accessed by the system. (os error 1920)"}}`)}
}

func (h *winHost) Run(_ context.Context, _ io.Reader, _ string, args ...string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	sub := args[1]
	h.calls = append(h.calls, sub)
	switch sub {
	case "ls":
		state, pid := "stopped", "null"
		if h.running {
			state, pid = "running", fmt.Sprint(h.pid)
		}
		return []byte(fmt.Sprintf(`[{"name":"vm","state":%q,"pid":%s}]`, state, pid)), nil
	case "stop":
		if h.stopErr {
			if h.stopDoes {
				h.running = false
			}
			return nil, cantAccess()
		}
		h.running = false
	case "start":
		if h.stale != nil && h.stale() {
			return nil, cantAccess()
		}
		if h.owned > 0 {
			h.owned--
			return nil, &runner.ExitError{Name: "smolvm", Code: 1, Stderr: []byte(
				`{"error":{"code":"SMOLVM_ERROR","message":"admit VM startup: another launch still owns this machine"}}`)}
		}
		h.running = true
	case "delete":
		if h.running {
			return nil, cantAccess()
		}
	}
	return nil, nil
}

func (h *winHost) kill(pid int) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if pid != h.pid {
		return fmt.Errorf("killed pid %d, want %d", pid, h.pid)
	}
	h.calls = append(h.calls, "kill")
	h.running = false
	return nil
}

func (h *winHost) called() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.calls, " ")
}

// vmFolder makes a machine folder like smolvm's, with one live socket file and some
// regular files, and returns it.
func vmFolder(t *testing.T, vms string) string {
	t.Helper()
	dir := filepath.Join(vms, "c849")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"name": "vm\n", "control.sock": "57461", "storage.raw": "disk"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	l, err := net.Listen("unix", filepath.Join(dir, "agent.sock"))
	if err != nil {
		t.Skipf("no AF_UNIX sockets here: %v", err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	return dir
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil || !os.IsNotExist(err) }

func newWinClient(h *winHost, vms string) *Client {
	c := New("smolvm", h)
	c.VMsDir, c.Kill, c.PollInterval = vms, h.kill, time.Millisecond
	return c
}

func TestStopThatKeepsRunningEndsTheProcessAndClearsSockets(t *testing.T) {
	vms := shortTemp(t)
	dir := vmFolder(t, vms)
	h := &winHost{running: true, pid: 4242, stopErr: true}
	c := newWinClient(h, vms)
	if err := c.Stop(ctx, "vm"); err != nil {
		t.Fatal(err)
	}
	if got := h.called(); !strings.Contains(got, "stop exec") || !strings.Contains(got, "kill") {
		t.Fatalf("calls = %q, want stop, a sync exec, then the process ended", got)
	}
	if exists(filepath.Join(dir, "agent.sock")) {
		t.Fatal("the stale socket is still there")
	}
	for _, keep := range []string{"name", "control.sock", "storage.raw"} {
		if !exists(filepath.Join(dir, keep)) {
			t.Fatalf("%s was removed; only sockets may go", keep)
		}
	}
}

func TestStopThatStoppedAnywayDoesNotKill(t *testing.T) {
	h := &winHost{running: true, pid: 4242, stopErr: true, stopDoes: true}
	if err := newWinClient(h, "").Stop(ctx, "vm"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(h.called(), "kill") {
		t.Fatalf("calls = %q: a stopped machine must not be killed", h.called())
	}
}

func TestStartRetriesAfterStaleSocketsAndLaunchRecord(t *testing.T) {
	vms := shortTemp(t)
	dir := vmFolder(t, vms)
	h := &winHost{pid: 7, owned: 2, stale: func() bool { return exists(filepath.Join(dir, "agent.sock")) }}
	if err := newWinClient(h, vms).Start(ctx, "vm", false); err != nil {
		t.Fatal(err)
	}
	if got := h.called(); got != "start start start start" {
		t.Fatalf("calls = %q, want a failed start, its socket cleared, two owned retries, then success", got)
	}
}

func TestDeleteOfRunningMachineEndsItFirst(t *testing.T) {
	h := &winHost{running: true, pid: 99}
	if err := newWinClient(h, "").Delete(ctx, "vm", false); err != nil {
		t.Fatal(err)
	}
	if got := h.called(); !strings.HasPrefix(got, "delete ls") || !strings.HasSuffix(got, "kill ls delete") {
		t.Fatalf("calls = %q", got)
	}
}

func TestOtherStopErrorsAreReturnedUnchanged(t *testing.T) {
	f := &runner.Fake{Results: []runner.Result{{Err: &runner.ExitError{Name: "smolvm", Code: 1,
		Stderr: []byte(`{"error":{"code":"NOT_FOUND","message":"vm not found: vm"}}`)}}}}
	c := New("smolvm", f)
	if err := c.Stop(ctx, "vm"); !IsNotFound(err) {
		t.Fatalf("got %v, want not found", err)
	}
	if len(f.Calls) != 1 {
		t.Fatalf("%d calls, want only the stop", len(f.Calls))
	}
}

// shortTemp is a temp folder with a short path: socket paths are limited to about 100 bytes.
func shortTemp(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}
