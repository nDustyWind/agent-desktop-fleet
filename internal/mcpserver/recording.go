package mcpserver

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/recording"
)

type recordStartIn struct {
	Desktop    string `json:"desktop" jsonschema:"name of the desktop to record"`
	Note       string `json:"note,omitempty" jsonschema:"what is being recorded, such as the task"`
	RedactText bool   `json:"redact_text,omitempty" jsonschema:"keep typed text out of the recording (only its length is kept), for example when typing passwords"`
}

type recordStopIn struct {
	Desktop string `json:"desktop" jsonschema:"name of the desktop"`
}

func (t *tools) addRecordings(s *mcp.Server) {
	if t.opts.Recordings == nil {
		return
	}
	mcp.AddTool(s, &mcp.Tool{
		Name: "recording_start",
		Description: "Start recording a desktop: from now on every action on it (by you, other agents or a person in " +
			"the console) is kept with a frame of the screen before and after it, until recording_stop. " +
			"Use it when the user wants a trajectory, a replay or evidence of what was done.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(false)},
	}, t.recordStart)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "recording_stop",
		Description: "Stop recording a desktop and report the recording's ID and size. 'adf record export ID' saves it as a zip.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(false)},
	}, t.recordStop)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_recordings",
		Description: "List recordings, newest first, with their desktop, steps and whether they are still running.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, t.listRecordings)
}

func (t *tools) recordStart(ctx context.Context, _ *mcp.CallToolRequest, in recordStartIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	rec, err := t.opts.Recordings.StartRecording(ctx, in.Desktop, recording.StartOptions{Note: in.Note, RedactText: in.RedactText})
	if err != nil {
		return nil, nil, explain(in.Desktop, err)
	}
	return textResult(fmt.Sprintf("recording %q as %s", in.Desktop, rec.ID)), nil, nil
}

func (t *tools) recordStop(ctx context.Context, _ *mcp.CallToolRequest, in recordStopIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	rec, err := t.opts.Recordings.StopRecording(ctx, in.Desktop)
	if err != nil {
		return nil, nil, err
	}
	return textResult(recordingLine(rec)), nil, nil
}

func (t *tools) listRecordings(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
	list, err := t.opts.Recordings.Recordings(ctx)
	if err != nil {
		return nil, nil, err
	}
	if len(list) == 0 {
		return textResult("no recordings yet; start one with recording_start"), nil, nil
	}
	lines := make([]string, 0, len(list))
	for _, r := range list {
		lines = append(lines, recordingLine(r))
	}
	return textResult(lines...), nil, nil
}

// RecordingLine describes a recording on one line.
func RecordingLine(r recording.Recording) string { return recordingLine(r) }

func recordingLine(r recording.Recording) string {
	state := "stopped"
	switch {
	case r.Active:
		state = "recording"
	case r.Interrupted:
		state = "interrupted"
	}
	l := fmt.Sprintf("%s: desktop %s, %s, %d steps, %d frames, %s, started %s",
		r.ID, r.Desktop, state, r.Steps, r.Frames, bytesText(r.Bytes), r.Started.Local().Format("2006-01-02 15:04:05"))
	if r.Note != "" {
		l += " (" + r.Note + ")"
	}
	return l
}
