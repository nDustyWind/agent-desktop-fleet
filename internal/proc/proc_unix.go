//go:build !windows

package proc

import (
	"os/exec"
	"syscall"
)

// Quiet does nothing outside Windows.
func Quiet(*exec.Cmd) {}

// Detach starts cmd in its own session, so it outlives the terminal it was started from.
// The breakaway flag only matters on Windows.
func Detach(cmd *exec.Cmd, _ bool) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
}

// Alive reports whether a process with this pid exists.
func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
