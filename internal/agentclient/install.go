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
const installScript = "cat > " + GuestPath + ".new && " + finishScript

// finishScript moves a copied binary into place and stops a listening agent of the old
// version, so the next connection starts the new one.
const finishScript = "chmod 755 " + GuestPath + ".new && mv -f " + GuestPath + ".new " + GuestPath +
	" && { pkill -f '[/]usr/local/bin/adf-agent serve --listen' 2>/dev/null; true; }" // [/] keeps pkill from matching this shell

// CopyFunc copies data to a path inside the desktop. smolvm's `machine cp` is one: on
// Windows it is the only way in, because exec there does not forward stdin.
type CopyFunc func(ctx context.Context, data []byte, guestPath string) error

// Install puts the agent built for the guest's architecture into a machine, unless the
// installed one is already this version. binary returns the executable for a `uname -m`
// architecture, such as agentbin.Binary. The binary goes in through exec's stdin.
func Install(ctx context.Context, exec fleet.GuestExec, binary func(uname string) ([]byte, error)) error {
	return InstallWith(ctx, exec, nil, binary)
}

// InstallWith is Install that copies the binary with copy when it is not nil.
func InstallWith(ctx context.Context, exec fleet.GuestExec, copy CopyFunc, binary func(uname string) ([]byte, error)) error {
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
	if copy != nil {
		if err := copy(ctx, bin, GuestPath+".new"); err != nil {
			return fmt.Errorf("copy agent into guest: %w", err)
		}
		if _, err := exec(ctx, nil, "sh", "-c", finishScript); err != nil {
			return fmt.Errorf("install agent in guest: %w", err)
		}
		return nil
	}
	if _, err := exec(ctx, bytes.NewReader(bin), "sh", "-c", installScript); err != nil {
		return fmt.Errorf("copy agent into guest: %w", err)
	}
	return nil
}
