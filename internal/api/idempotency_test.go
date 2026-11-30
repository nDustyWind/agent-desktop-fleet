package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// A command that already ran must not run again when the connection was cut before the client
// saw the answer and the client retries (here against the same daemon, with a refreshed token).
func TestReplayAfterCutConnectionRunsOnce(t *testing.T) {
	var runs, calls atomic.Int32
	run := idempotent(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		runs.Add(1)
		io.WriteString(w, "ran:"+string(b))
	}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			run.ServeHTTP(httptest.NewRecorder(), r) // the command runs ...
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close() // ... and the answer never arrives
			return
		}
		run.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "old")
	c.SetReauth(func(context.Context) (string, string, error) { return srv.URL, "new", nil })
	code, body := get(t, c, "cmd")
	if code != 200 || body != "ran:cmd" {
		t.Fatalf("got %d %q", code, body)
	}
	if runs.Load() != 1 {
		t.Fatalf("the command ran %d times, want 1", runs.Load())
	}
}

func TestIdempotencyKeyScopes(t *testing.T) {
	var runs atomic.Int32
	h := idempotent(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { runs.Add(1); io.WriteString(w, "x") }))
	post := func(path, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(""))
		if key != "" {
			req.Header.Set(IdempotencyHeader, key)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	post("/a", "k")
	if w := post("/a", "k"); w.Header().Get("Idempotent-Replay") != "true" || w.Body.String() != "x" {
		t.Fatal("same key and route must replay")
	}
	post("/b", "k") // another route
	post("/a", "")  // no key
	post("/a", "")
	if runs.Load() != 4 {
		t.Fatalf("runs = %d, want 4 (first, other route, two keyless)", runs.Load())
	}
}

// A server error or an empty response is not replayed: a retry after a transient failure runs again.
func TestIdempotencyDoesNotKeepFailuresOrEmptyResponses(t *testing.T) {
	var runs atomic.Int32
	h := idempotent(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := runs.Add(1)
		switch r.URL.Path {
		case "/fail":
			if n == 1 {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			io.WriteString(w, "fine")
		case "/empty": // writes nothing at all
		}
	}))
	post := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(""))
		req.Header.Set(IdempotencyHeader, "k")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	post("/fail")
	if w := post("/fail"); w.Header().Get("Idempotent-Replay") == "true" || w.Body.String() != "fine" {
		t.Fatalf("a 500 was replayed: %d %q", w.Code, w.Body.String())
	}
	post("/empty")
	if w := post("/empty"); w.Header().Get("Idempotent-Replay") == "true" {
		t.Fatal("an empty response was kept and replayed")
	}
}
