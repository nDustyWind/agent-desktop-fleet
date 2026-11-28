package daemon

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/recording"
)

func TestRecordingThroughTheDaemon(t *testing.T) {
	rt := newRuntime()
	inner := rt.ExecFunc
	rt.ExecFunc = func(name, stdin string, argv []string) ([]byte, error) {
		if len(argv) > 2 && argv[2] == "sh" && strings.Contains(argv[len(argv)-1], "jpg") {
			return []byte("\xff\xd8\xff test frame"), nil // a JPEG screenshot
		}
		return inner(name, stdin, argv)
	}
	c := startDaemonWith(t, Config{Manager: testManager(rt)})
	ctx := context.Background()
	if _, err := c.StartRecording(ctx, "nope", recording.StartOptions{}); !errors.Is(err, fleet.ErrNotFound) {
		t.Fatalf("record a missing desktop: %v", err)
	}
	if _, err := c.CreateDesktop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	rec, err := c.StartRecording(ctx, "a", recording.StartOptions{Note: "login", RedactText: true})
	if err != nil || !rec.Active || rec.Note != "login" {
		t.Fatalf("start: %+v, %v", rec, err)
	}
	if _, err := c.StartRecording(ctx, "a", recording.StartOptions{}); !errors.Is(err, recording.ErrRecording) {
		t.Fatalf("start twice: %v", err)
	}
	act := c.Computer("a")
	if err := act.Click(ctx, 10, 20, computer.Left); err != nil {
		t.Fatal(err)
	}
	if err := act.Type(ctx, "hunter2"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecStdin(ctx, "a", nil, "echo", "hi"); err != nil {
		t.Fatal(err)
	}
	list, err := c.Recordings(ctx)
	if err != nil || len(list) != 1 || !list[0].Active {
		t.Fatalf("list while recording: %+v, %v", list, err)
	}
	stopped, err := c.StopRecording(ctx, "a")
	if err != nil || stopped.Active || stopped.Steps != 3 {
		t.Fatalf("stop: %+v, %v", stopped, err)
	}
	if _, err := c.StopRecording(ctx, "a"); !errors.Is(err, recording.ErrNotRecording) {
		t.Fatalf("stop twice: %v", err)
	}
	_, steps, err := c.Recording(ctx, rec.ID)
	if err != nil || len(steps) != 3 {
		t.Fatalf("steps: %+v, %v", steps, err)
	}
	if steps[0].Action != "click" || steps[0].Source != "api" || steps[0].Before == "" || steps[0].After == "" {
		t.Fatalf("click step: %+v", steps[0])
	}
	if strings.Contains(string(steps[1].Params), "hunter2") || steps[2].Kind != recording.KindExec {
		t.Fatalf("steps: %+v", steps)
	}
	frame, err := c.RecordingFrame(ctx, rec.ID, steps[0].Before)
	if err != nil || !bytes.HasPrefix(frame, []byte("\xff\xd8")) {
		t.Fatalf("frame: %q, %v", frame, err)
	}
	var zipped bytes.Buffer
	if err := c.ExportRecording(ctx, rec.ID, &zipped); err != nil {
		t.Fatal(err)
	}
	if zr, err := zip.NewReader(bytes.NewReader(zipped.Bytes()), int64(zipped.Len())); err != nil || len(zr.File) < 3 {
		t.Fatalf("export: %v", err)
	}
	if err := c.ExportRecording(ctx, "nope", &zipped); !errors.Is(err, recording.ErrNoRecording) {
		t.Fatalf("export a missing recording: %v", err)
	}
	if err := c.DeleteRecording(ctx, rec.ID); err != nil {
		t.Fatal(err)
	}
	if list, _ := c.Recordings(ctx); len(list) != 0 {
		t.Fatalf("still listed: %+v", list)
	}

	// Deleting a desktop ends its recording.
	if _, err := c.StartRecording(ctx, "a", recording.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if list, _ := c.Recordings(ctx); len(list) != 1 || list[0].Active {
		t.Fatalf("after delete: %+v", list)
	}
}
