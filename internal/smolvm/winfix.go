package smolvm

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// Workarounds for smolvm 1.37.7 on Windows, found on a real Windows 11 host:
//
//   - `machine stop` (CLI and `smolvm serve` API alike) fails with "The file cannot be
//     accessed by the system. (os error 1920)". Sometimes the machine has stopped anyway,
//     sometimes it keeps running. Windows returns that error when a program opens an
//     AF_UNIX socket file as a regular file, and smolvm keeps several in a machine's folder.
//   - A machine stopped that way leaves those socket files behind, and the next `machine
//     start` fails with the same error ("create agent manager").
//   - Right after, a start can briefly fail with "another launch still owns this machine".
//
// Both stop and start succeed once the machine's process has exited and the stale socket
// files are removed. These helpers do only that, and only when smolvm reports one of these
// errors, so other hosts and fixed smolvm versions never reach them.

const (
	errCantAccessFile = "os error 1920"
	errLaunchOwned    = "another launch still owns this machine"

	errnoCantAccessFile = syscall.Errno(1920) // ERROR_CANT_ACCESS_FILE
)

func isCantAccess(err error) bool {
	return err != nil && strings.Contains(err.Error(), errCantAccessFile)
}

func isLaunchOwned(err error) bool {
	return err != nil && strings.Contains(err.Error(), errLaunchOwned)
}

// defaultVMsDir is where smolvm keeps one folder per machine. smolvm cannot be pointed
// elsewhere on Windows (--state-dir is Linux-only), so the default is the real location.
func defaultVMsDir() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	if d := os.Getenv("LOCALAPPDATA"); d != "" {
		return filepath.Join(d, "smolvm", "vms")
	}
	return ""
}

func killPID(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

func (c *Client) poll() time.Duration {
	if c.PollInterval > 0 {
		return c.PollInterval
	}
	return 500 * time.Millisecond
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// find returns the machine called name, or nil.
func (c *Client) find(ctx context.Context, name string) (*Machine, error) {
	ms, err := c.List(ctx)
	if err != nil {
		return nil, err
	}
	for i := range ms {
		if ms[i].Name == name {
			return &ms[i], nil
		}
	}
	return nil, nil
}

// forceStop makes sure name's process has exited, waiting first in case smolvm's own stop
// is still finishing, and then ending the process. The guest's disks were synced before.
func (c *Client) forceStop(ctx context.Context, name string) error {
	wait := 20 * c.poll() // 10 s by default
	deadline := time.Now().Add(wait)
	killed := false
	for {
		m, err := c.find(ctx, name)
		if err != nil {
			return err
		}
		if m == nil || m.State != "running" || m.PID == 0 {
			return nil
		}
		if !killed && time.Now().After(deadline) {
			kill := c.Kill
			if kill == nil {
				kill = killPID
			}
			if c.Log != nil {
				c.Log("smolvm: stop of %s did not finish; ending its process %d", name, m.PID)
			}
			if err := kill(m.PID); err != nil {
				return err
			}
			killed = true
			deadline = time.Now().Add(wait)
		} else if killed && time.Now().After(deadline) {
			return &Error{Code: "INVALID_STATE", Message: "machine " + name + " is still running after its process was ended"}
		}
		if err := c.sleep(ctx, c.poll()); err != nil {
			return err
		}
	}
}

// removeStaleSockets deletes the socket files left in a stopped machine's folder. It does
// nothing when the folder is unknown. Only sockets go: Windows reports them as irregular or
// socket files, or refuses to stat them at all.
func (c *Client) removeStaleSockets(name string) {
	if c.VMsDir == "" {
		return
	}
	dirs, err := os.ReadDir(c.VMsDir)
	if err != nil {
		return
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(c.VMsDir, d.Name())
		got, err := os.ReadFile(filepath.Join(dir, "name"))
		if err != nil || strings.TrimSpace(string(got)) != name {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			info, err := os.Lstat(p)
			var errno syscall.Errno
			switch {
			case err == nil && info.Mode()&(fs.ModeSocket|fs.ModeIrregular) != 0:
			case err != nil && errors.As(err, &errno) && errno == errnoCantAccessFile:
			default:
				continue
			}
			if err := os.Remove(p); err == nil && c.Log != nil {
				c.Log("smolvm: removed stale socket %s", p)
			}
		}
		return
	}
}
