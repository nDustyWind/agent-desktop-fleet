// Package api is the adf daemon's HTTP API, version 1, and a Go client for it. The client
// implements service.Fleet, so every front end works the same against the daemon as it does
// in-process; errors keep their kinds across the wire (errors.Is and errors.As still work).
//
// Every route is under /v1 and needs "Authorization: Bearer TOKEN". The daemon writes its
// address and token to a file only the user can read (see Discover).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentclient"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/browser"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/cdp"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/recording"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

// Info describes a running daemon.
type Info struct {
	Version          string `json:"version"`
	PID              int    `json:"pid"`
	OS               string `json:"os"`
	PauseUnsupported string `json:"pause_unsupported,omitempty"`
	FreezeSource     bool   `json:"freeze_source"`
	ConsoleURL       string `json:"console_url,omitempty"` // includes the console's one-time token
	MCPURL           string `json:"mcp_url,omitempty"`
	StartedAt        string `json:"started_at"`
	AgentEmbedded    bool   `json:"agent_embedded"`
	// SmolvmAPI reports whether the daemon reaches smolvm through its HTTP API right now
	// (otherwise through the CLI).
	SmolvmAPI bool `json:"smolvm_api"`
}

// Action is one computer-use action, for POST /v1/desktops/{name}/act.
type Action struct {
	Action    string           `json:"action"`
	X         int              `json:"x,omitempty"`
	Y         int              `json:"y,omitempty"`
	ToX       int              `json:"to_x,omitempty"`
	ToY       int              `json:"to_y,omitempty"`
	At        *computer.Point  `json:"at,omitempty"`
	Path      []computer.Point `json:"path,omitempty"`
	Button    string           `json:"button,omitempty"`
	Times     int              `json:"times,omitempty"`
	Direction string           `json:"direction,omitempty"`
	Amount    int              `json:"amount,omitempty"`
	Text      string           `json:"text,omitempty"`
	Keys      string           `json:"keys,omitempty"`
}

// Action names.
const (
	ActMove           = "move"
	ActClick          = "click"
	ActDoubleClick    = "double_click"
	ActClickAt        = "click_at"
	ActMouseDown      = "mouse_down"
	ActMouseUp        = "mouse_up"
	ActDrag           = "drag"
	ActDragPath       = "drag_path"
	ActDragTo         = "drag_to"
	ActScroll         = "scroll"
	ActScrollAt       = "scroll_at"
	ActType           = "type"
	ActKey            = "key"
	ActKeyDown        = "key_down"
	ActKeyUp          = "key_up"
	ActCursorPosition = "cursor_position"
)

// ActResult is the result of an action; only cursor_position fills it.
type ActResult struct {
	X int `json:"x"`
	Y int `json:"y"`
}

// ExecRequest runs a command, for POST /v1/desktops/{name}/exec. Stdin is base64 in JSON;
// HasStdin distinguishes empty input from none.
type ExecRequest struct {
	Argv     []string `json:"argv"`
	Stdin    []byte   `json:"stdin,omitempty"`
	HasStdin bool     `json:"has_stdin,omitempty"`
}

// ExecResponse is a command's stdout after a zero exit.
type ExecResponse struct {
	Stdout []byte `json:"stdout"`
}

// Error kinds on the wire.
const (
	KindInvalidName   = "invalid_name"
	KindNotFound      = "not_found"
	KindExists        = "exists"
	KindNoCapacity    = "no_capacity"
	KindInvalidInput  = "invalid_input"
	KindExit          = "exit"
	KindRuntime       = "runtime"
	KindTransport     = "transport"
	KindTimeout       = "timeout"
	KindCanceled      = "canceled"
	KindUnauthorized  = "unauthorized"
	KindInternal      = "internal"
	KindNoTab         = "no_tab"
	KindNoContext     = "no_context"
	KindNotForkable   = "not_forkable"
	KindNoProfile     = "no_profile"
	KindProfileExists = "profile_exists"
	KindRecording     = "recording"
	KindNotRecording  = "not_recording"
	KindNoRecording   = "no_recording"
	KindNoAgent       = "no_agent"
	KindBrowser       = "browser"
	KindReplayUnknown = "replay_unknown"
)

// WireError is an error response.
type WireError struct {
	Message string `json:"error"`
	Kind    string `json:"kind"`
	// For KindExit: the exit code, stderr and stdout of the command.
	Program  string `json:"program,omitempty"`
	ExitCode int    `json:"exit_code,omitempty"`
	Stderr   []byte `json:"stderr,omitempty"`
	Stdout   []byte `json:"stdout,omitempty"`
	// For KindRuntime: smolvm's error code, such as NOT_FOUND.
	Code string `json:"code,omitempty"`
	// A browser open that made its tab but failed after (a page that did not load in time):
	// the tab, so the caller can still use or close it.
	Tab json.RawMessage `json:"tab,omitempty"`
}

// tabError is an error that comes with the browser tab the call had already opened.
type tabError struct {
	tab browser.Tab
	err error
}

func (e *tabError) Error() string { return e.err.Error() }
func (e *tabError) Unwrap() error { return e.err }

// toWire classifies err and picks the HTTP status for it.
func toWire(err error) (int, WireError) {
	var te *tabError
	if errors.As(err, &te) {
		status, w := toWire(te.err)
		w.Tab, _ = json.Marshal(te.tab)
		return status, w
	}
	w := WireError{Message: err.Error(), Kind: KindInternal}
	var ee *runner.ExitError
	var se *smolvm.Error
	switch {
	case errors.As(err, &ee):
		w.Kind, w.Program, w.ExitCode, w.Stderr = KindExit, ee.Name, ee.Code, ee.Stderr
		return http.StatusUnprocessableEntity, w // the exec endpoint answers 200 with the exit instead
	case errors.Is(err, fleet.ErrInvalidName):
		w.Kind = KindInvalidName
		return http.StatusBadRequest, w
	case errors.Is(err, computer.ErrInvalid), errors.Is(err, browser.ErrBadInput),
		errors.Is(err, egress.ErrBadRules), errors.Is(err, egress.ErrBadProxy):
		w.Kind = KindInvalidInput
		return http.StatusBadRequest, w
	case errors.Is(err, recording.ErrRecording):
		w.Kind = KindRecording
		return http.StatusConflict, w
	case errors.Is(err, recording.ErrNotRecording):
		w.Kind = KindNotRecording
		return http.StatusConflict, w
	case errors.Is(err, recording.ErrNoRecording):
		w.Kind = KindNoRecording
		return http.StatusNotFound, w
	case errors.Is(err, fleet.ErrNotForkable):
		w.Kind = KindNotForkable
		return http.StatusConflict, w
	case errors.Is(err, fleet.ErrProfileNotFound):
		w.Kind = KindNoProfile
		return http.StatusNotFound, w
	case errors.Is(err, fleet.ErrProfileExists):
		w.Kind = KindProfileExists
		return http.StatusConflict, w
	case errors.Is(err, browser.ErrNoTab):
		w.Kind = KindNoTab
		return http.StatusNotFound, w
	case errors.Is(err, browser.ErrNoContext):
		w.Kind = KindNoContext
		return http.StatusNotFound, w
	case errors.Is(err, agentclient.ErrNoAgent):
		w.Kind = KindNoAgent
		return http.StatusServiceUnavailable, w
	case errors.As(err, new(*cdp.Error)):
		w.Kind = KindBrowser
		return http.StatusBadGateway, w
	case errors.Is(err, fleet.ErrNotFound):
		w.Kind = KindNotFound
		return http.StatusNotFound, w
	case errors.Is(err, fleet.ErrExists):
		w.Kind = KindExists
		return http.StatusConflict, w
	case errors.Is(err, fleet.ErrNoCapacity):
		w.Kind = KindNoCapacity
		return http.StatusServiceUnavailable, w
	case errors.As(err, &se):
		w.Kind, w.Code, w.Message = KindRuntime, se.Code, se.Message
		if se.Code == "NOT_FOUND" {
			return http.StatusNotFound, w
		}
		return http.StatusBadGateway, w
	case errors.Is(err, agentproto.ErrTransport):
		w.Kind = KindTransport
		return http.StatusBadGateway, w
	case errors.Is(err, context.DeadlineExceeded):
		w.Kind = KindTimeout
		return http.StatusGatewayTimeout, w
	case errors.Is(err, context.Canceled):
		w.Kind = KindCanceled
		return 499, w
	}
	return http.StatusInternalServerError, w
}

// fromWire rebuilds an error that behaves like the original under errors.Is and errors.As.
func fromWire(w WireError) error {
	if len(w.Tab) > 0 {
		var t browser.Tab
		if json.Unmarshal(w.Tab, &t) == nil && t.ID != "" {
			w.Tab = nil
			return &tabError{tab: t, err: fromWire(w)}
		}
	}
	switch w.Kind {
	case KindExit:
		return &runner.ExitError{Name: w.Program, Code: w.ExitCode, Stderr: w.Stderr}
	case KindRuntime:
		return &smolvm.Error{Code: w.Code, Message: w.Message}
	}
	return &RemoteError{Kind: w.Kind, Message: w.Message}
}

// RemoteError is an error reported by the daemon.
type RemoteError struct {
	Kind    string
	Message string
}

func (e *RemoteError) Error() string { return e.Message }

// Is maps the error's kind back to the sentinel it came from.
func (e *RemoteError) Is(target error) bool {
	switch e.Kind {
	case KindInvalidName:
		return target == fleet.ErrInvalidName
	case KindInvalidInput:
		return target == computer.ErrInvalid || target == browser.ErrBadInput ||
			target == egress.ErrBadRules || target == egress.ErrBadProxy
	case KindRecording:
		return target == recording.ErrRecording
	case KindNotRecording:
		return target == recording.ErrNotRecording
	case KindNoRecording:
		return target == recording.ErrNoRecording
	case KindNotForkable:
		return target == fleet.ErrNotForkable
	case KindNoProfile:
		return target == fleet.ErrProfileNotFound
	case KindProfileExists:
		return target == fleet.ErrProfileExists
	case KindNoTab:
		return target == browser.ErrNoTab
	case KindNoContext:
		return target == browser.ErrNoContext
	case KindNoAgent:
		return target == agentclient.ErrNoAgent
	case KindNotFound:
		return target == fleet.ErrNotFound
	case KindExists:
		return target == fleet.ErrExists
	case KindNoCapacity:
		return target == fleet.ErrNoCapacity
	case KindTransport:
		return target == agentproto.ErrTransport
	case KindTimeout:
		return target == context.DeadlineExceeded
	case KindCanceled:
		return target == context.Canceled
	}
	return false
}
