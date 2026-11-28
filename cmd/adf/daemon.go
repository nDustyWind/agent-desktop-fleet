package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentclient"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/daemon"
)

func daemonCommand(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run or control the adf daemon, which owns every desktop on this computer",
		Long: "The adf daemon is the one process that manages desktops on this computer. Every other\n" +
			"adf command, each 'adf mcp' an agent starts, 'adf cua-server' and the web console talk to\n" +
			"it, and the first of them starts it in the background when it is not running.\n\n" +
			"It serves its API, MCP over HTTP (/mcp) and the console on " + daemon.DefaultAddr + ".\n" +
			"Its address and token are in daemon.json in adf's folder, readable only by you.",
	}
	var addr string
	run := &cobra.Command{
		Use:   "run",
		Short: "Run the daemon in the foreground",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := a.newManager(cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			idle, err := idleFromEnv()
			if err != nil {
				return err
			}
			cfg := daemon.Config{Manager: m, Version: version, Addr: addr, Token: os.Getenv("ADF_DAEMON_TOKEN"),
				IdlePause: idle, Log: cmd.ErrOrStderr()}
			if pool, ok := m.Agents.(*agentclient.Pool); ok {
				cfg.Pool = pool
			}
			cfg.Egress = a.eg
			if os.Getenv("ADF_SMOLVM_API") != "0" {
				cfg.Smolvm = a.rt
			}
			if exe, err := os.Executable(); err == nil {
				cfg.AdfPath = exe
			}
			err = daemon.Run(cmd.Context(), cfg)
			if errors.Is(err, daemon.ErrRunning) {
				return fmt.Errorf("%w; 'adf daemon status' shows it and 'adf daemon stop' stops it", err)
			}
			return err
		},
	}
	run.Flags().StringVar(&addr, "addr", envOr("ADF_DAEMON_ADDR", daemon.DefaultAddr), "address to serve on (env ADF_DAEMON_ADDR)")

	start := &cobra.Command{
		Use:   "start",
		Short: "Start the daemon in the background if it is not running",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := a.setup(); err != nil {
				return err
			}
			if a.client == nil {
				return errors.New("ADF_DAEMON=off is set, so there is no daemon to start")
			}
			info, err := a.client.Info(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "adf daemon %s running (pid %d) at %s\n", info.Version, info.PID, a.client.BaseURL)
			return nil
		},
	}

	status := &cobra.Command{
		Use:   "status",
		Short: "Show whether the daemon runs, where, and its guest agent connections",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := daemon.Dir()
			if err != nil {
				return err
			}
			c, info, err := daemon.Find(cmd.Context(), dir)
			if err != nil {
				fmt.Fprintln(cmd.OutOrStdout(), "adf daemon: not running (any adf command starts it)")
				return nil
			}
			out := cmd.OutOrStdout()
			started, _ := time.Parse(time.RFC3339, info.StartedAt)
			fmt.Fprintf(out, "adf daemon %s, pid %d, on %s, up %s\n", info.Version, info.PID, info.OS, time.Since(started).Round(time.Second))
			fmt.Fprintf(out, "API:     %s/v1\nMCP:     %s (Authorization: Bearer token from %s)\nConsole: %s\n",
				c.BaseURL, info.MCPURL, dir, info.ConsoleURL)
			if info.SmolvmAPI {
				fmt.Fprintln(out, "Runtime: smolvm HTTP API (mutual TLS, loopback)")
			} else {
				fmt.Fprintln(out, "Runtime: smolvm CLI (ADF_SMOLVM_API=0, or the API is not up; see smolvm-api/serve.log)")
			}
			if !info.AgentEmbedded {
				fmt.Fprintln(out, "Guest agent: not built into this adf, so desktops use the slower exec path")
			}
			agents, err := c.Agents(cmd.Context())
			if err == nil {
				var list []agentclient.Status
				_ = json.Unmarshal(agents, &list)
				for _, s := range list {
					state := "connected (" + s.Version + ", capture " + s.Capture + ")"
					if !s.Connected {
						state = "not connected: " + s.LastError
					}
					fmt.Fprintf(out, "  agent %s: %s\n", s.Machine, state)
				}
			}
			return nil
		},
	}

	stop := &cobra.Command{
		Use:   "stop",
		Short: "Stop the daemon; desktops keep running and the next adf command starts it again",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := daemon.Dir()
			if err != nil {
				return err
			}
			if err := daemon.Stop(cmd.Context(), dir); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "adf daemon stopped")
			return nil
		},
	}
	cmd.AddCommand(run, start, status, stop)
	return cmd
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
