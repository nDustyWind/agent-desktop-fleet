package agentclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agent"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
)

var ctx = context.Background()

// fakeScreen returns a solid image whose colour can change.
type fakeScreen struct {
	mu    sync.Mutex
	shade uint8
	calls atomic.Int32
}

func (f *fakeScreen) Capture(context.Context) (image.Image, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	img := image.NewRGBA(image.Rect(0, 0, 64, 40))
	for i := range img.Pix {
		img.Pix[i] = f.shade
	}
	return img, nil
}

func (f *fakeScreen) set(shade uint8) {
	f.mu.Lock()
	f.shade = shade
	f.mu.Unlock()
}

func fakeExec(_ context.Context, argv, env []string, stdin []byte) ([]byte, []byte, int, error) {
	switch argv[0] {
	case "echo":
		return []byte(strings.Join(argv[1:], " ")), nil, 0, nil
	case "cat":
		return stdin, nil, 0, nil
	case "fail":
		return []byte("partial"), []byte("it broke"), 3, nil
	case "sleep":
		time.Sleep(50 * time.Millisecond)
		return []byte("slept"), nil, 0, nil
	case "env":
		return []byte(strings.Join(env, ",")), nil, 0, nil
	}
	return nil, nil, 0, fmt.Errorf("no program %q", argv[0])
}

// startAgent runs a real agent server on in-memory pipes and returns a connected client.
func startAgent(t *testing.T, o agent.Options) (*Client, func()) {
	t.Helper()
	h2aR, h2aW := io.Pipe()
	a2hR, a2hW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := agent.Serve(context.Background(), h2aR, a2hW, o)
		_ = a2hW.Close()
		done <- err
	}()
	rwc := pipeConn{Reader: a2hR, Writer: h2aW, close: func() error {
		_ = h2aW.Close()
		return a2hR.Close()
	}}
	c, err := Connect(ctx, rwc, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	stop := func() {
		_ = c.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("agent: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("agent did not stop after the connection closed")
		}
	}
	return c, stop
}

func TestHelloDescribesTheAgent(t *testing.T) {
	c, stop := startAgent(t, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}})
	defer stop()
	h := c.Hello()
	if h.Proto != agentproto.Proto || h.Version != agentproto.AgentVersion || h.Width != 64 || h.Height != 40 {
		t.Fatalf("hello = %+v", h)
	}
}

func TestExecOutputExitCodeAndStdin(t *testing.T) {
	c, stop := startAgent(t, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}})
	defer stop()
	out, err := c.Exec(ctx, nil, "echo", "hello", "world")
	if err != nil || string(out) != "hello world" {
		t.Fatalf("echo = %q, %v", out, err)
	}
	out, err = c.Exec(ctx, strings.NewReader("piped"), "cat")
	if err != nil || string(out) != "piped" {
		t.Fatalf("cat = %q, %v", out, err)
	}
	out, err = c.Exec(ctx, nil, "fail")
	var ee *runner.ExitError
	if !errors.As(err, &ee) || ee.Code != 3 || string(ee.Stderr) != "it broke" || string(out) != "partial" {
		t.Fatalf("fail = %q, %v", out, err)
	}
	if _, err := c.Exec(ctx, nil, "missing"); err == nil || errors.Is(err, agentproto.ErrTransport) {
		t.Fatalf("a program that cannot run must be an agent error, not a transport error: %v", err)
	}
}

func TestManyConcurrentRequests(t *testing.T) {
	c, stop := startAgent(t, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}})
	defer stop()
	start := time.Now()
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := c.Exec(ctx, nil, "echo", fmt.Sprint(i))
			if err != nil || string(out) != fmt.Sprint(i) {
				t.Errorf("request %d got %q, %v", i, out, err)
			}
			if _, err := c.Exec(ctx, nil, "sleep"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("40 concurrent 50 ms commands took %s: requests are not running in parallel", d)
	}
}

func TestCapturePNGAndJPEG(t *testing.T) {
	c, stop := startAgent(t, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}})
	defer stop()
	png, err := c.Capture(ctx, "png", 0)
	if err != nil || !bytes.HasPrefix(png, []byte("\x89PNG")) {
		t.Fatalf("png: %v", err)
	}
	jpg, err := c.Capture(ctx, "jpeg", 60)
	if err != nil || !bytes.HasPrefix(jpg, []byte{0xFF, 0xD8, 0xFF}) {
		t.Fatalf("jpeg: %v", err)
	}
	if _, err := c.Capture(ctx, "jpeg", 500); err == nil {
		t.Fatal("a bad quality must be refused")
	}
	if _, err := c.Capture(ctx, "bmp", 0); err == nil {
		t.Fatal("an unknown format must be refused")
	}
}

func TestStatsFromProc(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("meminfo", "MemTotal:       2000 kB\nMemAvailable:   1200 kB\nBalloon:         300 kB\n")
	write("stat", "cpu  100 0 100 800 0 0 0 0 0 0\ncpu0 50 0 50 400 0 0 0 0 0 0\ncpu1 50 0 50 400 0 0 0 0 0 0\n")
	c, stop := startAgent(t, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}, ProcDir: dir})
	defer stop()
	// The first call records the starting sample. Changing the file only after it returns keeps
	// the test independent of how fast the agent starts.
	if _, err := c.Stats(ctx); err != nil {
		t.Fatal(err)
	}
	// 2 CPUs, 100 more busy ticks out of 200: one core's worth.
	write("stat", "cpu  150 0 150 900 0 0 0 0 0 0\ncpu0 75 0 75 450 0 0 0 0 0 0\ncpu1 75 0 75 450 0 0 0 0 0 0\n")
	u, err := c.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if u.MemTotalBytes != 2000*1024 || u.MemUsedBytes != 500*1024 {
		t.Fatalf("memory = %+v, want 2000 KiB total and 500 KiB used", u)
	}
	if u.CPUPercent < 99 || u.CPUPercent > 101 {
		t.Fatalf("cpu = %.1f%%, want 100%%", u.CPUPercent)
	}
}

func TestReadAndWriteFiles(t *testing.T) {
	c, stop := startAgent(t, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}})
	defer stop()
	path := filepath.Join(t.TempDir(), "sub", "f.txt")
	if err := c.WriteFile(ctx, path, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := c.ReadFile(ctx, path)
	if err != nil || string(got) != "content" {
		t.Fatalf("read back %q, %v", got, err)
	}
	if err := c.WriteFile(ctx, "relative.txt", nil, 0); err == nil {
		t.Fatal("a relative path must be refused")
	}
}

func TestStreamSendsOnlyChangedFrames(t *testing.T) {
	screen := &fakeScreen{}
	c, stop := startAgent(t, agent.Options{Exec: fakeExec, Capture: screen})
	defer stop()
	var frames atomic.Int32
	sctx, cancel := context.WithCancel(ctx)
	streamDone := make(chan error, 1)
	go func() {
		streamDone <- c.Stream(sctx, agentproto.StreamParams{Format: "jpeg", Quality: 50, FPS: 30, KeepaliveMS: 60000},
			func(meta agentproto.CaptureResult, frame []byte) {
				if meta.Width == 64 && bytes.HasPrefix(frame, []byte{0xFF, 0xD8}) {
					frames.Add(1)
				}
			})
	}()
	// Wait for captures rather than for time, so a busy machine cannot fail the test.
	waitCaptures := func(n int32) {
		t.Helper()
		target := screen.calls.Load() + n
		deadline := time.Now().Add(10 * time.Second)
		for screen.calls.Load() < target {
			if time.Now().After(deadline) {
				t.Fatalf("only %d captures: the stream is not polling", screen.calls.Load())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitCaptures(8) // an unchanged screen
	first := frames.Load()
	screen.set(200)
	waitCaptures(8) // the change, then the new screen unchanged
	cancel()
	if err := <-streamDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("stream ended with %v", err)
	}
	if first > 1 {
		t.Fatalf("%d frames for an unchanged screen, want at most 1", first)
	}
	if frames.Load() < 1 || frames.Load() > 2 {
		t.Fatalf("%d frames in total, want the change to arrive once", frames.Load())
	}
}

func TestCallsFailAsTransportErrorsWhenTheAgentDies(t *testing.T) {
	block := make(chan struct{})
	exec := func(ctx context.Context, _, _ []string, _ []byte) ([]byte, []byte, int, error) {
		select { // like a real process, a command is killed when the connection ends
		case <-block:
		case <-ctx.Done():
		}
		return nil, nil, 0, nil
	}
	c, stop := startAgent(t, agent.Options{Exec: exec, Capture: &fakeScreen{}})
	defer close(block)
	errc := make(chan error, 1)
	go func() {
		_, err := c.Exec(ctx, nil, "hang")
		errc <- err
	}()
	time.Sleep(50 * time.Millisecond)
	stop()
	err := <-errc
	if !errors.Is(err, agentproto.ErrTransport) || errors.Is(err, agentproto.ErrNotSent) {
		t.Fatalf("in-flight call: %v, want an ambiguous transport error", err)
	}
	if _, err := c.Exec(ctx, nil, "echo"); !errors.Is(err, agentproto.ErrNotSent) {
		t.Fatalf("call after close: %v, want ErrNotSent", err)
	}
}

func TestConnectWithoutHelloTimesOut(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	rwc := pipeConn{Reader: r, Writer: io.Discard, close: r.Close}
	start := time.Now()
	_, err := Connect(ctx, rwc, 100*time.Millisecond)
	if !errors.Is(err, agentproto.ErrNotSent) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("Connect did not honour its timeout")
	}
}

func TestConnectRejectsGarbage(t *testing.T) {
	rwc := pipeConn{Reader: strings.NewReader("Welcome to the shell\n...................."), Writer: io.Discard,
		close: func() error { return nil }}
	if _, err := Connect(ctx, rwc, time.Second); err == nil {
		t.Fatal("a stream that is not the protocol must be refused")
	}
}
