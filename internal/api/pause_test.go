package api

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestPauseUnsupportedIsCachedAndNeverClaimsSuccessOnError(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		writeJSON(w, 200, Info{PauseUnsupported: "no hypervisor"})
	}))
	c := NewClient(srv.URL, "t")
	for i := 0; i < 3; i++ {
		if got := c.PauseUnsupported(); got != "no hypervisor" {
			t.Fatalf("got %q", got)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("daemon asked %d times, want 1", hits.Load())
	}
	srv.Close()

	down := NewClient(srv.URL, "t")
	if got := down.PauseUnsupported(); got == "" {
		t.Fatal("an unreachable daemon must not report that pausing works")
	}
}
