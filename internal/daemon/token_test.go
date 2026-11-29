package daemon

import (
	"os"
	"path/filepath"
	"testing"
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
