package daemon

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/httpauth"
)

func TestStableTokenSurvivesRestarts(t *testing.T) {
	dir := t.TempDir()
	a, err := stableToken(dir, "console.token")
	if err != nil || len(a) != 64 {
		t.Fatalf("first token %q, %v", a, err)
	}
	b, err := stableToken(dir, "console.token")
	if err != nil || a != b {
		t.Fatalf("a restart changed the token: %q then %q (%v)", a, b, err)
	}
	other, _ := stableToken(dir, "other.token")
	if other == a {
		t.Fatal("two names share a token")
	}
}

func TestStableTokenReplacesDamagedFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "console.token"), []byte("not a token"), 0o600); err != nil {
		t.Fatal(err)
	}
	tok, err := stableToken(dir, "console.token")
	if err != nil || len(tok) != 64 {
		t.Fatalf("token %q, %v", tok, err)
	}
	again, _ := stableToken(dir, "console.token")
	if again != tok {
		t.Fatal("the replacement was not kept")
	}
}

func TestRotateConsoleTokenRefusesTheOldOne(t *testing.T) {
	dir := t.TempDir()
	old, err := stableToken(dir, consoleTokenName)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := RotateConsoleToken(dir)
	if err != nil || fresh == old || len(fresh) != 64 {
		t.Fatalf("rotated to %q from %q (%v)", fresh, old, err)
	}
	// the next daemon start reads the rotated token and serves it
	started, _ := stableToken(dir, consoleTokenName)
	if started != fresh {
		t.Fatalf("daemon start used %q, want the rotated %q", started, fresh)
	}
	h := httpauth.RequireToken(started, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	try := func(tok string) int {
		req := httptest.NewRequest("GET", "/?t="+tok, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	if try(fresh) != 200 || try(old) != 401 {
		t.Fatalf("new token %d, old token %d; want 200 and 401", try(fresh), try(old))
	}
}

func TestStableTokenRotatesWhenOlderThanMaxAge(t *testing.T) {
	dir := t.TempDir()
	a, _ := stableToken(dir, consoleTokenName)
	path := filepath.Join(dir, consoleTokenName)
	young := time.Now().Add(-tokenMaxAge + time.Hour)
	if err := os.Chtimes(path, young, young); err != nil {
		t.Fatal(err)
	}
	if b, _ := stableToken(dir, consoleTokenName); b != a {
		t.Fatal("a token younger than the limit was replaced")
	}
	oldT := time.Now().Add(-tokenMaxAge - time.Hour)
	if err := os.Chtimes(path, oldT, oldT); err != nil {
		t.Fatal(err)
	}
	c, err := stableToken(dir, consoleTokenName)
	if err != nil || c == a {
		t.Fatalf("an expired token was kept: %q (%v)", c, err)
	}
	if d, _ := stableToken(dir, consoleTokenName); d != c {
		t.Fatal("the replacement was not kept")
	}
}
