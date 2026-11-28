package fleet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

// ErrNoAgentPort means a machine publishes no agent port (see Manager.AgentPort).
var ErrNoAgentPort = errors.New("no agent port")

// AgentHostPort returns the host port that reaches machine's listening guest agent.
func (m *Manager) AgentHostPort(ctx context.Context, machine string) (int, error) {
	mc, err := m.find(ctx, machine)
	if err != nil {
		return 0, err
	}
	if mc == nil {
		return 0, fmt.Errorf("%w: %s", ErrNotFound, machine)
	}
	p, err := strconv.Atoi(mc.Labels[LabelAgentPort])
	if err != nil || p <= 0 {
		return 0, fmt.Errorf("%w: %s", ErrNoAgentPort, machine)
	}
	return p, nil
}

// agentPortOpts returns the port mapping and label for a new machine, choosing a free host
// port that no other machine has claimed. It returns nothing when AgentPort is off.
func (m *Manager) agentPortOpts(ctx context.Context) ([]string, map[string]string, error) {
	if m.AgentPort == 0 {
		return nil, nil, nil
	}
	ms, err := m.machines(ctx)
	if err != nil {
		return nil, nil, err
	}
	taken := map[int]bool{}
	for _, mc := range ms {
		if p, err := strconv.Atoi(mc.Labels[LabelAgentPort]); err == nil {
			taken[p] = true
		}
	}
	for range 20 {
		p, err := freePort()
		if err != nil {
			return nil, nil, err
		}
		if !taken[p] {
			return []string{fmt.Sprintf("%d:%d", p, m.AgentPort)}, map[string]string{LabelAgentPort: strconv.Itoa(p)}, nil
		}
	}
	return nil, nil, errors.New("no free host port for the guest agent")
}

// freePort asks the OS for a free loopback port. Another program could take it before
// smolvm binds it; the branch then fails and can be retried.
var freePort = func() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// templatePublishesAgent reports whether t can be branched into desktops with agent ports.
func (m *Manager) templatePublishesAgent(t *smolvm.Machine) bool {
	return m.AgentPort == 0 || t.Labels[LabelAgentPort] != ""
}

// replaceOldTemplate deals with a template made before agent ports: smolvm sets ports only
// when a machine is created. Without desktops it is deleted, so it is made again with the
// port; with desktops it is kept, and new desktops reach their agent the old way.
func (m *Manager) replaceOldTemplate(ctx context.Context, t *smolvm.Machine) (*smolvm.Machine, error) {
	ms, err := m.machines(ctx)
	if err != nil {
		return nil, err
	}
	for _, mc := range ms {
		if mc.Labels[LabelRole] == RoleDesktop {
			m.logf(ctx, "the template predates guest agent ports; delete every desktop and run adf init again to recreate it (desktops work meanwhile, but slower)")
			return t, nil
		}
	}
	m.logf(ctx, "recreating the template so desktops can publish their guest agent port")
	err = m.RT.Delete(ctx, TemplateName, true)
	m.changed(TemplateName)
	if err != nil && !smolvm.IsNotFound(err) {
		return nil, fmt.Errorf("delete old template: %w", err)
	}
	return nil, nil
}

func merge(a, b map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}
