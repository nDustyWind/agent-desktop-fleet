//go:build integration

package smolvm

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
)

// TestRealStopAndRestart runs a small machine through stop and start with the real smolvm
// (ADF_SMOLVM, or smolvm on PATH), which exercises the Windows workarounds where they apply.
//
//	ADF_SMOLVM=/path/to/smolvm go test -tags integration -run TestRealStopAndRestart ./internal/smolvm -v
func TestRealStopAndRestart(t *testing.T) {
	bin := os.Getenv("ADF_SMOLVM")
	if bin == "" {
		bin = "smolvm"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	c := New(bin, runner.Exec{})
	c.Log = t.Logf
	name := "adf-real-stop-test"
	_ = c.Delete(ctx, name, false)
	t.Cleanup(func() {
		if err := c.Delete(context.Background(), name, false); err != nil && !IsNotFound(err) {
			t.Errorf("delete: %v", err)
		}
	})
	if err := c.Create(ctx, CreateOpts{Name: name, Image: "alpine", CPUs: 1, MemoryMiB: 256, OverlayGiB: 1, Net: true}); err != nil {
		t.Fatal(err)
	}
	for round := 1; round <= 2; round++ {
		if err := c.Start(ctx, name, false); err != nil {
			t.Fatalf("start %d: %v", round, err)
		}
		if round == 1 {
			if _, err := c.Exec(ctx, name, nil, "sh", "-c", "echo kept > /root/kept.txt"); err != nil {
				t.Fatal(err)
			}
		} else {
			out, err := c.Exec(ctx, name, nil, "cat", "/root/kept.txt")
			if err != nil || strings.TrimSpace(string(out)) != "kept" {
				t.Fatalf("after a restart the file reads %q, %v", out, err)
			}
		}
		if err := c.Stop(ctx, name); err != nil {
			t.Fatalf("stop %d: %v", round, err)
		}
		m, err := c.find(ctx, name)
		if err != nil || m == nil || m.State == "running" {
			t.Fatalf("after stop %d: %+v, %v", round, m, err)
		}
	}
}
