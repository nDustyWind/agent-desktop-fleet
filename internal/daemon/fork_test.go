package daemon

import (
	"context"
	"errors"
	"testing"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
)

func TestForksAndProfilesThroughTheDaemon(t *testing.T) {
	rt := newRuntime()
	m := testManager(rt)
	m.Forkable, m.FreezeSource = true, true
	rt.FrozenState = "frozen"
	gw := &egress.Gateway{}
	m.Forked = func(from, to string) { // as NewEgress wires it
		if r, ok := gw.Rules(from); ok {
			_, _ = gw.Set(to, r)
		}
	}
	c := startDaemonWith(t, Config{Manager: m})
	ctx := context.Background()
	if _, err := c.CreateDesktop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := gw.Set("a", egress.Rules{Deny: []string{"example.com"}}); err != nil {
		t.Fatal(err)
	}
	ds, err := c.Fork(ctx, "a", "b", "c")
	if err != nil || len(ds) != 2 || ds[0].Name != "b" || ds[1].Name != "c" {
		t.Fatalf("fork: %+v, %v", ds, err)
	}
	if r, ok := gw.Rules("c"); !ok || len(r.Deny) != 1 {
		t.Fatalf("the fork did not get its source's egress rules: %+v", r)
	}
	if _, err := c.Fork(ctx, "a", "b"); !errors.Is(err, fleet.ErrExists) {
		t.Fatalf("fork onto an existing name: %v", err)
	}
	p, err := c.SaveProfile(ctx, "b", "shop")
	if err != nil || p.Name != "shop" || p.From != "b" {
		t.Fatalf("save: %+v, %v", p, err)
	}
	if _, err := c.SaveProfile(ctx, "b", "shop"); !errors.Is(err, fleet.ErrProfileExists) {
		t.Fatalf("save again: %v", err)
	}
	d, err := c.Create(ctx, "w", fleet.CreateOptions{Profile: "shop"})
	if err != nil || d.Profile != "shop" {
		t.Fatalf("create from profile: %+v, %v", d, err)
	}
	ps, err := c.Profiles(ctx)
	if err != nil || len(ps) != 1 || ps[0].Desktops != 2 {
		t.Fatalf("profiles: %+v, %v", ps, err)
	}
	if _, err := c.Create(ctx, "x", fleet.CreateOptions{Profile: "nope"}); !errors.Is(err, fleet.ErrProfileNotFound) {
		t.Fatalf("unknown profile: %v", err)
	}
	if err := c.DeleteProfile(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	rt.Machines["adf-w"].Labels[fleet.LabelAllowList] = "1"
	if _, err := c.Fork(ctx, "w", "y"); !errors.Is(err, fleet.ErrNotForkable) {
		t.Fatalf("strict desktop: %v", err)
	}
	list, err := c.List(ctx)
	if err != nil || len(list) != 4 {
		t.Fatalf("list: %+v, %v", list, err)
	}
}
