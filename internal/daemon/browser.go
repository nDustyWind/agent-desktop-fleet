package daemon

import (
	"context"
	"fmt"
	"io"
	"net"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentclient"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/browser"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
)

// NewBrowser returns a browser manager whose DevTools connections go through each
// desktop's guest agent, and which starts Chromium with the desktop's exec. With eg set,
// Chromium in a desktop with egress rules uses its local proxy, and contexts with proxies
// of their own route through the host.
func NewBrowser(m *fleet.Manager, pool *agentclient.Pool, eg *Egress, log io.Writer) *browser.Manager {
	o := browser.Options{
		Dial: func(ctx context.Context, desktop, address string) (net.Conn, error) {
			machine, err := m.Machine(ctx, desktop)
			if err != nil {
				return nil, err
			}
			return pool.Tunnel(ctx, machine, address)
		},
		Exec: func(ctx context.Context, desktop string, stdin io.Reader, argv ...string) ([]byte, error) {
			return m.ExecStdin(ctx, desktop, stdin, argv...)
		},
		Log: func(format string, args ...any) {
			if log != nil {
				fmt.Fprintf(log, format+"\n", args...)
			}
		},
	}
	if eg != nil {
		o.Flags = eg.BrowserFlags
		o.ContextProxy = eg.ContextProxy
	}
	b := browser.New(o)
	if eg != nil {
		eg.UseBrowser(b)
	}
	return b
}
