package agentclient

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
)

// probeScript prints the guest architecture and the installed agent's version, if any.
const probeScript = "uname -m; " + GuestPath + " version 2>/dev/null || true"

// installScript replaces the agent atomically, so a desktop never runs half a binary.
const installScript = "cat > " + GuestPath + ".new && chmod 755 " + GuestPath + ".new && mv -f " + GuestPath + ".new " + GuestPath

// Install puts the agent built for the guest's architecture into a machine, unless the
// installed one is already this version. binary returns the executable for a `uname -m`
// architecture, such as agentbin.Binary.
func Install(ctx context.Context, exec fleet.GuestExec, binary func(uname string) ([]byte, error)) error {
	out, err := exec(ctx, nil, "sh", "-c", probeScript)
	if err != nil {
		return fmt.Errorf("probe guest: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	arch := strings.TrimSpace(lines[0])
	if len(lines) > 1 && strings.TrimSpace(lines[len(lines)-1]) == agentproto.AgentVersion {
		return nil
	}
	bin, err := binary(arch)
	if err != nil {
		return err
	}
	if _, err := exec(ctx, bytes.NewReader(bin), "sh", "-c", installScript); err != nil {
		return fmt.Errorf("copy agent into guest: %w", err)
	}
	return nil
}
