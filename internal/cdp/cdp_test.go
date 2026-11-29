package cdp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// silentBrowser is a DevTools endpoint that accepts every call and never answers, like a
// Chromium that is hung or out of memory.
func silentBrowser(t *testing.T) string {
	t.Helper()
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"Browser":"Fake","webSocketDebuggerUrl":"ws://` + srv.Listener.Addr().String() + `/ws"}`))
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		for {
			if _, _, err := ws.Read(r.Context()); err != nil {
				return
			}
		}
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

func TestCallWithoutDeadlineGivesUpOnAHungBrowser(t *testing.T) {
	old := defaultCallTimeout
	defaultCallTimeout = 300 * time.Millisecond
	defer func() { defaultCallTimeout = old }()

	addr := silentBrowser(t)
	conn, err := Dial(context.Background(), func(ctx context.Context, a string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", a)
	}, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	start := time.Now()
	err = conn.Call(context.Background(), "", "Target.getTargets", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "did not answer") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Call = %v, want a did-not-answer deadline error", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Call took %s", d)
	}
}

func TestDialGivesUpOnABrowserThatNeverAnswers(t *testing.T) {
	old := dialTimeout
	dialTimeout = 300 * time.Millisecond
	defer func() { dialTimeout = old }()

	release := make(chan struct{})
	defer close(release)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	start := time.Now()
	_, err := Dial(context.Background(), func(ctx context.Context, a string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", a)
	}, srv.Listener.Addr().String())
	if err == nil {
		t.Fatal("Dial succeeded against a browser that never answers")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Dial took %s, want it to give up after the timeout", d)
	}
}
