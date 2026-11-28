//go:build integration

package fleet

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

// TestRealForkAndProfile forks a small real machine, saves it as a profile, starts a desktop
// from the profile, and deletes everything, checking that fork bases go with their last
// child. It uses alpine rather than the desktop image, so it runs on small PCs.
//
//	ADF_SMOLVM=/path/to/smolvm go test -tags integration -run TestRealFork ./internal/fleet -v
//
// ADF_TEST_SMOLVM_API=1 runs it through smolvm's HTTP API instead of the CLI.
func TestRealForkAndProfile(t *testing.T) {
	bin := os.Getenv("ADF_SMOLVM")
	if bin == "" {
		bin = "smolvm"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	rt := smolvm.New(bin, runner.Exec{})
	if os.Getenv("ADF_TEST_SMOLVM_API") == "1" { // through `smolvm serve`, as the daemon does
		srv := &smolvm.Server{Bin: bin, Dir: t.TempDir(), Log: t.Logf}
		if err := srv.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = srv.Close() })
		rt.API = srv.API
	}
	m := NewManager(rt, nil)
	m.Forkable, m.FreezeSource = true, runtime.GOOS == "windows"
	m.Log = testLog{t}
	m.Limits = Limits{} // no memory checks: the machines are tiny
	cleanup := func() {
		ms, _ := rt.List(context.Background())
		for _, mc := range ms {
			if strings.HasPrefix(mc.Name, "adf-itf") {
				_ = rt.Delete(context.Background(), mc.Name, true)
			}
		}
	}
	cleanup()
	t.Cleanup(cleanup)

	// A desktop as adf makes it, but from alpine, with a process whose memory we can check.
	if err := rt.Create(ctx, smolvm.CreateOpts{Name: "adf-itfa", Image: "alpine", CPUs: 1, MemoryMiB: 256, OverlayGiB: 1, Net: true,
		Labels: m.desktopLabels("itfa")}); err != nil {
		t.Fatal(err)
	}
	if err := rt.Start(ctx, "adf-itfa", true); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Second)
	if err := rt.ExecDetached(ctx, "adf-itfa", "sh", "-c", "i=0; while :; do i=$((i+1)); echo $i > /root/counter; sleep 1; done"); err != nil {
		t.Fatal(err)
	}
	mustExec(t, rt, "adf-itfa", "echo original > /root/mark; sleep 2")

	start := time.Now()
	ds, err := m.Fork(ctx, "itfa", "itfb")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("fork: %s", time.Since(start).Round(time.Millisecond))
	a, _ := m.Machine(ctx, "itfa")
	for _, mc := range []string{a, ds[0].Machine} {
		before := mustExec(t, rt, mc, "cat /root/mark /root/counter")
		time.Sleep(2 * time.Second)
		after := mustExec(t, rt, mc, "cat /root/counter")
		if !strings.HasPrefix(before, "original") || strings.Fields(before)[1] == after {
			t.Fatalf("%s did not keep the files and running process: %q then %q", mc, before, after)
		}
	}
	mustExec(t, rt, ds[0].Machine, "echo fork > /root/mark")
	if got := mustExec(t, rt, a, "cat /root/mark"); got != "original" {
		t.Fatalf("the fork's change reached the source: %q", got)
	}

	start = time.Now()
	if _, err := m.SaveProfile(ctx, "itfb", "itfp"); err != nil {
		t.Fatal(err)
	}
	t.Logf("save profile: %s", time.Since(start).Round(time.Millisecond))
	start = time.Now()
	d, err := m.Create(ctx, "itfc", CreateOptions{Profile: "itfp"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("create from profile: %s", time.Since(start).Round(time.Millisecond))
	if got := mustExec(t, rt, d.Machine, "cat /root/mark"); got != "fork" {
		t.Fatalf("the desktop from the profile has %q", got)
	}
	ps, err := m.Profiles(ctx)
	if err != nil || len(ps) != 1 || ps[0].Desktops != 2 {
		t.Fatalf("profiles: %+v, %v (parent_machine not reported?)", ps, err)
	}

	if err := m.DeleteProfile(ctx, "itfp"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"itfa", "itfb", "itfc"} {
		if err := m.Delete(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	m.invalidate()
	ms, _ := rt.List(ctx)
	for _, mc := range ms {
		if strings.HasPrefix(mc.Name, "adf-itf") {
			t.Errorf("left behind: %s (%s, role %s)", mc.Name, mc.State, mc.Labels[LabelRole])
		}
	}
}

func mustExec(t *testing.T, rt *smolvm.Client, machine, script string) string {
	t.Helper()
	out, err := rt.Exec(context.Background(), machine, nil, "sh", "-c", script)
	if err != nil {
		t.Fatalf("%s: %s: %v", machine, script, err)
	}
	return strings.Join(strings.Fields(string(out)), " ")
}

type testLog struct{ t *testing.T }

func (l testLog) Write(p []byte) (int, error) {
	l.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}
