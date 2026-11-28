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
// desktop's guest agent, and which starts Chromium with the desktop's exec.
func NewBrowser(m *fleet.Manager, pool *agentclient.Pool, log io.Writer) *browser.Manager {
	return browser.New(browser.Options{
		Dial: func(ctx context.Context, desktop, address string) (net.Conn, error) {
			return pool.Tunnel(ctx, fleet.DesktopPrefix+desktop, address)
		},
		Exec: func(ctx context.Context, desktop string, stdin io.Reader, argv ...string) ([]byte, error) {
			return m.ExecStdin(ctx, desktop, stdin, argv...)
		},
		Log: func(format string, args ...any) {
			if log != nil {
				fmt.Fprintf(log, format+"\n", args...)
			}
		},
	})
}
