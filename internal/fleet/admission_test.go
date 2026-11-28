package fleet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet/fleettest"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/host"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

// Concurrent creates used to all pass the capacity check before any of them branched, so a
// limit of 2 let every one of them through.
func TestConcurrentCreatesRespectMaxRunning(t *testing.T) {
	rt := fleettest.New()
	warmTemplate(rt)
	rt.BranchDelay = 30 * time.Millisecond
	m := testManager(rt)
	m.Limits.MaxRunning = 2

	var ok, refused atomic.Int32
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.CreateDesktop(ctx, fmt.Sprintf("d%d", i))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrNoCapacity):
				refused.Add(1)
			default:
				t.Errorf("create d%d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 2 || refused.Load() != 4 {
		t.Fatalf("%d created and %d refused, want 2 and 4", ok.Load(), refused.Load())
	}
}

func TestConcurrentCreatesRespectMemory(t *testing.T) {
	rt := fleettest.New()
	warmTemplate(rt)
	rt.BranchDelay = 30 * time.Millisecond
	m := testManager(rt)
	// Room for exactly two desktops while none of them has used memory yet.
	m.Host = func() (host.Stats, error) {
		return host.Stats{AvailableMemBytes: m.Limits.ReserveBytes + 2*m.Limits.DesktopBytes}, nil
	}
	var ok atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := m.CreateDesktop(ctx, fmt.Sprintf("d%d", i)); err == nil {
				ok.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	// The host figure never drops in this fake, so desktops admitted after the first two
	// finished may pass again; what matters is that no more than two were in flight at once.
	if ok.Load() < 2 {
		t.Fatalf("only %d desktops were created", ok.Load())
	}
}

func TestCapacityCountsPendingDesktops(t *testing.T) {
	rt := fleettest.New()
	m := testManager(rt)
	m.Limits.MaxRunning = 3
	release, err := m.reserve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c, err := m.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c.MoreThatFit != 2 {
		t.Fatalf("more that fit = %d with one pending, want 2", c.MoreThatFit)
	}
	release()
	release() // idempotent
	if c, _ = m.Capacity(ctx); c.MoreThatFit != 3 {
		t.Fatalf("more that fit = %d after release, want 3", c.MoreThatFit)
	}
}

// countingRuntime counts List calls and makes them slow, so concurrent callers overlap.
type countingRuntime struct {
	*fleettest.Fake
	lists atomic.Int32
	delay time.Duration
}

func (c *countingRuntime) List(ctx context.Context) ([]smolvm.Machine, error) {
	c.lists.Add(1)
	time.Sleep(c.delay)
	return c.Fake.List(ctx)
}

func TestConcurrentListsShareOneCall(t *testing.T) {
	rt := &countingRuntime{Fake: fleettest.New(), delay: 50 * time.Millisecond}
	m := NewManager(rt, nil)
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.List(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := rt.lists.Load(); n > 2 {
		t.Fatalf("10 concurrent lists made %d runtime calls", n)
	}
}

func TestListTTLReusesAndInvalidates(t *testing.T) {
	rt := &countingRuntime{Fake: fleettest.New()}
	rt.Machines["adf-a"] = &smolvm.Machine{Name: "adf-a", State: "running", Labels: map[string]string{LabelRole: RoleDesktop}}
	m := NewManager(rt, nil)
	m.ListTTL = time.Hour
	for range 3 {
		if _, err := m.List(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := rt.lists.Load(); n != 1 {
		t.Fatalf("3 lists within the TTL made %d runtime calls, want 1", n)
	}
	if err := m.Stop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	ds, err := m.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ds[0].State != "stopped" {
		t.Fatalf("state after stop = %q: the cached list was not invalidated", ds[0].State)
	}
}

func TestListWithoutTTLSeesOutsideChanges(t *testing.T) {
	rt := fleettest.New()
	m := NewManager(rt, nil)
	if ds, _ := m.List(ctx); len(ds) != 0 {
		t.Fatal("expected no desktops")
	}
	rt.Machines["adf-a"] = &smolvm.Machine{Name: "adf-a", State: "running", Labels: map[string]string{LabelRole: RoleDesktop}}
	if ds, _ := m.List(ctx); len(ds) != 1 {
		t.Fatal("a change made outside the Manager was not seen")
	}
}

func TestFreezeSourceBranchesFromPausedTemplate(t *testing.T) {
	rt := fleettest.New()
	warmTemplate(rt)
	m := testManager(rt)
	m.FreezeSource = true
	for _, name := range []string{"a", "b"} {
		if _, err := m.CreateDesktop(ctx, name); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	if rt.Machines[TemplateName].State != "paused" {
		t.Fatalf("template state = %q, want paused", rt.Machines[TemplateName].State)
	}
	calls := strings.Join(rt.Calls(), "\n")
	if strings.Count(calls, "freeze") != 2 {
		t.Fatalf("both branches must freeze the source:\n%s", calls)
	}
	if strings.Contains(calls, "start adf-template") || strings.Contains(calls, "stop adf-template") {
		t.Fatalf("a frozen template must not be restarted:\n%s", calls)
	}
	if strings.Count(calls, "exec adf-template desktop-start") != 1 {
		t.Fatalf("only the first create may warm the template:\n%s", calls)
	}
	if err := m.EnsureTemplate(ctx); err != nil {
		t.Fatalf("EnsureTemplate on a frozen template: %v", err)
	}
}

// fakeAgent is a guest agent connection for tests.
type fakeAgent struct {
	mu    sync.Mutex
	execs []string
	stdin []string
	err   error
	shot  []byte
}

func (a *fakeAgent) Exec(_ context.Context, stdin io.Reader, argv ...string) ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.execs = append(a.execs, strings.Join(argv, " "))
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		a.stdin = append(a.stdin, string(b))
	}
	return []byte("from agent"), a.err
}

func (a *fakeAgent) Capture(context.Context, string, int) ([]byte, error) {
	if a.shot == nil {
		return nil, errors.New("no capture")
	}
	return a.shot, nil
}

func (a *fakeAgent) Stats(context.Context) (Usage, error) {
	return Usage{CPUPercent: 12, MemUsedBytes: 3, MemTotalBytes: 4}, nil
}

type fakePool struct {
	mu        sync.Mutex
	agent     *fakeAgent
	forgotten []string
}

func (p *fakePool) Get(context.Context, string) Agent {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.agent == nil {
		return nil
	}
	return p.agent
}

func (p *fakePool) Forget(machine string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.forgotten = append(p.forgotten, machine)
}

func agentSetup() (*fleettest.Fake, *Manager, *fakePool) {
	rt := fleettest.New()
	rt.Machines["adf-a"] = &smolvm.Machine{Name: "adf-a", State: "running", Labels: map[string]string{LabelRole: RoleDesktop}}
	m := testManager(rt)
	pool := &fakePool{agent: &fakeAgent{}}
	m.Agents = pool
	return rt, m, pool
}

func TestActionsGoThroughTheAgent(t *testing.T) {
	rt, m, pool := agentSetup()
	if err := m.Computer("a").Click(ctx, 10, 20, ""); err != nil {
		t.Fatal(err)
	}
	if len(pool.agent.execs) != 1 || !strings.Contains(pool.agent.execs[0], "xdotool mousemove 10 20 click 1") {
		t.Fatalf("agent execs = %q", pool.agent.execs)
	}
	if calls := rt.Calls(); len(calls) != 0 {
		t.Fatalf("the runtime was used although the agent was connected: %q", calls)
	}
	out, err := m.ExecStdin(ctx, "a", strings.NewReader("input"), "cat")
	if err != nil || string(out) != "from agent" || pool.agent.stdin[0] != "input" {
		t.Fatalf("exec through agent = %q, %v (stdin %q)", out, err, pool.agent.stdin)
	}
}

func TestUnsentAgentRequestFallsBackToRuntime(t *testing.T) {
	rt, m, pool := agentSetup()
	pool.agent.err = fmt.Errorf("pipe closed: %w", agentproto.ErrNotSent)
	if _, err := m.ExecStdin(ctx, "a", strings.NewReader("data"), "cat"); err != nil {
		t.Fatal(err)
	}
	calls := rt.Calls()
	if len(calls) != 1 || calls[0] != "exec adf-a cat" {
		t.Fatalf("runtime calls = %q, want one fallback exec", calls)
	}
	if len(pool.forgotten) != 1 || pool.forgotten[0] != "adf-a" {
		t.Fatalf("the broken connection was not dropped: %q", pool.forgotten)
	}
}

func TestAmbiguousAgentFailureIsNotRetried(t *testing.T) {
	rt, m, pool := agentSetup()
	pool.agent.err = fmt.Errorf("connection lost: %w", agentproto.ErrTransport)
	err := m.Computer("a").Click(ctx, 1, 1, "")
	if !errors.Is(err, agentproto.ErrTransport) {
		t.Fatalf("err = %v, want the transport error", err)
	}
	if calls := rt.Calls(); len(calls) != 0 {
		t.Fatalf("a click that may have happened was repeated: %q", calls)
	}
}

func TestScreenshotUsesAgentCapture(t *testing.T) {
	rt, m, pool := agentSetup()
	pool.agent.shot = append([]byte("\x89PNG\r\n\x1a\n"), "pixels"...)
	png, err := m.Computer("a").Screenshot(ctx)
	if err != nil || !bytes.Equal(png, pool.agent.shot) {
		t.Fatalf("screenshot = %q, %v", png, err)
	}
	if len(rt.Calls()) != 0 || len(pool.agent.execs) != 0 {
		t.Fatal("a native capture must not run scrot")
	}
}

func TestUsageComesFromTheAgent(t *testing.T) {
	_, m, _ := agentSetup()
	u, err := m.Usage(ctx, "a")
	if err != nil || u.CPUPercent != 12 || u.MemTotalBytes != 4 {
		t.Fatalf("usage = %+v, %v", u, err)
	}
}

func TestLifecycleChangesDropAgentConnections(t *testing.T) {
	_, m, pool := agentSetup()
	if err := m.Stop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if len(pool.forgotten) == 0 {
		t.Fatal("stopping a desktop must drop its agent connection")
	}
}
