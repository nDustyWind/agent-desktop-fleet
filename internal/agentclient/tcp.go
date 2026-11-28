package agentclient

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
)

// TokenPath is where a listening agent reads its token inside the desktop.
const TokenPath = "/run/adf-agent.token"

// ErrNoPort means a machine publishes no agent port, so it cannot be reached over TCP.
var ErrNoPort = errors.New("the desktop publishes no agent port")

// TCPAgent describes how to reach agents that listen on a TCP port inside each desktop,
// published on the host's loopback. This is the transport on Windows, where smolvm does not
// forward stdin to a long-lived exec.
type TCPAgent struct {
	// Port returns the host port that reaches machine's agent port, or ErrNoPort.
	Port func(ctx context.Context, machine string) (int, error)
	// Secret derives each desktop's token, so no token has to be stored. Keep it private.
	Secret []byte
	// Exec runs a command in machine and waits; Detach starts one and returns.
	Exec   func(ctx context.Context, machine string, argv ...string) error
	Detach func(ctx context.Context, machine string, argv ...string) error
	// StartTimeout bounds how long a freshly started agent may take to answer; 0 is 15 s.
	StartTimeout time.Duration
}

// Token returns the token machine's agent requires.
func (t *TCPAgent) Token(machine string) string {
	mac := hmac.New(sha256.New, t.Secret)
	mac.Write([]byte("adf-agent:" + machine))
	return hex.EncodeToString(mac.Sum(nil))
}

// Dialer returns a Dialer that connects to the agent's port, and starts the agent in the
// desktop first when nothing answers there.
func (t *TCPAgent) Dialer() Dialer {
	return func(ctx context.Context, machine string) (io.ReadWriteCloser, error) {
		port, err := t.Port(ctx, machine)
		if err != nil {
			return nil, err
		}
		token := t.Token(machine)
		if c, err := dialAgent(ctx, port, token, 3*time.Second); err == nil {
			return c, nil
		}
		if err := t.start(ctx, machine, token); err != nil {
			return nil, err
		}
		timeout := t.StartTimeout
		if timeout <= 0 {
			timeout = 15 * time.Second
		}
		deadline := time.Now().Add(timeout)
		var last error
		for time.Now().Before(deadline) {
			c, err := dialAgent(ctx, port, token, 2*time.Second)
			if err == nil {
				return c, nil
			}
			last = err
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(300 * time.Millisecond):
			}
		}
		return nil, fmt.Errorf("agent did not answer on port %d after starting: %v", port, last)
	}
}

// start writes the token into the desktop and starts the agent there in the background. A
// copy that is already running keeps the port, and the new one exits at once; the running
// one reads the token for each connection, so it takes the new token too.
func (t *TCPAgent) start(ctx context.Context, machine, token string) error {
	// The token is hex, so it is safe in a shell word; $0 keeps it out of the script text.
	write := "umask 077 && printf %s \"$0\" > " + TokenPath + ".new && mv -f " + TokenPath + ".new " + TokenPath
	if err := t.Exec(ctx, machine, "sh", "-c", write, token); err != nil {
		return fmt.Errorf("write agent token: %w", err)
	}
	argv := []string{GuestPath, "serve", "--listen", "0.0.0.0:" + strconv.Itoa(agentproto.GuestPort),
		"--token-file", TokenPath}
	if err := t.Detach(ctx, machine, argv...); err != nil {
		return fmt.Errorf("start agent: %w", err)
	}
	return nil
}

// dialAgent connects, authenticates and waits for the first bytes of the hello: smolvm
// accepts on the host port even when nothing listens in the guest, so a connection alone
// proves nothing.
func dialAgent(ctx context.Context, port int, token string, wait time.Duration) (io.ReadWriteCloser, error) {
	d := net.Dialer{Timeout: wait}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	p, _ := json.Marshal(agentproto.AuthParams{Token: token})
	_ = conn.SetDeadline(time.Now().Add(wait))
	if err := agentproto.WriteFrame(conn, agentproto.Header{Type: agentproto.TypeAuth, Params: p}, nil); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReaderSize(conn, 256<<10)
	if _, err := br.Peek(2); err != nil {
		conn.Close()
		return nil, fmt.Errorf("no answer from the agent: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})
	return pipeConn{Reader: br, Writer: conn, close: conn.Close}, nil
}

// LoadSecret returns the secret stored at path, creating it (readable only by this user)
// the first time.
func LoadSecret(path string) ([]byte, error) {
	if b, err := os.ReadFile(path); err == nil {
		if s, err := hex.DecodeString(strings.TrimSpace(string(b))); err == nil && len(s) >= 16 {
			return s, nil
		}
	}
	s := make([]byte, 32)
	if _, err := rand.Read(s); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(hex.EncodeToString(s)+"\n"), 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, err
	}
	return LoadSecret(path) // a racing process may have won; everyone uses the file
}

// EitherDialer uses tcp for machines that publish an agent port and other for the rest.
func EitherDialer(t *TCPAgent, other Dialer) Dialer {
	tcp := t.Dialer()
	return func(ctx context.Context, machine string) (io.ReadWriteCloser, error) {
		if _, err := t.Port(ctx, machine); err == nil {
			return tcp(ctx, machine)
		}
		if other == nil {
			return nil, ErrNoPort
		}
		return other(ctx, machine)
	}
}
