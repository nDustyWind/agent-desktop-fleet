package agent

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
)

// authTimeout bounds how long a new TCP connection may take to authenticate.
const authTimeout = 10 * time.Second

// ServeListener serves the protocol on every connection l accepts, until ctx is done. Each
// connection must first send an auth frame with the token that token returns at that moment;
// it then gets the hello and is served like a stdio stream. Reading the token per connection
// lets a copied desktop, whose agent kept running through the copy, take a new token. This is the transport on hosts whose runtime cannot forward stdin to
// a long-lived exec (smolvm on Windows): adf publishes the port on the host's loopback.
func ServeListener(ctx context.Context, l net.Listener, token func() (string, error), o Options) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		<-ctx.Done()
		_ = l.Close()
	}()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer conn.Close()
			if err := authenticate(conn, token); err != nil {
				if o.Log != nil {
					fmt.Fprintf(o.Log, "adf-agent: refused %s: %v\n", conn.RemoteAddr(), err)
				}
				return
			}
			stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
			defer stop()
			if err := Serve(ctx, conn, conn, o); err != nil && o.Log != nil {
				fmt.Fprintf(o.Log, "adf-agent: connection %s: %v\n", conn.RemoteAddr(), err)
			}
		}()
	}
}

func authenticate(conn net.Conn, token func() (string, error)) error {
	_ = conn.SetReadDeadline(time.Now().Add(authTimeout))
	defer conn.SetReadDeadline(time.Time{})
	// The host sends nothing more until it has the hello, so this reader holds only the auth frame.
	h, _, err := agentproto.ReadFrame(bufio.NewReader(conn))
	if err != nil {
		return err
	}
	if h.Type != agentproto.TypeAuth {
		return fmt.Errorf("first frame is %q, not auth", h.Type)
	}
	var p agentproto.AuthParams
	if err := json.Unmarshal(h.Params, &p); err != nil {
		return err
	}
	want, err := token()
	if err != nil {
		return fmt.Errorf("read token: %w", err)
	}
	if want == "" {
		return errors.New("no token is set")
	}
	if subtle.ConstantTimeCompare([]byte(p.Token), []byte(want)) != 1 {
		return errors.New("wrong token")
	}
	return nil
}
