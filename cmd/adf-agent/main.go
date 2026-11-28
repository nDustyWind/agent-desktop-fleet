// Command adf-agent runs inside each adf desktop and serves the host over stdin and stdout.
//
//	adf-agent serve --stdio [--display :1]
//	adf-agent serve --listen 0.0.0.0:7300 --token-file /run/adf-agent.token [--display :1]
//	adf-agent version
//
// With --stdio it is started by adf through a runtime exec and lives as long as that
// connection; nothing but protocol frames may be written to stdout, and diagnostics go to
// stderr. With --listen it serves TCP connections that present the token, for runtimes that
// cannot forward stdin to a long-lived exec (smolvm on Windows). A second copy that finds
// the port taken exits at once, so starting it again is harmless.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strings"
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
		listen := fs.String("listen", "", "serve TCP connections on this address instead")
		tokenFile := fs.String("token-file", "", "file holding the token TCP connections must present")
		display := fs.String("display", ":1", "X display of the desktop")
		_ = fs.Parse(os.Args[2:])
		if *stdio == (*listen != "") {
			fmt.Fprintln(os.Stderr, "adf-agent: give either --stdio or --listen")
			os.Exit(2)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if *listen != "" {
			os.Exit(serveTCP(ctx, *listen, *tokenFile, *display))
		}
		if err := agent.Serve(ctx, os.Stdin, os.Stdout, agent.Options{Display: *display, Log: os.Stderr}); err != nil {
			fmt.Fprintln(os.Stderr, "adf-agent:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "adf-agent: unknown command %q\n", os.Args[1])
		os.Exit(2)
	}
}

func serveTCP(ctx context.Context, addr, tokenFile, display string) int {
	if tokenFile == "" {
		fmt.Fprintln(os.Stderr, "adf-agent: --listen needs --token-file")
		return 2
	}
	token := func() (string, error) {
		raw, err := os.ReadFile(tokenFile)
		return strings.TrimSpace(string(raw)), err
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return 0 // another copy is already serving
		}
		fmt.Fprintln(os.Stderr, "adf-agent:", err)
		return 1
	}
	// One local proxy for the process, so it keeps running when adf reconnects.
	hub := &agent.EgressHub{Log: os.Stderr}
	defer hub.Close()
	if err := agent.ServeListener(ctx, l, token, agent.Options{Display: display, Log: os.Stderr, Egress: hub}); err != nil {
		fmt.Fprintln(os.Stderr, "adf-agent:", err)
		return 1
	}
	return 0
}
