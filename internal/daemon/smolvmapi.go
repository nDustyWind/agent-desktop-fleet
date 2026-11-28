package daemon

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

// startSmolvmAPI runs `smolvm serve` for the daemon's runtime client and returns the
// function that stops it. When the server cannot start, the client keeps using the CLI.
func startSmolvmAPI(ctx context.Context, cfg Config) func() {
	logf := func(format string, args ...any) {
		if cfg.Log != nil {
			fmt.Fprintf(cfg.Log, format+"\n", args...)
		}
	}
	srv := &smolvm.Server{Bin: cfg.Smolvm.Bin, Dir: filepath.Join(cfg.Dir, "smolvm-api"), Log: logf}
	if err := srv.Start(ctx); err != nil {
		logf("smolvm API unavailable, using the CLI: %v", err)
		return func() {}
	}
	cfg.Smolvm.API = srv.API
	return func() { _ = srv.Close() } // the API goes down, and the client goes back to the CLI
}
