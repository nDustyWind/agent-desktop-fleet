//go:build integration

package agentclient

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentbin"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress/proxy"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

// TestRealAgentOverSmolvmExec installs the embedded agent into a small real machine and
// talks to it over `smolvm machine exec -i`, the transport adf uses on every host. It shows
// whether that stream is live (not buffered) and how fast a tunnel through it is.
//
//	sh scripts/build-agent.sh
//	ADF_SMOLVM=/path/to/smolvm go test -tags integration -run TestRealAgent ./internal/agentclient -v
func TestRealAgentOverSmolvmExec(t *testing.T) {
	if !agentbin.Available() {
		t.Skip("no embedded agent; run scripts/build-agent.sh")
	}
	bin := os.Getenv("ADF_SMOLVM")
	if bin == "" {
		bin = "smolvm"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	rt := smolvm.New(bin, runner.Exec{})
	rt.Log = t.Logf
	name := "adf-real-agent-test"
	_ = rt.Delete(ctx, name, false)
	t.Cleanup(func() { _ = rt.Delete(context.Background(), name, false) })
	tcp := os.Getenv("ADF_AGENT_TRANSPORT") == "tcp" || (os.Getenv("ADF_AGENT_TRANSPORT") == "" && runtime.GOOS == "windows")
	var port int
	opts := smolvm.CreateOpts{Name: name, Image: "alpine", CPUs: 1, MemoryMiB: 384, OverlayGiB: 1, Net: true}
	if tcp {
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		port = l.Addr().(*net.TCPAddr).Port
		l.Close()
		opts.Ports = []string{fmt.Sprintf("%d:%d", port, agentproto.GuestPort)}
	}
	if err := rt.Create(ctx, opts); err != nil {
		t.Fatal(err)
	}
	if err := rt.Start(ctx, name, false); err != nil {
		t.Fatal(err)
	}
	exec := func(ctx context.Context, stdin io.Reader, argv ...string) ([]byte, error) {
		return rt.Exec(ctx, name, stdin, argv...)
	}
	dial := SmolvmExecDialer(bin)
	var copyFn CopyFunc
	if tcp {
		copyFn = func(ctx context.Context, data []byte, guestPath string) error {
			p := filepath.Join(t.TempDir(), "agent")
			if err := os.WriteFile(p, data, 0o644); err != nil {
				return err
			}
			return rt.CopyTo(ctx, name, p, guestPath)
		}
		ta := &TCPAgent{Port: func(context.Context, string) (int, error) { return port, nil }, Secret: []byte("test-secret-0123456789"),
			Exec: func(ctx context.Context, m string, argv ...string) error {
				_, err := rt.Exec(ctx, m, nil, argv...)
				return err
			},
			Detach: rt.ExecDetached}
		dial = ta.Dialer()
	}
	start := time.Now()
	if err := InstallWith(ctx, exec, copyFn, agentbin.Binary); err != nil {
		t.Fatal(err)
	}
	t.Logf("install: %s (tcp transport: %v)", time.Since(start).Round(time.Millisecond), tcp)

	start = time.Now()
	rwc, err := dial(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Connect(ctx, rwc, 30*time.Second)
	if err != nil {
		t.Fatalf("no hello over smolvm exec -i (is the stream buffered?): %v", err)
	}
	defer c.Close()
	t.Logf("hello after %s: %+v", time.Since(start).Round(time.Millisecond), c.Hello())

	const rounds = 20
	start = time.Now()
	for i := 0; i < rounds; i++ {
		if err := c.Ping(ctx); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("ping round trip: %s", (time.Since(start) / rounds).Round(time.Microsecond))

	start = time.Now()
	out, err := c.Exec(ctx, nil, "uname", "-a")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("exec through the agent: %s (%s)", time.Since(start).Round(time.Millisecond), strings.TrimSpace(string(out)))

	// A server on the guest's loopback that sends 64 MiB, read through a tunnel.
	const size = 64 << 20
	if _, err := c.Exec(ctx, nil, "sh", "-c",
		"(head -c 67108864 /dev/zero | nc -l -p 9555) </dev/null >/dev/null 2>&1 & sleep 0.5"); err != nil {
		t.Fatal(err)
	}
	conn, err := c.Dial(ctx, "127.0.0.1:9555")
	if err != nil {
		t.Fatalf("tunnel to the guest's loopback: %v", err)
	}
	start = time.Now()
	n, err := io.Copy(io.Discard, conn)
	el := time.Since(start)
	conn.Close()
	if err != nil {
		t.Fatalf("after %d bytes: %v", n, err)
	}
	t.Logf("tunnel download: %d MiB in %s = %.1f MiB/s", n>>20, el.Round(time.Millisecond), float64(n)/(1<<20)/el.Seconds())
	if n != size {
		t.Fatalf("read %d bytes, want %d", n, size)
	}

	// Egress: an app in the guest (busybox wget, which reads http_proxy) reaches a page served
	// on the host only through the agent's local proxy and the host's opener.
	site, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer site.Close()
	go func() {
		for {
			sc, err := site.Accept()
			if err != nil {
				return
			}
			go func() {
				defer sc.Close()
				buf := make([]byte, 4096)
				_, _ = sc.Read(buf)
				io.WriteString(sc, "HTTP/1.0 200 OK\r\nContent-Type: text/plain\r\n\r\nhello from the host\n")
			}()
		}
	}()
	var targets []string
	c.SetOpener(func(ctx context.Context, r proxy.Request) (net.Conn, error) {
		targets = append(targets, r.Target)
		if !strings.HasPrefix(r.Target, "site.test:") {
			return nil, &proxy.DeniedError{Reason: "not on the allow list"}
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", site.Addr().String())
	})
	res, err := c.Egress(ctx, agentproto.EgressParams{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("local proxy in the guest: %s", res.Listen)
	start = time.Now()
	out, err = c.Exec(ctx, nil, "wget", "-q", "-O-", "http://site.test/")
	if err != nil || !strings.Contains(string(out), "hello from the host") {
		t.Fatalf("wget through the local proxy: %q, %v (targets %q)", out, err, targets)
	}
	t.Logf("page through the local proxy: %s", time.Since(start).Round(time.Millisecond))
	if out, err := c.Exec(ctx, nil, "wget", "-q", "-O-", "http://elsewhere.test/"); err == nil {
		t.Fatalf("a refused destination loaded: %q", out)
	}
	if _, err := c.Egress(ctx, agentproto.EgressParams{}); err != nil {
		t.Fatal(err)
	}
}
