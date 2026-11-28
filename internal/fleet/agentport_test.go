package fleet

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet/fleettest"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

func TestTemplateAndDesktopsPublishAgentPorts(t *testing.T) {
	rt := fleettest.New()
	m := testManager(rt)
	m.AgentPort = 7300
	if err := m.EnsureTemplate(ctx); err != nil {
		t.Fatal(err)
	}
	tp := rt.Machines[TemplateName].Labels[LabelAgentPort]
	if tp == "" || len(rt.Ports[TemplateName]) != 1 || rt.Ports[TemplateName][0] != tp+":7300" {
		t.Fatalf("template label %q, ports %q", tp, rt.Ports[TemplateName])
	}
	seen := map[string]bool{tp: true}
	for _, name := range []string{"a", "b"} {
		if _, err := m.CreateDesktop(ctx, name); err != nil {
			t.Fatal(err)
		}
		machine := DesktopPrefix + name
		p := rt.Machines[machine].Labels[LabelAgentPort]
		if p == "" || seen[p] {
			t.Fatalf("%s got port %q (already used: %v)", name, p, seen[p])
		}
		seen[p] = true
		if got := rt.Ports[machine]; len(got) != 1 || got[0] != p+":7300" {
			t.Fatalf("%s branched with ports %q, want %s:7300", name, got, p)
		}
		hp, err := m.AgentHostPort(ctx, machine)
		if err != nil || strconv.Itoa(hp) != p {
			t.Fatalf("AgentHostPort(%s) = %d, %v; want %s", machine, hp, err, p)
		}
	}
}

func TestWithoutAgentPortNothingIsPublished(t *testing.T) {
	rt := fleettest.New()
	warmTemplate(rt)
	m := testManager(rt)
	if _, err := m.CreateDesktop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if len(rt.Ports[DesktopPrefix+"a"]) != 0 || rt.Machines[DesktopPrefix+"a"].Labels[LabelAgentPort] != "" {
		t.Fatal("ports were published with AgentPort off")
	}
	if _, err := m.AgentHostPort(ctx, DesktopPrefix+"a"); !errors.Is(err, ErrNoAgentPort) {
		t.Fatalf("got %v, want ErrNoAgentPort", err)
	}
}

func TestOldTemplateIsRecreatedWhenNoDesktopUsesIt(t *testing.T) {
	rt := fleettest.New()
	warmTemplate(rt) // made before agent ports: no label
	m := testManager(rt)
	m.AgentPort = 7300
	if err := m.EnsureTemplate(ctx); err != nil {
		t.Fatal(err)
	}
	if rt.Machines[TemplateName].Labels[LabelAgentPort] == "" {
		t.Fatal("the template was not recreated with an agent port")
	}
	if !strings.Contains(strings.Join(rt.Calls(), "\n"), "delete "+TemplateName) {
		t.Fatalf("calls: %q", rt.Calls())
	}
}

func TestOldTemplateIsKeptWhileDesktopsUseIt(t *testing.T) {
	rt := fleettest.New()
	warmTemplate(rt)
	rt.Machines[DesktopPrefix+"old"] = &smolvm.Machine{Name: DesktopPrefix + "old", State: "running",
		Labels: map[string]string{LabelRole: RoleDesktop}, ParentMachine: TemplateName}
	m := testManager(rt)
	m.AgentPort = 7300
	if err := m.EnsureTemplate(ctx); err != nil {
		t.Fatal(err)
	}
	if rt.Machines[TemplateName] == nil || rt.Machines[TemplateName].Labels[LabelAgentPort] != "" {
		t.Fatal("the template was replaced while a desktop depends on it")
	}
	if _, err := m.CreateDesktop(ctx, "new"); err != nil {
		t.Fatal(err)
	}
	if len(rt.Ports[DesktopPrefix+"new"]) != 0 {
		t.Fatal("a branch of a template without ports cannot publish one")
	}
}
