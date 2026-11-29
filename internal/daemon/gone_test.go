package daemon

import (
	"context"
	"net"
	"os"
	"testing"
	"time"
)

func fastProbes(t *testing.T) {
	t.Helper()
	oa, op := answerTimeout, goneProbes
	answerTimeout, goneProbes = 100*time.Millisecond, []time.Duration{0, 10 * time.Millisecond}
	t.Cleanup(func() { answerTimeout, goneProbes = oa, op })
}

// A daemon that is alive and accepts connections but is too busy to answer /info is not gone:
// starting a second daemon would only make it exit with ErrRunning.
func TestBusyDaemonIsNotGone(t *testing.T) {
	fastProbes(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close() // never answers
		}
	}()
	st := State{PID: os.Getpid(), APIURL: "http://" + ln.Addr().String(), Token: "t"}
	if gone(context.Background(), st) {
		t.Fatal("a live process whose port accepts connections was declared gone")
	}
}

func TestClosedPortIsGone(t *testing.T) {
	fastProbes(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	if !gone(context.Background(), State{PID: os.Getpid(), APIURL: "http://" + addr, Token: "t"}) {
		t.Fatal("a daemon whose port refuses connections must be gone")
	}
}

func TestDeadPidIsGoneAtOnce(t *testing.T) {
	fastProbes(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	// pid 0x7ffffff0 does not exist; even an open port does not keep a dead daemon alive
	if !gone(context.Background(), State{PID: 0x7ffffff0, APIURL: "http://" + ln.Addr().String(), Token: "t"}) {
		t.Fatal("a dead pid must be gone")
	}
}
