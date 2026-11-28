package demo

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"sync"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/activity"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
)

var ctx = context.Background()

func TestLifecycle(t *testing.T) {
	f := New(Options{})
	if s, _ := f.TemplateState(ctx); s != "missing" {
		t.Fatalf("template = %q", s)
	}
	if _, err := f.CreateDesktop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.TemplateState(ctx); s != "running" {
		t.Fatalf("template after create = %q", s)
	}
	if _, err := f.CreateDesktop(ctx, "a"); !errors.Is(err, fleet.ErrExists) {
		t.Fatalf("second create: %v", err)
	}
	if _, err := f.CreateDesktop(ctx, "Bad Name"); !errors.Is(err, fleet.ErrInvalidName) {
		t.Fatalf("bad name: %v", err)
	}
	if how, err := f.Sleep(ctx, "a"); err != nil || how != "paused" {
		t.Fatalf("sleep = %q, %v", how, err)
	}
	if err := f.Start(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := f.Stop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	ds, _ := f.List(ctx)
	if len(ds) != 1 || ds[0].State != "stopped" || ds[0].Machine != fleet.DesktopPrefix+"a" {
		t.Fatalf("list = %+v", ds)
	}
	if err := f.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := f.Delete(ctx, "a"); !errors.Is(err, fleet.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

func TestCapacityFollowsRunningDesktops(t *testing.T) {
	f := New(Options{HostMemBytes: 8 << 30})
	before, _ := f.Capacity(ctx)
	f.Seed(map[string]string{"a": "running", "b": "running", "c": "paused"})
	after, _ := f.Capacity(ctx)
	if after.Running != 2 || after.Paused != 1 || after.Host.AvailableMemBytes >= before.Host.AvailableMemBytes ||
		after.MoreThatFit >= before.MoreThatFit {
		t.Fatalf("before %+v, after %+v", before, after)
	}
	// Fill the computer: creating then fails with ErrNoCapacity.
	for i := 0; ; i++ {
		_, err := f.CreateDesktop(ctx, "x"+string(rune('a'+i)))
		if errors.Is(err, fleet.ErrNoCapacity) {
			break
		}
		if err != nil || i > 30 {
			t.Fatalf("create %d: %v", i, err)
		}
	}
}

func TestActionsChangeTheScreen(t *testing.T) {
	f := New(Options{})
	f.Seed(map[string]string{"a": "running"})
	act := f.Computer("a")
	first, err := act.ScreenshotJPEG(ctx, 80)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(first))
	if err != nil || img.Bounds().Dx() != Width || img.Bounds().Dy() != Height {
		t.Fatalf("screen: %v %v", img.Bounds(), err)
	}
	if err := act.Type(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	if err := act.Click(ctx, 300, 400, computer.Left); err != nil {
		t.Fatal(err)
	}
	if x, y, _ := act.CursorPosition(ctx); x != 300 || y != 400 {
		t.Fatalf("cursor = %d, %d", x, y)
	}
	second, _ := act.ScreenshotJPEG(ctx, 80)
	if bytes.Equal(first, second) {
		t.Fatal("the screen did not change after typing and clicking")
	}
	if err := act.Click(ctx, Width, 0, computer.Left); !errors.Is(err, computer.ErrInvalid) {
		t.Fatalf("click off screen: %v", err)
	}
	if _, err := act.ScreenshotJPEG(ctx, 0); !errors.Is(err, computer.ErrInvalid) {
		t.Fatalf("quality 0: %v", err)
	}
	if _, err := f.Computer("nope").ScreenshotJPEG(ctx, 60); !errors.Is(err, fleet.ErrNotFound) {
		t.Fatalf("missing desktop: %v", err)
	}
}

func TestActionsWakeAPausedDesktop(t *testing.T) {
	f := New(Options{})
	f.Seed(map[string]string{"a": "paused"})
	if err := f.Computer("a").Key(ctx, "Return"); err != nil {
		t.Fatal(err)
	}
	if ds, _ := f.List(ctx); ds[0].State != "running" {
		t.Fatalf("state = %q", ds[0].State)
	}
}

func TestForkCopiesTheScreenAndProfilesCount(t *testing.T) {
	f := New(Options{})
	f.Seed(map[string]string{"a": "running", "p": "paused"})
	_ = f.Computer("a").Type(ctx, "abc")
	if _, err := f.Fork(ctx, "p", "x"); !errors.Is(err, fleet.ErrNotForkable) {
		t.Fatalf("fork paused: %v", err)
	}
	if _, err := f.Fork(ctx, "a", "b"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	typed := string(f.desktops["b"].screen.typed)
	f.mu.Unlock()
	if typed != "abc" {
		t.Fatalf("fork typed = %q", typed)
	}
	if _, err := f.SaveProfile(ctx, "a", "login"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Create(ctx, "c", fleet.CreateOptions{Profile: "login"}); err != nil {
		t.Fatal(err)
	}
	ps, _ := f.Profiles(ctx)
	if len(ps) != 1 || ps[0].Desktops != 1 {
		t.Fatalf("profiles = %+v", ps)
	}
	if _, err := f.Create(ctx, "d", fleet.CreateOptions{Profile: "nope"}); !errors.Is(err, fleet.ErrProfileNotFound) {
		t.Fatalf("missing profile: %v", err)
	}
}

func TestDelayShowsCreating(t *testing.T) {
	f := New(Options{Delay: 30 * time.Millisecond})
	f.Seed(map[string]string{"a": "running"})
	start := time.Now()
	if _, err := f.CreateDesktop(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 30*time.Millisecond {
		t.Fatal("create did not take the delay")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.CreateDesktop(cctx, "c"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled create: %v", err)
	}
}

type memRec struct {
	mu sync.Mutex
	ev []activity.Event
}

func (m *memRec) Record(e activity.Event) {
	m.mu.Lock()
	m.ev = append(m.ev, e)
	m.mu.Unlock()
}

func TestAgentsActOnRunningDesktops(t *testing.T) {
	f := New(Options{})
	f.Seed(map[string]string{"a": "running", "b": "stopped"})
	rec := &memRec{}
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { f.RunAgents(cctx, rec, 5*time.Millisecond); close(done) }()
	// Wait for a few actions rather than a fixed time: each one draws a screenshot, which is
	// slow under the race detector.
	deadline := time.Now().Add(20 * time.Second)
	for {
		rec.mu.Lock()
		n := len(rec.ev)
		rec.mu.Unlock()
		if n >= 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d events in 20 s", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, e := range rec.ev {
		if e.Desktop != "a" || e.Source != activity.SourceAgent || e.Action == "" {
			t.Fatalf("event = %+v", e)
		}
	}
	if ds, _ := f.List(ctx); ds[1].State != "stopped" {
		t.Fatalf("agents woke a stopped desktop: %+v", ds)
	}
}

func TestFontCoversWhatScreensShow(t *testing.T) {
	for _, r := range "abcdefghijklmnopqrstuvwxyz0123456789 .,:;-_/()[]!?'\"=+*<>@#%&$\\" {
		if _, ok := glyphs[r]; !ok {
			if _, ok := glyphs[r-'a'+'A']; !ok {
				t.Errorf("no glyph for %q", r)
			}
		}
	}
}
