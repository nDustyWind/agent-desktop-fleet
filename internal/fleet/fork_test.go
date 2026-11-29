package fleet

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet/fleettest"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

func forkManager(rt *fleettest.Fake, windows bool) *Manager {
	m := testManager(rt)
	m.Forkable, m.FreezeSource = true, windows
	if windows {
		rt.FrozenState = "frozen" // as smolvm 1.35 reports it on Windows
	}
	return m
}

func names(ds []Desktop) string {
	var out []string
	for _, d := range ds {
		out = append(out, d.Name+"="+d.Machine+":"+d.State)
	}
	return strings.Join(out, " ")
}

func TestForkKeepsTheSourceRunningWhereTheRuntimeCan(t *testing.T) {
	ctx := context.Background()
	rt := fleettest.New()
	warmTemplate(rt)
	m := forkManager(rt, false)
	if _, err := m.CreateDesktop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	var forked []string
	m.Forked = func(from, to string) { forked = append(forked, from+">"+to) }
	ds, err := m.Fork(ctx, "a", "b", "c")
	if err != nil {
		t.Fatal(err)
	}
	if names(ds) != "b=adf-b:running c=adf-c:running" || strings.Join(forked, ",") != "a>b,a>c" {
		t.Fatalf("forks %s, hook %v", names(ds), forked)
	}
	calls := strings.Join(rt.Calls(), "\n")
	if !strings.Contains(calls, "branch adf-a->adf-b adf.forkable=1,adf.name=b,adf.role=desktop branchable") || strings.Contains(calls, "adf-a->adf-b adf.forkable=1,adf.name=b,adf.role=desktop freeze") {
		t.Fatalf("calls:\n%s", calls)
	}
	all, _ := m.List(ctx)
	if names(all) != "a=adf-a:running b=adf-b:running c=adf-c:running" {
		t.Fatalf("list: %s", names(all))
	}
}

func TestForkOnWindowsContinuesTheSourceAndCollectsTheBase(t *testing.T) {
	ctx := context.Background()
	rt := fleettest.New()
	warmTemplate(rt)
	m := forkManager(rt, true)
	if _, err := m.CreateDesktop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	ds, err := m.Fork(ctx, "a", "b")
	if err != nil {
		t.Fatal(err)
	}
	if names(ds) != "b=adf-b:running" {
		t.Fatalf("fork: %s", names(ds))
	}
	all, _ := m.List(ctx)
	if names(all) != "a=adf-a-2:running b=adf-b:running" {
		t.Fatalf("after the fork: %s", names(all))
	}
	if base := rt.Machines["adf-a"]; base.State != "frozen" || base.Labels[LabelRole] != RoleBase {
		t.Fatalf("base: %+v", base)
	}
	if mc, _ := m.Machine(ctx, "a"); mc != "adf-a-2" {
		t.Fatalf("a runs in %q", mc)
	}
	if n := m.DesktopName(ctx, "adf-a-2"); n != "a" {
		t.Fatalf("name of adf-a-2: %q", n)
	}

	// A fork of the continuation chains bases.
	if _, err := m.Fork(ctx, "a", "c"); err != nil {
		t.Fatal(err)
	}
	all, _ = m.List(ctx)
	if names(all) != "a=adf-a-3:running b=adf-b:running c=adf-c:running" {
		t.Fatalf("second fork: %s", names(all))
	}

	// Bases go once nothing branches from them: adf-a-2 when a and c are gone, then adf-a
	// once b is gone too.
	for _, n := range []string{"a", "c"} {
		if err := m.Delete(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := rt.Machines["adf-a-2"]; ok {
		t.Fatal("adf-a-2 outlived its forks")
	}
	if _, ok := rt.Machines["adf-a"]; !ok {
		t.Fatal("adf-a went while b still branches from it")
	}
	if err := m.Delete(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if _, ok := rt.Machines["adf-a"]; ok {
		t.Fatal("adf-a outlived its last fork")
	}
	if _, ok := rt.Machines[TemplateName]; !ok {
		t.Fatal("the template was collected")
	}

	// A new desktop called a gets the plain machine name again.
	if d, err := m.CreateDesktop(ctx, "a"); err != nil || d.Machine != "adf-a" {
		t.Fatalf("recreate: %+v, %v", d, err)
	}
}

func TestForkRefusals(t *testing.T) {
	ctx := context.Background()
	rt := fleettest.New()
	warmTemplate(rt)
	m := forkManager(rt, true)
	m.Forkable = false
	if _, err := m.CreateDesktop(ctx, "old"); err != nil {
		t.Fatal(err)
	}
	m.Forkable = true
	if _, err := m.Fork(ctx, "old", "x"); !errors.Is(err, ErrNotForkable) {
		t.Fatalf("not forkable: %v", err)
	}
	if _, err := m.CreateDesktop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Fork(ctx, "a", "old"); !errors.Is(err, ErrExists) {
		t.Fatalf("existing name: %v", err)
	}
	if _, err := m.Fork(ctx, "nobody", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown source: %v", err)
	}
	if _, err := m.Fork(ctx, "a", "Bad"); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("bad name: %v", err)
	}
	rt.Machines["adf-a"].Labels[LabelAllowList] = "1"
	if _, err := m.Fork(ctx, "a", "x"); !errors.Is(err, ErrNotForkable) || !strings.Contains(err.Error(), "strict") {
		t.Fatalf("strict: %v", err)
	}
}

func TestProfiles(t *testing.T) {
	for _, windows := range []bool{false, true} {
		ctx := context.Background()
		rt := fleettest.New()
		warmTemplate(rt)
		m := forkManager(rt, windows)
		if _, err := m.CreateDesktop(ctx, "login"); err != nil {
			t.Fatal(err)
		}
		p, err := m.SaveProfile(ctx, "login", "shop")
		if err != nil {
			t.Fatal(err)
		}
		if p.Name != "shop" || p.From != "login" || p.Machine != "adf-login" || p.Saved.IsZero() {
			t.Fatalf("profile: %+v", p)
		}
		if _, err := m.SaveProfile(ctx, "login", "shop"); !errors.Is(err, ErrProfileExists) {
			t.Fatalf("again: %v", err)
		}
		all, _ := m.List(ctx)
		if names(all) != "login=adf-login-2:running" {
			t.Fatalf("windows=%v: the desktop did not continue: %s", windows, names(all))
		}
		d, err := m.Create(ctx, "w1", CreateOptions{Profile: "shop"})
		if err != nil {
			t.Fatal(err)
		}
		if d.Profile != "shop" {
			t.Fatalf("desktop: %+v", d)
		}
		if !strings.Contains(strings.Join(rt.Calls(), "\n"), "branch adf-login->adf-w1 adf.forkable=1,adf.name=w1,adf.role=desktop freeze branchable") {
			t.Fatalf("not branched from the profile:\n%s", strings.Join(rt.Calls(), "\n"))
		}
		all, _ = m.List(ctx)
		if names(all) != "login=adf-login-2:running w1=adf-w1:running" || all[1].Profile != "shop" {
			t.Fatalf("list: %+v", all)
		}
		ps, err := m.Profiles(ctx)
		if err != nil || len(ps) != 1 || ps[0].Desktops != 2 {
			t.Fatalf("profiles: %+v, %v", ps, err)
		}
		if _, err := m.Create(ctx, "w2", CreateOptions{Profile: "nope"}); !errors.Is(err, ErrProfileNotFound) {
			t.Fatalf("unknown profile: %v", err)
		}

		// Deleting the profile hides it; its machine goes with the last desktop on it.
		if err := m.DeleteProfile(ctx, "shop"); err != nil {
			t.Fatal(err)
		}
		if ps, _ := m.Profiles(ctx); len(ps) != 0 {
			t.Fatalf("still listed: %+v", ps)
		}
		if _, ok := rt.Machines["adf-login"]; !ok {
			t.Fatal("the profile machine went while desktops branch from it")
		}
		for _, n := range []string{"w1", "login"} {
			if err := m.Delete(ctx, n); err != nil {
				t.Fatal(err)
			}
		}
		if _, ok := rt.Machines["adf-login"]; ok {
			t.Fatal("the profile machine outlived its desktops")
		}
	}
}

func TestStartContinuesAHalfDoneFork(t *testing.T) {
	ctx := context.Background()
	rt := fleettest.New()
	warmTemplate(rt)
	m := forkManager(rt, true)
	if _, err := m.CreateDesktop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	rt.Machines["adf-a"].State = "frozen" // frozen by a fork whose continuation failed
	if err := m.Start(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	all, _ := m.List(ctx)
	if names(all) != "a=adf-a-2:running" {
		t.Fatalf("after start: %s", names(all))
	}
}

func TestStoppedForkableDesktopsBootAsBranchSources(t *testing.T) {
	ctx := context.Background()
	rt := fleettest.New()
	warmTemplate(rt)
	m := forkManager(rt, false)
	if _, err := m.CreateDesktop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateDesktop(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	rt.Machines["adf-s"].Labels[LabelAllowList] = "1"
	for _, n := range []string{"a", "s"} {
		if err := m.Stop(ctx, n); err != nil {
			t.Fatal(err)
		}
		if err := m.Start(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	calls := strings.Join(rt.Calls(), "\n")
	if !strings.Contains(calls, "start adf-a branchable=true") || !strings.Contains(calls, "start adf-s branchable=false") {
		t.Fatalf("calls:\n%s", calls)
	}
}

// After a fork on Windows the desktop continues as adf-a-2 and adf-a is the frozen base, so
// everything that reaches a desktop by its name must go to the continuation.
func TestDesktopActionsReachTheContinuationAfterAFork(t *testing.T) {
	ctx := context.Background()
	rt := fleettest.New()
	warmTemplate(rt)
	m := forkManager(rt, true)
	if _, err := m.CreateDesktop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Fork(ctx, "a", "b"); err != nil {
		t.Fatal(err)
	}
	rt.Machines["adf-a"].State = "frozen" // exec into a frozen base fails, as in smolvm
	before := len(rt.Calls())
	if _, err := m.Exec(ctx, "a", "echo", "hi"); err != nil {
		t.Fatalf("Exec on the forked source: %v", err)
	}
	_, _ = m.Memory(ctx, "a") // the fake returns no /proc/meminfo, only the call matters
	if err := m.Computer("a").Move(ctx, 10, 10); err != nil {
		t.Fatalf("Move on the forked source: %v", err)
	}
	var execs []string
	for _, c := range rt.Calls()[before:] {
		if strings.HasPrefix(c, "exec ") {
			execs = append(execs, c)
		}
	}
	if len(execs) == 0 {
		t.Fatal("no exec reached any machine")
	}
	for _, c := range execs {
		if !strings.HasPrefix(c, "exec adf-a-2 ") {
			t.Fatalf("an action on desktop a went to the wrong machine: %q (all: %v)", c, execs)
		}
	}
}

// A fork must never overlap a template restart: the restart stops the template, and a
// branch running at that moment would see it half booted.
func TestForkDoesNotOverlapTemplateRestart(t *testing.T) {
	ctx := context.Background()
	rt := fleettest.New()
	warmTemplate(rt)
	m := forkManager(rt, false)
	if _, err := m.CreateDesktop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	rt.BranchDelay = 10 * time.Millisecond
	rt.BranchErr = func(smolvm.BranchOpts) error {
		if rt.Machines[TemplateName].State != "running" {
			return errors.New("branched while the template was restarting")
		}
		return nil
	}
	errs := make(chan error, 6)
	for _, n := range []string{"b", "c", "d"} {
		go func() { _, err := m.Fork(ctx, "a", n); errs <- err }()
	}
	for i := 0; i < 3; i++ {
		go func() { errs <- m.restartTemplateAfter(ctx, m.currentTemplateGen()) }()
	}
	for i := 0; i < 6; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}
