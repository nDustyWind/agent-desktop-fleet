// Package service is the one interface adf's front ends (CLI, MCP server, Cua server, web
// console) program against. Local runs the fleet in this process; the daemon client in
// package api reaches the adf daemon, which owns the fleet for every process on the computer.
package service

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/browser"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/recording"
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
	// Create makes a desktop, from the template or from a profile.
	Create(ctx context.Context, name string, opts fleet.CreateOptions) (fleet.Desktop, error)
	// Fork makes running copies of a running desktop.
	Fork(ctx context.Context, from string, names ...string) ([]fleet.Desktop, error)
	// SaveProfile saves a desktop as a profile that new desktops can start from.
	SaveProfile(ctx context.Context, desktop, profile string) (fleet.Profile, error)
	Profiles(ctx context.Context) ([]fleet.Profile, error)
	DeleteProfile(ctx context.Context, name string) error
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

// Browser drives Chromium inside desktops: tabs, isolated contexts with their own proxies,
// snapshots with element refs, actions, extraction and fan-out runs.
type Browser interface {
	Tabs(ctx context.Context, desktop string) ([]browser.Tab, error)
	Open(ctx context.Context, desktop string, req browser.OpenRequest) (browser.Tab, error)
	CloseTab(ctx context.Context, desktop, tab string) error
	Contexts(ctx context.Context, desktop string) ([]browser.Context, error)
	NewContext(ctx context.Context, desktop string, req browser.ContextRequest) (browser.Context, error)
	CloseContext(ctx context.Context, desktop, id string) error
	Navigate(ctx context.Context, desktop, tab string, req browser.NavigateRequest) (browser.Tab, error)
	Snapshot(ctx context.Context, desktop, tab string, req browser.SnapshotRequest) (browser.Snapshot, error)
	Act(ctx context.Context, desktop, tab string, req browser.ActRequest) (browser.ActResult, error)
	Extract(ctx context.Context, desktop, tab string, req browser.ExtractRequest) (browser.ExtractResult, error)
	Eval(ctx context.Context, desktop, tab, expression string) (json.RawMessage, error)
	Screenshot(ctx context.Context, desktop, tab string, req browser.ScreenshotRequest) ([]byte, error)
	Run(ctx context.Context, req browser.RunRequest) (browser.RunResult, error)
}

var _ Browser = (*browser.Manager)(nil)

// Egress routes desktops' outbound connections through the host: upstream proxies with
// rotation and failover, allow and deny lists, and strict mode, which lets nothing out but
// what goes through adf.
type Egress interface {
	EgressStatus(ctx context.Context, desktop string) (EgressStatus, error)
	// SetEgress replaces a desktop's rules and applies them.
	SetEgress(ctx context.Context, desktop string, r egress.Rules) (EgressStatus, error)
	// ClearEgress removes a desktop's rules: it goes direct again, as if never set up.
	ClearEgress(ctx context.Context, desktop string) error
	// EgressFlows returns up to n recent connections, newest first (0 for all kept).
	EgressFlows(ctx context.Context, desktop string, n int) ([]egress.Flow, error)
}

// EgressStatus is a desktop's egress setup and what it has done.
type EgressStatus struct {
	Desktop string `json:"desktop"`
	// Enabled means the desktop has rules; without them it reaches the network directly.
	Enabled bool         `json:"enabled"`
	Rules   egress.Rules `json:"rules"` // passwords hidden
	Summary string       `json:"summary"`
	// Proxy is where apps in the desktop reach adf's local proxy, once the desktop's agent
	// runs it. Commands adf runs there get it in HTTP_PROXY and friends.
	Proxy    string               `json:"proxy,omitempty"`
	Totals   egress.Totals        `json:"totals"`
	DownTill map[string]time.Time `json:"proxies_down,omitempty"` // proxies tried last until then
	// Note says what applying the rules took, such as restarting the desktop.
	Note string `json:"note,omitempty"`
}

// Recordings keeps trajectories of desktops: every action with screen frames before and
// after it. The daemon records; clients start, stop, read and export.
type Recordings interface {
	StartRecording(ctx context.Context, desktop string, o recording.StartOptions) (recording.Recording, error)
	StopRecording(ctx context.Context, desktop string) (recording.Recording, error)
	Recordings(ctx context.Context) ([]recording.Recording, error)
	Recording(ctx context.Context, id string) (recording.Recording, []recording.Step, error)
	RecordingFrame(ctx context.Context, id, frame string) ([]byte, error)
	DeleteRecording(ctx context.Context, id string) error
	// ExportRecording writes the recording as a zip.
	ExportRecording(ctx context.Context, id string, w io.Writer) error
}
