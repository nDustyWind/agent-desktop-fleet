package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/activity"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/console"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/console/demo"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/httpauth"
)

// serveDemoConsole serves the console on a demo fleet: no smolvm, no daemon and no VMs, for
// working on the console itself.
func serveDemoConsole(cmd *cobra.Command, addr, webDir string, noOpen, empty bool) error {
	token, err := httpauth.NewToken()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "adf-console-demo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	log := &activity.Log{Path: filepath.Join(dir, "activity.jsonl")}

	f := demo.New(demo.Options{Delay: 800 * time.Millisecond})
	if !empty {
		f.Seed(demo.Sample)
	}
	opts := console.Options{Token: token, ActivityPath: log.Path, Recorder: log, IdlePause: 10 * time.Minute,
		AdfPath: "adf", WebDir: webDir}
	srv := console.New(f, opts)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w (pass --addr to use another port)", addr, err)
	}
	url := fmt.Sprintf("http://%s/?t=%s", ln.Addr(), token)
	page := "the page built into adf"
	if webDir != "" {
		page = webDir + " (reload to see changes)"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "adf console demo: %s\nServing %s with pretend desktops. Press Ctrl+C to stop.\n", url, page)
	if !noOpen {
		openBrowser(url)
	}
	ctx := cmd.Context()
	go srv.RunCollector(ctx)
	go f.RunAgents(ctx, log, 0)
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
