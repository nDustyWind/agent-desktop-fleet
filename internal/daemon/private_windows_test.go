//go:build windows

package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestMakePrivateLeavesOnlyTheCurrentUser(t *testing.T) {
	p := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := makePrivate(p); err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		t.Fatalf("dacl %v, %v", dacl, err)
	}
	if dacl.AceCount != 1 {
		t.Fatalf("%d access entries, want only the current user's", dacl.AceCount)
	}
	if ctrl, _, _ := sd.Control(); ctrl&windows.SE_DACL_PROTECTED == 0 {
		t.Fatal("the list still inherits entries from the folder")
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != "x" {
		t.Fatalf("owner can no longer read it: %v", err)
	}
}
