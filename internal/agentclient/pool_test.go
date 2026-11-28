package agentclient

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agent"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
)

// agentDialer starts a real agent on pipes for every dial, unless broken is set.
type agentDialer struct {
	dials  atomic.Int32
	broken atomic.Bool
}

func (d *agentDialer) dial(_ context.Context, _ string) (io.ReadWriteCloser, error) {
	d.dials.Add(1)
	if d.broken.Load() {
		return nil, errors.New("no such machine")
	}
	h2aR, h2aW := io.Pipe()
	a2hR, a2hW := io.Pipe()
	go func() {
		_ = agent.Serve(context.Background(), h2aR, a2hW, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}})
		_ = a2hW.Close()
	}()
	return pipeConn{Reader: a2hR, Writer: h2aW, close: func() error { _ = h2aW.Close(); return a2hR.Close() }}, nil
}

func TestPoolReusesOneConnection(t *testing.T) {
	d := &agentDialer{}
	p := &Pool{Dial: d.dial}
	defer p.Close()
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if p.Client(ctx, "adf-a") == nil {
				t.Error("no client")
			}
		}()
	}
	wg.Wait()
	if n := d.dials.Load(); n != 1 {
		t.Fatalf("%d dials for one machine, want 1", n)
	}
}

func TestPoolGetNeverWaitsForADial(t *testing.T) {
	d := &agentDialer{}
	p := &Pool{Dial: func(ctx context.Context, m string) (io.ReadWriteCloser, error) {
		time.Sleep(200 * time.Millisecond)
		return d.dial(ctx, m)
	}}
	defer p.Close()
	start := time.Now()
	if a := p.Get(ctx, "adf-a"); a != nil {
		t.Fatal("Get returned an agent before any connection existed")
	}
	if time.Since(start) > 50*time.Millisecond {
		t.Fatal("Get waited for the dial")
	}
	deadline := time.Now().Add(2 * time.Second)
	for p.Get(ctx, "adf-a") == nil {
		if time.Now().After(deadline) {
			t.Fatal("the background dial never connected")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := d.dials.Load(); n != 1 {
		t.Fatalf("%d dials, want 1", n)
	}
}

func TestPoolBacksOffAndForgetClearsIt(t *testing.T) {
	d := &agentDialer{}
	d.broken.Store(true)
	p := &Pool{Dial: d.dial, Backoff: time.Hour}
	defer p.Close()
	for range 3 {
		if p.Client(ctx, "adf-a") != nil {
			t.Fatal("connected to a broken machine")
		}
	}
	if n := d.dials.Load(); n != 1 {
		t.Fatalf("%d dials during backoff, want 1", n)
	}
	d.broken.Store(false)
	p.Forget("adf-a")
	if p.Client(ctx, "adf-a") == nil {
		t.Fatal("no connection after Forget cleared the backoff")
	}
}

func TestPoolRedialsADeadConnection(t *testing.T) {
	d := &agentDialer{}
	p := &Pool{Dial: d.dial}
	defer p.Close()
	c := p.Client(ctx, "adf-a")
	_ = c.Close()
	c2 := p.Client(ctx, "adf-a")
	if c2 == nil || c2 == c {
		t.Fatal("a dead connection was handed out again")
	}
	if _, err := c2.Exec(ctx, nil, "echo", "ok"); err != nil {
		t.Fatal(err)
	}
}

func TestPoolInstallsOnceThenRetries(t *testing.T) {
	d := &agentDialer{}
	d.broken.Store(true)
	var installs atomic.Int32
	p := &Pool{Dial: d.dial, Backoff: time.Nanosecond, Install: func(context.Context, string) error {
		installs.Add(1)
		d.broken.Store(false) // installing the agent fixes the machine
		return nil
	}}
	defer p.Close()
	if p.Client(ctx, "adf-a") == nil {
		t.Fatal("no connection after installing the agent")
	}
	p.Forget("adf-a")
	d.broken.Store(true)
	p.Client(ctx, "adf-a")
	if n := installs.Load(); n != 1 {
		t.Fatalf("installed %d times, want once per machine per pool", n)
	}
	_ = p.Statuses()
}

func TestInstallSkipsCurrentVersionAndCopiesOtherwise(t *testing.T) {
	var copied []byte
	execWith := func(installed string) func(context.Context, io.Reader, ...string) ([]byte, error) {
		return func(_ context.Context, stdin io.Reader, argv ...string) ([]byte, error) {
			script := argv[len(argv)-1]
			switch {
			case strings.HasPrefix(script, "uname"):
				return []byte("aarch64\n" + installed + "\n"), nil
			case strings.HasPrefix(script, "cat >"):
				copied, _ = io.ReadAll(stdin)
				return nil, nil
			}
			return nil, errors.New("unexpected " + script)
		}
	}
	binary := func(uname string) ([]byte, error) {
		if uname != "aarch64" {
			t.Fatalf("asked for %q", uname)
		}
		return []byte("ELF"), nil
	}
	if err := Install(ctx, execWith(agentproto.AgentVersion), binary); err != nil || copied != nil {
		t.Fatalf("current version: err %v, copied %q", err, copied)
	}
	if err := Install(ctx, execWith("0.0.1"), binary); err != nil || string(copied) != "ELF" {
		t.Fatalf("old version: err %v, copied %q", err, copied)
	}
	copied = nil
	if err := Install(ctx, execWith(""), binary); err != nil || string(copied) != "ELF" {
		t.Fatalf("no agent: err %v, copied %q", err, copied)
	}
}
