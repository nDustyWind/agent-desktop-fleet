//go:build integration

package smolvm

import (
	"context"
	"crypto/tls"
	"net/http"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
)

// TestRealAPIServer runs `smolvm serve` the way the adf daemon does and drives a small
// machine through it: mutual TLS, lifecycle, exec with stdin, a branch with labels, and the
// server dying under it.
//
//	ADF_SMOLVM=/path/to/smolvm go test -tags integration -run TestRealAPIServer ./internal/smolvm -v
func TestRealAPIServer(t *testing.T) {
	bin := os.Getenv("ADF_SMOLVM")
	if bin == "" {
		bin = "smolvm"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	srv := &Server{Bin: bin, Dir: t.TempDir(), Log: t.Logf}
	start := time.Now()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	t.Logf("server up in %s", time.Since(start).Round(time.Millisecond))

	// Without adf's client certificate the server refuses the connection.
	srv.API.mu.RLock()
	base := srv.API.base
	srv.API.mu.RUnlock()
	plain := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	if resp, err := plain.Get(base + "/api/v1/machines"); err == nil {
		resp.Body.Close()
		t.Fatalf("a client without a certificate got %s", resp.Status)
	}

	c := New(bin, runner.Exec{})
	c.API = srv.API
	c.Log = t.Logf
	src, kid := "adf-real-api-src", "adf-real-api-kid"
	for _, n := range []string{kid, src} {
		_ = c.Delete(ctx, n, true)
	}
	t.Cleanup(func() {
		for _, n := range []string{kid, src} {
			if err := c.Delete(context.Background(), n, true); err != nil && !IsNotFound(err) {
				t.Errorf("delete %s: %v", n, err)
			}
		}
	})
	if err := c.Create(ctx, CreateOpts{Name: src, Image: "alpine", CPUs: 1, MemoryMiB: 256, OverlayGiB: 1, Net: true,
		Labels: map[string]string{"adf.test": "src"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx, src, true); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Second) // as TestRealForkAndProfile: let the guest settle before it is used and branched
	t0 := time.Now()
	out, err := c.Exec(ctx, src, strings.NewReader("through the API\n"), "sh", "-c", "cat > /root/in.txt; cat /root/in.txt")
	if err != nil || string(out) != "through the API\n" {
		t.Fatalf("exec with stdin: %q, %v", out, err)
	}
	t.Logf("exec with stdin in %s", time.Since(t0).Round(time.Millisecond))
	if _, err := c.Exec(ctx, src, nil, "sh", "-c", "exit 4"); !strings.Contains(err.Error(), "code 4") {
		t.Fatalf("exit code: %v", err)
	}
	ms, err := c.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t0 = time.Now()
	if ms, err = c.List(ctx); err != nil { // labels are known now, so this one is the API's
		t.Fatal(err)
	}
	t.Logf("list in %s", time.Since(t0).Round(100*time.Microsecond))
	if m := findIn(ms, src); m == nil || m.State != "running" || m.Labels["adf.test"] != "src" || !m.Branchable {
		t.Fatalf("source: %+v", m)
	}

	t0 = time.Now()
	err = c.Branch(ctx, BranchOpts{From: src, Name: kid, FreezeSource: runtime.GOOS == "windows",
		Labels: map[string]string{"adf.name": "kid"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("branch in %s", time.Since(t0).Round(time.Millisecond))
	if out, err := c.Exec(ctx, kid, nil, "cat", "/root/in.txt"); err != nil || string(out) != "through the API\n" {
		t.Fatalf("the branch lost the file: %q, %v", out, err)
	}
	ms, _ = c.List(ctx)
	if m := findIn(ms, kid); m == nil || m.Labels["adf.name"] != "kid" || m.Labels["adf.test"] != "src" || m.ParentMachine != src {
		t.Fatalf("branch: %+v", m)
	}

	// The server dies: calls go to the CLI, machines keep running, and it comes back.
	srv.mu.Lock()
	_ = srv.cmd.Process.Kill()
	srv.mu.Unlock()
	if out, err := c.Exec(ctx, kid, nil, "echo", "still here"); err != nil || strings.TrimSpace(string(out)) != "still here" {
		t.Fatalf("exec while the server is down: %q, %v", out, err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for !c.API.Up() && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
	if !c.API.Up() {
		t.Fatal("the server did not come back")
	}
	if err := c.Stop(ctx, kid); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, kid, false); err != nil {
		t.Fatal(err)
	}
}

func findIn(ms []Machine, name string) *Machine {
	for i := range ms {
		if ms[i].Name == name {
			return &ms[i]
		}
	}
	return nil
}
