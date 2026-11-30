//go:build windows

package api

import (
	"path/filepath"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/windows"
)

// The journal is limited to the current user, like the daemon's other secrets.
func TestJournalFileIsPrivateOnWindows(t *testing.T) {
	dir := t.TempDir()
	var runs atomic.Int32
	h := idempotentIn(countingHandler(&runs, "x"), dir)
	idemPost(h, "/x", "k") // appends to a file created by the rewrite at startup
	sd, err := windows.GetNamedSecurityInfo(filepath.Join(dir, idemJournalName), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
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
		t.Fatal("the access list still inherits from the folder")
	}
}
