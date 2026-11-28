package agentclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agent"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
)

// echoServer accepts connections and echoes them; it reports each connection's end.
func echoServer(t *testing.T) (addr string, closed <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	ends := make(chan struct{}, 16)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(conn, conn)
				_ = conn.Close()
				ends <- struct{}{}
			}()
		}
	}()
	return ln.Addr().String(), ends
}

func TestTunnelCarriesMoreThanTheWindowInBothDirections(t *testing.T) {
	c, stop := startAgent(t, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}})
	defer stop()
	addr, _ := echoServer(t)

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := c.Dial(ctx, addr)
			if err != nil {
				t.Errorf("dial %d: %v", i, err)
				return
			}
			defer conn.Close()
			want := make([]byte, 3*agentproto.Window+12345)
			_, _ = rand.Read(want)
			go func() { _, _ = conn.Write(want) }()
			got := make([]byte, len(want))
			if _, err := io.ReadFull(conn, got); err != nil {
				t.Errorf("read %d: %v", i, err)
				return
			}
			if !bytes.Equal(got, want) {
				t.Errorf("channel %d corrupted the data", i)
			}
		}()
	}
	wg.Wait()
}

func TestTunnelSlowReaderDoesNotStallOtherChannels(t *testing.T) {
	c, stop := startAgent(t, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}})
	defer stop()
	// A server that sends far more than the window to a reader that never reads.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write(make([]byte, 8*agentproto.Window))
	}()
	stuck, err := c.Dial(ctx, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer stuck.Close()
	time.Sleep(100 * time.Millisecond) // let the sender fill its window

	addr, _ := echoServer(t)
	conn, err := c.Dial(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("other channel stalled: %q, %v", buf, err)
	}
	if out, err := c.Exec(ctx, nil, "echo", "still", "here"); err != nil || string(out) != "still here" {
		t.Fatalf("requests stalled: %q, %v", out, err)
	}
}

func TestTunnelCloseReachesTheOtherSide(t *testing.T) {
	c, stop := startAgent(t, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}})
	defer stop()
	addr, ended := echoServer(t)
	conn, err := c.Dial(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("closing on the host did not close the connection in the desktop")
	}

	// A server that hangs up: the host reads what was sent, then EOF.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			_, _ = conn.Write([]byte("bye"))
			_ = conn.Close()
		}
	}()
	conn, err = c.Dial(ctx, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(conn)
	if err != nil || string(b) != "bye" {
		t.Fatalf("read %q, %v", b, err)
	}
	deadline := time.Now().Add(time.Second)
	for c.Tunnels() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := c.Tunnels(); n != 0 {
		t.Fatalf("%d tunnels left open", n)
	}
}

func TestTunnelCarriesHTTP(t *testing.T) {
	c, stop := startAgent(t, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}})
	defer stop()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello from " + r.URL.Path))
	}))
	defer srv.Close()
	hc := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) { return c.Dial(ctx, addr) },
	}}
	for range 3 { // keep-alive reuses the tunnel
		res, err := hc.Get(srv.URL + "/json/version")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if string(b) != "hello from /json/version" {
			t.Fatalf("body %q", b)
		}
	}
}

func TestTunnelDialFailureAndLostConnection(t *testing.T) {
	c, stop := startAgent(t, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}})
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	refused := ln.Addr().String()
	_ = ln.Close()
	if _, err := c.Dial(ctx, refused); err == nil || errors.Is(err, agentproto.ErrTransport) {
		t.Fatalf("a refused dial must be an agent error: %v", err)
	}

	addr, _ := echoServer(t)
	conn, err := c.Dial(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	stop() // the agent connection goes away
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, agentproto.ErrTransport) {
		t.Fatalf("read after the connection was lost = %v, want ErrTransport", err)
	}
}

func TestTunnelReadDeadline(t *testing.T) {
	c, stop := startAgent(t, agent.Options{Exec: fakeExec, Capture: &fakeScreen{}})
	defer stop()
	addr, _ := echoServer(t)
	conn, err := c.Dial(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	start := time.Now()
	var ne net.Error
	if _, err := conn.Read(make([]byte, 1)); !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("read = %v, want a timeout", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("deadline fired late")
	}
}
