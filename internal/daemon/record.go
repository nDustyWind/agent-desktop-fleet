package daemon

import (
	"context"
	"encoding/json"
	"io"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/browser"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/recording"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
)

// recordedFleet records the actions and commands of desktops that are being recorded.
type recordedFleet struct {
	service.Fleet
	rec *recording.Recorder
}

func (f recordedFleet) Computer(name string) computer.Actions {
	return f.rec.Actions(name, f.Fleet.Computer(name))
}

func (f recordedFleet) ExecStdin(ctx context.Context, name string, stdin io.Reader, argv ...string) ([]byte, error) {
	done := f.rec.Begin(ctx, name, recording.KindExec, "exec", map[string]any{"argv": argv})
	out, err := f.Fleet.ExecStdin(ctx, name, stdin, argv...)
	if done != nil {
		done(map[string]string{"stdout": string(out)}, err)
	}
	return out, err
}

// recordedBrowser records the browser actions of desktops that are being recorded. Reading
// a page (snapshots, extraction, tab lists) is not a step.
type recordedBrowser struct {
	*browser.Manager
	rec *recording.Recorder
}

func (b recordedBrowser) step(ctx context.Context, desktop, action string, params any) func(any, error) {
	if done := b.rec.Begin(ctx, desktop, recording.KindBrowser, action, params); done != nil {
		return done
	}
	return func(any, error) {}
}

func (b recordedBrowser) Open(ctx context.Context, desktop string, req browser.OpenRequest) (browser.Tab, error) {
	p := map[string]any{"url": req.URL, "context": req.Context}
	if req.NewContext != nil {
		p["isolated"] = true
		if req.NewContext.Proxy != "" {
			p["proxy"] = egress.Redact(req.NewContext.Proxy)
		}
	}
	done := b.step(ctx, desktop, "open", p)
	t, err := b.Manager.Open(ctx, desktop, req)
	done(t, err)
	return t, err
}

func (b recordedBrowser) Navigate(ctx context.Context, desktop, tab string, req browser.NavigateRequest) (browser.Tab, error) {
	done := b.step(ctx, desktop, "navigate", map[string]any{"tab": tab, "url": req.URL})
	t, err := b.Manager.Navigate(ctx, desktop, tab, req)
	done(t, err)
	return t, err
}

type browserActParams struct {
	Tab string `json:"tab"`
	browser.ActRequest
}

func (b recordedBrowser) Act(ctx context.Context, desktop, tab string, req browser.ActRequest) (browser.ActResult, error) {
	done := b.step(ctx, desktop, "act", browserActParams{Tab: tab, ActRequest: req})
	res, err := b.Manager.Act(ctx, desktop, tab, req)
	done(res, err)
	return res, err
}

func (b recordedBrowser) Eval(ctx context.Context, desktop, tab, expression string) (json.RawMessage, error) {
	done := b.step(ctx, desktop, "eval", map[string]any{"tab": tab, "expression": expression})
	v, err := b.Manager.Eval(ctx, desktop, tab, expression)
	done(v, err)
	return v, err
}

func (b recordedBrowser) CloseTab(ctx context.Context, desktop, tab string) error {
	done := b.step(ctx, desktop, "close_tab", map[string]any{"tab": tab})
	err := b.Manager.CloseTab(ctx, desktop, tab)
	done(nil, err)
	return err
}

// recordings is the service.Recordings of the daemon.
type recordings struct {
	rec *recording.Recorder
	m   *fleet.Manager
}

var _ service.Recordings = recordings{}

func (r recordings) StartRecording(ctx context.Context, desktop string, o recording.StartOptions) (recording.Recording, error) {
	if _, err := r.m.Machine(ctx, desktop); err != nil {
		return recording.Recording{}, err
	}
	return r.rec.Start(desktop, o)
}

func (r recordings) StopRecording(ctx context.Context, desktop string) (recording.Recording, error) {
	if err := fleet.ValidateName(desktop); err != nil {
		return recording.Recording{}, err
	}
	return r.rec.Stop(ctx, desktop)
}

func (r recordings) Recordings(context.Context) ([]recording.Recording, error) { return r.rec.List() }

func (r recordings) Recording(_ context.Context, id string) (recording.Recording, []recording.Step, error) {
	return r.rec.Get(id)
}

func (r recordings) RecordingFrame(_ context.Context, id, frame string) ([]byte, error) {
	return r.rec.Frame(id, frame)
}

func (r recordings) DeleteRecording(_ context.Context, id string) error { return r.rec.Delete(id) }

func (r recordings) ExportRecording(_ context.Context, id string, w io.Writer) error {
	return r.rec.Export(id, w)
}
