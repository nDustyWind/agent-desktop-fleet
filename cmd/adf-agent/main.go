// Command adf-agent runs inside each adf desktop and serves the host over stdin and stdout.
//
//	adf-agent serve --stdio [--display :1]
//	adf-agent version
//
// It is started by adf through a runtime exec and lives as long as that connection. Nothing
// but protocol frames may be written to stdout; diagnostics go to stderr.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agent"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: adf-agent serve --stdio [--display :1] | adf-agent version")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version", "--version":
		fmt.Println(agentproto.AgentVersion)
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ExitOnError)
		stdio := fs.Bool("stdio", false, "serve on stdin and stdout")
		display := fs.String("display", ":1", "X display of the desktop")
		_ = fs.Parse(os.Args[2:])
		if !*stdio {
			fmt.Fprintln(os.Stderr, "adf-agent: only --stdio is supported")
			os.Exit(2)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := agent.Serve(ctx, os.Stdin, os.Stdout, agent.Options{Display: *display, Log: os.Stderr}); err != nil {
			fmt.Fprintln(os.Stderr, "adf-agent:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "adf-agent: unknown command %q\n", os.Args[1])
		os.Exit(2)
	}
}
