package agentclient

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/proc"
)

// GuestPath is where adf installs the agent inside desktops.
const GuestPath = "/usr/local/bin/adf-agent"

// SmolvmExecDialer starts the agent through a long-lived `smolvm machine exec -i` and speaks
// the protocol over that process's stdin and stdout. It needs nothing but exec from the
// runtime, so it works on every host smolvm supports, Windows included.
func SmolvmExecDialer(bin string) Dialer {
	return func(ctx context.Context, machine string) (io.ReadWriteCloser, error) {
		// The process must outlive the dial's context: it is the connection.
		cmd := exec.Command(bin, "machine", "exec", "--error-format", "json", "--name", machine, "-i", "--",
			GuestPath, "serve", "--stdio")
		proc.Quiet(cmd)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		stderr := &limitedBuffer{max: 4 << 10}
		cmd.Stderr = stderr
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("start %s: %w", bin, err)
		}
		exited := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(exited)
		}()
		var once sync.Once
		closeFn := func() error {
			once.Do(func() {
				_ = stdin.Close() // the agent exits when its stdin ends
				select {
				case <-exited:
				case <-time.After(2 * time.Second):
					_ = cmd.Process.Kill()
					<-exited
				}
			})
			return nil
		}
		return pipeConn{Reader: &diagReader{r: stdout, stderr: stderr, exited: exited}, Writer: stdin, close: closeFn}, nil
	}
}

// diagReader adds the exec's stderr to the error when the stream ends early, so a missing
// agent or a smolvm failure shows up in logs rather than as a bare EOF.
type diagReader struct {
	r      io.Reader
	stderr *limitedBuffer
	exited chan struct{}
}

func (d *diagReader) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	if err != nil {
		select {
		case <-d.exited:
		case <-time.After(500 * time.Millisecond):
		}
		if msg := strings.TrimSpace(d.stderr.String()); msg != "" {
			return n, fmt.Errorf("%w (agent stderr: %s)", err, lastLine(msg))
		}
	}
	return n, err
}

func lastLine(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}
