package agentclient

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agent"
)

// guest stands in for a desktop: a token file and, once started, a listening agent.
type guest struct {
	t     *testing.T
	l     net.Listener
	mu    sync.Mutex
	token string
	runs  int
}

func (g *guest) exec(_ context.Context, _ string, argv ...string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.token = argv[len(argv)-1] // sh -c SCRIPT TOKEN
	return nil
}

func (g *guest) detach(context.Context, string, ...string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.runs++
	if g.runs > 1 {
		return nil // the port is taken: a second copy exits at once
	}
	ctx, cancel := context.WithCancel(context.Background())
	g.t.Cleanup(cancel)
	go agent.ServeListener(ctx, g.l, func() (string, error) {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.token, nil
	}, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}})
	return nil
}

func newGuest(t *testing.T) (*guest, *TCPAgent) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := &guest{t: t, l: l}
	port := l.Addr().(*net.TCPAddr).Port
	ta := &TCPAgent{
		Port:         func(context.Context, string) (int, error) { return port, nil },
		Secret:       []byte("0123456789abcdef"),
		Exec:         g.exec,
		Detach:       g.detach,
		StartTimeout: 5 * time.Second,
	}
	return g, ta
}

func TestTCPDialerStartsTheAgentAndConnects(t *testing.T) {
	g, ta := newGuest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Nothing listens yet... except the listener itself, which accepts but never answers:
	// like smolvm's published port with no agent behind it.
	rwc, err := ta.Dialer()(ctx, "adf-a")
	if err != nil {
		t.Fatal(err)
	}
	c, err := Connect(ctx, rwc, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if g.runs != 1 || g.token != ta.Token("adf-a") {
		t.Fatalf("runs %d, token %q", g.runs, g.token)
	}
	if out, err := c.Exec(ctx, nil, "echo", "hi"); err != nil || string(out) != "hi" {
		t.Fatalf("exec: %q, %v", out, err)
	}
}

func TestTCPAgentTakesANewTokenWithoutRestarting(t *testing.T) {
	g, ta := newGuest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rwc, err := ta.Dialer()(ctx, "adf-parent")
	if err != nil {
		t.Fatal(err)
	}
	rwc.Close()
	// A copy of the desktop under another name: its agent is the same running process.
	rwc, err = ta.Dialer()(ctx, "adf-child")
	if err != nil {
		t.Fatal(err)
	}
	defer rwc.Close()
	if g.runs != 2 || g.token != ta.Token("adf-child") {
		t.Fatalf("runs %d, token %q", g.runs, g.token)
	}
}

func TestTCPAgentRefusesAWrongToken(t *testing.T) {
	g, ta := newGuest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := ta.Dialer()(ctx, "adf-a"); err != nil {
		t.Fatal(err)
	}
	port, _ := ta.Port(ctx, "")
	if _, err := dialAgent(ctx, port, "not-the-token", time.Second); err == nil {
		t.Fatal("a wrong token got an answer")
	}
	if g.runs != 1 {
		t.Fatalf("the agent was started %d times, want 1", g.runs)
	}
}

func TestLoadSecretPersists(t *testing.T) {
	p := t.TempDir() + "/sub/agent.key"
	a, err := LoadSecret(p)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadSecret(p)
	if err != nil || string(a) != string(b) || len(a) != 32 {
		t.Fatalf("secrets differ or are short: %x %x %v", a, b, err)
	}
}
