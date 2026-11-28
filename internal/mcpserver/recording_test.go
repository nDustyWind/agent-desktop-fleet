package mcpserver

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/recording"
)

// fakeRecordings remembers who started recordings.
type fakeRecordings struct {
	sources []string
	active  map[string]bool
}

func (f *fakeRecordings) StartRecording(ctx context.Context, d string, o recording.StartOptions) (recording.Recording, error) {
	f.sources = append(f.sources, recording.SourceFrom(ctx))
	if f.active[d] {
		return recording.Recording{}, recording.ErrRecording
	}
	f.active[d] = true
	return recording.Recording{ID: d + "-1", Desktop: d, Note: o.Note, Active: true, Started: time.Now()}, nil
}

func (f *fakeRecordings) StopRecording(_ context.Context, d string) (recording.Recording, error) {
	if !f.active[d] {
		return recording.Recording{}, recording.ErrNotRecording
	}
	delete(f.active, d)
	return recording.Recording{ID: d + "-1", Desktop: d, Steps: 4, Frames: 5, Bytes: 2048}, nil
}

func (f *fakeRecordings) Recordings(context.Context) ([]recording.Recording, error) {
	var out []recording.Recording
	for d := range f.active {
		out = append(out, recording.Recording{ID: d + "-1", Desktop: d, Active: true})
	}
	return out, nil
}

func (f *fakeRecordings) Recording(context.Context, string) (recording.Recording, []recording.Step, error) {
	return recording.Recording{}, nil, recording.ErrNoRecording
}

func (f *fakeRecordings) RecordingFrame(context.Context, string, string) ([]byte, error) {
	return nil, recording.ErrNoRecording
}
func (f *fakeRecordings) DeleteRecording(context.Context, string) error { return nil }
func (f *fakeRecordings) ExportRecording(context.Context, string, io.Writer) error {
	return nil
}

func TestRecordingTools(t *testing.T) {
	rs := &fakeRecordings{active: map[string]bool{}}
	cs := connectWith(t, newTestRuntime(), Options{Version: "test", Recordings: rs})
	if out := text(call(t, cs, "list_recordings", nil)); !strings.Contains(out, "no recordings") {
		t.Fatalf("empty list: %s", out)
	}
	res := call(t, cs, "recording_start", map[string]any{"desktop": "a", "note": "task"})
	if res.IsError || !strings.Contains(text(res), "a-1") {
		t.Fatalf("start: %s", text(res))
	}
	if len(rs.sources) != 1 || rs.sources[0] != "agent" {
		t.Fatalf("MCP calls are not marked as the agent's: %v", rs.sources)
	}
	if res := call(t, cs, "recording_start", map[string]any{"desktop": "a"}); !res.IsError {
		t.Fatal("started twice")
	}
	if out := text(call(t, cs, "list_recordings", nil)); !strings.Contains(out, "a-1: desktop a, recording") {
		t.Fatalf("list: %s", out)
	}
	if out := text(call(t, cs, "recording_stop", map[string]any{"desktop": "a"})); !strings.Contains(out, "4 steps, 5 frames") {
		t.Fatalf("stop: %s", out)
	}
	if res := call(t, cs, "recording_stop", map[string]any{"desktop": "a"}); !res.IsError {
		t.Fatal("stopped twice")
	}
}
