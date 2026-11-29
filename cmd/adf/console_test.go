package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConsoleNewTokenReplacesTheTokenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "console.token")
	old := strings.Repeat("ab", 32)
	if err := os.WriteFile(path, []byte(old+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := rotateConsoleToken(context.Background(), &out, dir); err != nil { // no daemon runs in dir
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if got := strings.TrimSpace(string(b)); len(got) != 64 || got == old {
		t.Fatalf("token file holds %q after rotation (old %q)", got, old)
	}
}

func TestConsoleNewTokenIsDocumentedAndRejectedWithoutDaemon(t *testing.T) {
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"console", "--help"})
	if err := root.Execute(); err != nil || !strings.Contains(out.String(), "--new-token") {
		t.Fatalf("--help does not list --new-token: %v\n%s", err, out.String())
	}
	t.Setenv("ADF_DAEMON", "off")
	root = newRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetArgs([]string{"console", "--new-token"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "--new-token") {
		t.Fatalf("err = %v", err)
	}
}
