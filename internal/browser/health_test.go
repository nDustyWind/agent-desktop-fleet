package browser

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// devtools serves /json/version with h, and returns a Dial that reaches it.
func devtools(t *testing.T, h http.HandlerFunc) func(context.Context, string, string) (net.Conn, error) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}
}

func TestHealthTellsOkOffAndUnresponsive(t *testing.T) {
	old := healthTimeout
	healthTimeout = 300 * time.Millisecond
	defer func() { healthTimeout = old }()
	ctx := context.Background()

	ok := New(Options{Dial: devtools(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"Browser":"Fake","webSocketDebuggerUrl":"ws://127.0.0.1:1/x"}`))
	})})
	if got := ok.Health(ctx, "d"); got != HealthOK {
		t.Errorf("a browser that answers = %q, want %q", got, HealthOK)
	}

	// Chromium that is not running: the tunnel's dial is refused.
	off := New(Options{Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("connection refused")
	}})
	if got := off.Health(ctx, "d"); got != HealthOff {
		t.Errorf("a browser that is not running = %q, want %q", got, HealthOff)
	}

	// Chromium that is out of memory: it accepts the connection and never answers.
	release := make(chan struct{})
	defer close(release)
	hung := New(Options{Dial: devtools(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})})
	start := time.Now()
	if got := hung.Health(ctx, "d"); got != HealthUnresponsive {
		t.Errorf("a browser that hangs = %q, want %q", got, HealthUnresponsive)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Health took %s", d)
	}
}
