package recording

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
)

// fakeScreen counts captures; each capture is a distinct fake JPEG.
type fakeScreen struct{ n atomic.Int32 }

func (f *fakeScreen) capture(context.Context, string) ([]byte, error) {
	return []byte("\xff\xd8 frame " + string(rune('A'+f.n.Add(1)-1))), nil
}

func newRecorder(t *testing.T, settle time.Duration) (*Recorder, *fakeScreen) {
	scr := &fakeScreen{}
	r := &Recorder{Dir: t.TempDir(), Capture: scr.capture, Settle: settle}
	t.Cleanup(func() { r.StopAll(context.Background()) }) // open files keep Windows from removing Dir
	return r, scr
}

// nopActions is a computer.Actions that does nothing.
type nopActions struct{ computer.Actions }

func (nopActions) Click(context.Context, int, int, computer.Button) error { return nil }
func (nopActions) Type(context.Context, string) error                     { return nil }
func (nopActions) Key(context.Context, string) error                      { return errors.New("no such key") }
func (nopActions) Screenshot(context.Context) ([]byte, error) {
	var buf bytes.Buffer
	_ = png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	return buf.Bytes(), nil
}

func TestQuickStepsShareFramesAndSlowOnesGetTheirOwn(t *testing.T) {
	r, scr := newRecorder(t, 150*time.Millisecond)
	ctx := WithSource(context.Background(), "agent")
	if _, err := r.Start("a", StartOptions{Note: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Start("a", StartOptions{}); !errors.Is(err, ErrRecording) {
		t.Fatalf("second start: %v", err)
	}
	act := r.Actions("a", nopActions{})
	if err := act.Click(ctx, 1, 2, computer.Left); err != nil { // before A
		t.Fatal(err)
	}
	if err := act.Type(ctx, "hello"); err != nil { // before B, which is also the click's after
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)           // settles: C is the typing's after
	if err := act.Key(ctx, "nope"); err == nil { // before D, fails
		t.Fatal("want the key error")
	}
	rec, err := r.Stop(ctx, "a") // E: the key's after
	if err != nil {
		t.Fatal(err)
	}
	if rec.Steps != 3 || rec.Frames != 5 || rec.Active || rec.Stopped.IsZero() || scr.n.Load() != 5 {
		t.Fatalf("recording: %+v, captures %d", rec, scr.n.Load())
	}
	_, steps, err := r.Get(rec.ID)
	if err != nil || len(steps) != 3 {
		t.Fatalf("steps: %+v, %v", steps, err)
	}
	type fr struct{ action, before, after string }
	got := []fr{}
	for _, s := range steps {
		got = append(got, fr{s.Action, s.Before, s.After})
	}
	want := []fr{{"click", "frames/000001.jpg", "frames/000002.jpg"}, {"type", "frames/000002.jpg", "frames/000003.jpg"},
		{"key", "frames/000004.jpg", "frames/000005.jpg"}}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("frames: %+v, want %+v", got, want)
		}
	}
	if steps[1].Source != "agent" || string(steps[1].Params) != `{"text":"hello"}` || steps[2].OK || steps[2].Error != "no such key" {
		t.Fatalf("step details: %+v", steps)
	}
	if b, err := r.Frame(rec.ID, "frames/000003.jpg"); err != nil || string(b) != "\xff\xd8 frame C" {
		t.Fatalf("frame: %q, %v", b, err)
	}
	if _, err := r.Frame(rec.ID, "../recording.json"); err == nil {
		t.Fatal("a path outside frames was served")
	}
}

func TestScreenshotsAreFramesOnlyWhenSomeoneTookThem(t *testing.T) {
	r, scr := newRecorder(t, time.Hour)
	if _, err := r.Start("a", StartOptions{RedactText: true}); err != nil {
		t.Fatal(err)
	}
	act := r.Actions("a", nopActions{})
	if _, err := act.Screenshot(context.Background()); err != nil { // a preview: no source
		t.Fatal(err)
	}
	ctx := WithSource(context.Background(), "console")
	if err := act.Type(ctx, "secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := act.Screenshot(ctx); err != nil { // the typing's after frame, from the screenshot
		t.Fatal(err)
	}
	rec, err := r.Stop(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	_, steps, _ := r.Get(rec.ID)
	if len(steps) != 2 || steps[0].Action != "type" || steps[1].Action != "screenshot" {
		t.Fatalf("steps: %+v", steps)
	}
	if string(steps[0].Params) != `{"text":"[6 characters]"}` {
		t.Fatalf("typed text was kept: %s", steps[0].Params)
	}
	if steps[0].After != steps[1].Before || scr.n.Load() != 1 {
		t.Fatalf("the screenshot did not double as the after frame: %+v, captures %d", steps, scr.n.Load())
	}
	b, _ := r.Frame(rec.ID, steps[1].Before)
	if !bytes.HasPrefix(b, []byte("\xff\xd8")) {
		t.Fatal("the PNG screenshot was not stored as a JPEG")
	}
}

func TestListExportDeleteAndInterrupted(t *testing.T) {
	r, _ := newRecorder(t, 10*time.Millisecond)
	ctx := WithSource(context.Background(), "api")
	first, _ := r.Start("a", StartOptions{})
	_ = r.Actions("a", nopActions{}).Click(ctx, 1, 1, "")
	if _, err := r.Stop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Stop(ctx, "a"); !errors.Is(err, ErrNotRecording) {
		t.Fatalf("stop twice: %v", err)
	}
	second, _ := r.Start("b", StartOptions{})
	if err := r.Delete(second.ID); !errors.Is(err, ErrRecording) {
		t.Fatalf("delete while recording: %v", err)
	}
	list, err := r.List()
	if err != nil || len(list) != 2 || !list[0].Active && !list[1].Active {
		t.Fatalf("list: %+v, %v", list, err)
	}

	var buf bytes.Buffer
	if err := r.Export(first.ID, &buf); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	sort.Strings(names)
	want := first.ID + "/frames/000001.jpg " + first.ID + "/frames/000002.jpg " + first.ID + "/recording.json " + first.ID + "/steps.jsonl"
	if strings.Join(names, " ") != want {
		t.Fatalf("zip: %v", names)
	}

	// A daemon that stopped while recording b: the next one marks it interrupted.
	r2 := &Recorder{Dir: r.Dir}
	if err := r2.Load(); err != nil {
		t.Fatal(err)
	}
	rec, _, err := r2.Get(second.ID)
	if err != nil || rec.Active || !rec.Interrupted || rec.Stopped.IsZero() {
		t.Fatalf("after a restart: %+v, %v", rec, err)
	}
	if err := r2.Delete(first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(r.Dir, first.ID)); !os.IsNotExist(err) {
		t.Fatal("the recording's folder is still there")
	}
	if _, _, err := r2.Get("../x"); !errors.Is(err, ErrNoRecording) {
		t.Fatalf("bad id: %v", err)
	}
}

func TestDesktopsThatAreNotRecordedCostNothing(t *testing.T) {
	r, scr := newRecorder(t, time.Millisecond)
	if done := r.Begin(context.Background(), "a", KindComputer, "click", nil); done != nil {
		t.Fatal("a step on a desktop that is not recorded")
	}
	_ = r.Actions("a", nopActions{}).Click(context.Background(), 1, 1, "")
	if scr.n.Load() != 0 {
		t.Fatal("captured a desktop that is not recorded")
	}
}
