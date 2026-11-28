//go:build windows

package proc

import (
	"os/exec"
	"syscall"
)

const (
	createNoWindow         = 0x08000000
	detachedProcess        = 0x00000008
	createNewProcessGroup  = 0x00000200
	createBreakawayFromJob = 0x01000000
)

// Quiet keeps a console program from opening a console window. The adf daemon has no
// console, so without this every smolvm.exe it starts would flash a window on screen.
func Quiet(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= createNoWindow
}

// Detach makes cmd outlive the process that starts it and the console it was started from.
// breakaway also takes it out of the parent's job object; starting fails when the job does
// not allow that, so callers retry without it.
func Detach(cmd *exec.Cmd, breakaway bool) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= detachedProcess | createNewProcessGroup
	if breakaway {
		cmd.SysProcAttr.CreationFlags |= createBreakawayFromJob
	} else {
		cmd.SysProcAttr.CreationFlags &^= createBreakawayFromJob
	}
}
