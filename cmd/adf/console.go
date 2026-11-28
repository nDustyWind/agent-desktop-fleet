package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/spf13/cobra"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/console"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/httpauth"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/proc"
)

func consoleCommand(a *app) *cobra.Command {
	var addr string
	var noOpen bool
	var demoMode, demoEmpty bool
	var webDir string
	cmd := &cobra.Command{
		Use:   "console",
		Short: "Open the web console: every desktop live, takeover and agent activity",
		Long: "Open the web console. The adf daemon serves it; this prints its link, which carries a\n" +
			"one-time token, and opens it in your browser. With ADF_DAEMON=off this command serves\n" +
			"the console itself on --addr until you press Ctrl+C.\n\n" +
			"To work on the console without VMs:\n\n" +
			"  adf console --demo --web internal/console/web   # from a clone of adf; reload to see edits",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if webDir != "" {
				if fi, err := os.Stat(webDir); err != nil || !fi.IsDir() {
					return fmt.Errorf("--web %s: not a folder", webDir)
				}
			}
			if demoMode {
				return serveDemoConsole(cmd, addr, webDir, noOpen, demoEmpty)
			}
			if err := a.setup(); err != nil {
				return err
			}
			if a.client != nil {
				if webDir != "" {
					return errors.New("--web works with --demo, or with ADF_DAEMON=off; the daemon serves its built-in page")
				}
				info, err := a.client.Info(cmd.Context())
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "adf console: %s\n", info.ConsoleURL)
				if !noOpen {
					openBrowser(info.ConsoleURL)
				}
				return nil
			}
			return serveLocalConsole(cmd, a, addr, webDir, noOpen)
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:7300", "address to serve the console on (with --demo or ADF_DAEMON=off)")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "do not open a browser")
	cmd.Flags().BoolVar(&demoMode, "demo", false, "serve the console on pretend desktops, without VMs, to work on the console")
	cmd.Flags().BoolVar(&demoEmpty, "empty", false, "with --demo, start with no desktops")
	cmd.Flags().StringVar(&webDir, "web", "", "serve the page from this folder (such as internal/console/web) instead of the built-in copy; with --demo or ADF_DAEMON=off")
	return cmd
}

// serveLocalConsole serves the console from this process, for ADF_DAEMON=off.
func serveLocalConsole(cmd *cobra.Command, a *app, addr, webDir string, noOpen bool) error {
	token, err := httpauth.NewToken()
	if err != nil {
		return err
	}
	idle, err := idleFromEnv()
	if err != nil {
		return err
	}
	opts := console.Options{Token: token, IdlePause: idle, WebDir: webDir}
	if exe, err := os.Executable(); err == nil {
		opts.AdfPath = exe
	}
	if log := activityLog(); log != nil {
		opts.ActivityPath = log.Path
		opts.Recorder = log
	}
	srv := console.New(a.fleet, opts)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w (pass --addr to use another port)", addr, err)
	}
	url := fmt.Sprintf("http://%s/?t=%s", ln.Addr(), token)
	fmt.Fprintf(cmd.OutOrStdout(), "adf console: %s\nPress Ctrl+C to stop.\n", url)
	if host, _, _ := net.SplitHostPort(ln.Addr().String()); !net.ParseIP(host).IsLoopback() {
		fmt.Fprintln(cmd.ErrOrStderr(), "warning: the console is reachable from other machines; anyone with the link controls your desktops")
	}
	if !noOpen {
		openBrowser(url)
	}

	ctx := cmd.Context()
	go srv.RunCollector(ctx)
	go runIdlePauser(ctx, a.local, opts.ActivityPath, idle)
	httpSrv := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()
	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// openBrowser opens url in the default browser; failures are ignored because the URL is printed.
func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		// FileProtocolHandler opens the URL as given; "cmd /c start" would mangle the "&" and
		// "?" in it.
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
		proc.Quiet(cmd)
	case "darwin":
		cmd = exec.Command("open", url)
	case "linux":
		cmd = exec.Command("xdg-open", url)
	default:
		return
	}
	_ = cmd.Start()
}
