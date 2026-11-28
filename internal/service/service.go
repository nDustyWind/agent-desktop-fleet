// Package service is the one interface adf's front ends (CLI, MCP server, Cua server, web
// console) program against. Local runs the fleet in this process; the daemon client in
// package api reaches the adf daemon, which owns the fleet for every process on the computer.
package service

import (
	"context"
	"io"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
)

// Fleet manages and drives desktops.
type Fleet interface {
	EnsureTemplate(ctx context.Context) error
	WarmTemplate(ctx context.Context) error
	TemplateState(ctx context.Context) (string, error)
	List(ctx context.Context) ([]fleet.Desktop, error)
	CreateDesktop(ctx context.Context, name string) (fleet.Desktop, error)
	Delete(ctx context.Context, name string) error
	Start(ctx context.Context, name string) error
	Stop(ctx context.Context, name string) error
	// Sleep pauses a desktop where pausing works and stops it otherwise; it reports which.
	Sleep(ctx context.Context, name string) (string, error)
	Capacity(ctx context.Context) (fleet.Capacity, error)
	// PauseUnsupported explains why desktops cannot be paused here, or is empty.
	PauseUnsupported() string
	// ExecStdin runs argv in a desktop. A non-zero exit is *runner.ExitError.
	ExecStdin(ctx context.Context, name string, stdin io.Reader, argv ...string) ([]byte, error)
	Computer(name string) computer.Actions
	Usage(ctx context.Context, name string) (fleet.Usage, error)
}

// Local is a Fleet backed by a Manager in this process.
type Local struct {
	*fleet.Manager
}

var _ Fleet = Local{}

// NewLocal returns a Fleet for m.
func NewLocal(m *fleet.Manager) Local { return Local{Manager: m} }

// PauseUnsupported implements Fleet.
func (l Local) PauseUnsupported() string { return l.Manager.PauseUnsupported }

// Computer implements Fleet.
func (l Local) Computer(name string) computer.Actions { return l.Manager.Computer(name) }
