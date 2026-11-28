package smolvm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/proc"
)

// Server runs `smolvm serve` for one adf daemon and keeps API pointed at it.
//
// The server listens on a free loopback port and takes only clients that present the
// certificate adf made for it (mutual TLS, a fresh key pair every start). smolvm's API has no
// other authentication, and on Windows it cannot listen on a Unix socket, so without mutual
// TLS any web page could reach it through DNS rebinding, and any local user could drive it.
//
// Machines keep running when the server stops: they are separate processes. If the server
// exits, API goes down (calls go to the CLI) and Server starts it again.
type Server struct {
	Bin string
	// Dir holds the certificates and the server's log. It should be private to the user.
	Dir string
	// Log, if set, reports starts and restarts.
	Log func(format string, args ...any)
	// ReadyTimeout bounds each start. Zero means 30 s.
	ReadyTimeout time.Duration

	API *API

	mu     sync.Mutex
	cmd    *exec.Cmd
	done   chan struct{} // closed when cmd exits
	closed bool
	stop   chan struct{}
}

// clientCN is the name in adf's client certificate, which the server requires.
const clientCN = "adf"

// Start starts the server and waits until it answers, then keeps it running until Close.
func (s *Server) Start(ctx context.Context) error {
	if s.API == nil {
		s.API = &API{}
	}
	s.stop = make(chan struct{})
	if err := s.startOnce(ctx); err != nil {
		return err
	}
	go s.supervise()
	return nil
}

func (s *Server) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log(format, args...)
	}
}

func (s *Server) startOnce(ctx context.Context) error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	hc, err := writePKI(s.Dir)
	if err != nil {
		return fmt.Errorf("smolvm API certificates: %w", err)
	}
	// The API port, the port after it (smolvm's local status door) and a port for smolvm's
	// guest rollout routes, which it binds whatever --listen says.
	port, rollout, err := freePorts()
	if err != nil {
		return err
	}
	logf, err := os.Create(filepath.Join(s.Dir, "serve.log"))
	if err != nil {
		return err
	}
	cmd := exec.Command(s.Bin, "serve", "start", "--listen", "127.0.0.1:"+strconv.Itoa(port),
		"--mtls-client-cn", clientCN, "--guest-rollout-port", strconv.Itoa(rollout),
		"--cors-origin", "https://adf.invalid", "--error-format", "json")
	cmd.Env = append(os.Environ(),
		"SMOLVM_SERVE_TLS_CERT="+filepath.Join(s.Dir, "server.pem"),
		"SMOLVM_SERVE_TLS_KEY="+filepath.Join(s.Dir, "server-key.pem"),
		"SMOLVM_SERVE_TLS_CLIENT_CA="+filepath.Join(s.Dir, "ca.pem"))
	cmd.Stdout, cmd.Stderr = logf, logf
	proc.Quiet(cmd)
	if err := cmd.Start(); err != nil {
		logf.Close()
		return fmt.Errorf("start smolvm serve: %w", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		logf.Close()
		close(done)
	}()
	base := "https://127.0.0.1:" + strconv.Itoa(port)
	probe := NewAPI(base, hc)
	timeout := s.ReadyTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := probe.list(pctx)
		pcancel()
		if err == nil {
			break
		}
		select {
		case <-done:
			return fmt.Errorf("smolvm serve exited at start: %s", logTail(filepath.Join(s.Dir, "serve.log")))
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			<-done
			return fmt.Errorf("smolvm serve did not answer within %s: %v", timeout, err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	s.mu.Lock()
	if s.closed { // Close ran while this start was under way
		s.mu.Unlock()
		_ = cmd.Process.Kill()
		<-done
		return errors.New("smolvm API closed")
	}
	s.cmd, s.done = cmd, done
	s.mu.Unlock()
	s.API.set(base, hc)
	s.API.mu.Lock()
	s.API.exited = func(d time.Duration) bool {
		select {
		case <-done:
			return true
		case <-time.After(d):
			return false
		}
	}
	s.API.mu.Unlock()
	s.logf("smolvm API at %s (pid %d)", base, cmd.Process.Pid)
	return nil
}

// supervise restarts the server when it exits, backing off while it keeps failing.
func (s *Server) supervise() {
	backoff := time.Second
	for {
		s.mu.Lock()
		done := s.done
		s.mu.Unlock()
		select {
		case <-s.stop:
			return
		case <-done:
		}
		s.API.set("", nil)
		s.logf("smolvm API exited; using the CLI until it is back")
		for {
			select {
			case <-s.stop:
				return
			case <-time.After(backoff):
			}
			err := s.startOnce(context.Background())
			if err == nil {
				backoff = time.Second
				break
			}
			s.logf("smolvm API: %v", err)
			if backoff < 30*time.Second {
				backoff *= 2
			}
		}
	}
}

// Close stops the server. Machines keep running.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	if s.stop != nil {
		close(s.stop)
	}
	cmd, done := s.cmd, s.done
	s.mu.Unlock()
	if s.API != nil {
		s.API.set("", nil)
	}
	if cmd != nil {
		// Kill ends only the server: each machine runs in a process of its own.
		_ = cmd.Process.Kill()
		<-done
	}
	for _, f := range []string{"ca.pem", "server.pem", "server-key.pem"} {
		_ = os.Remove(filepath.Join(s.Dir, f))
	}
	return nil
}

// freePorts finds a free loopback port whose next port is free too, and one more free port.
// All three are held until all are found, so the system cannot hand one out twice.
func freePorts() (port, other int, err error) {
	var held []net.Listener
	defer func() {
		for _, l := range held {
			l.Close()
		}
	}()
	listen := func(addr string) (int, bool) {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return 0, false
		}
		held = append(held, l)
		return l.Addr().(*net.TCPAddr).Port, true
	}
	for try := 0; try < 20; try++ {
		p, ok := listen("127.0.0.1:0")
		if !ok {
			return 0, 0, errors.New("no free loopback port for the smolvm API")
		}
		if _, ok := listen("127.0.0.1:" + strconv.Itoa(p+1)); !ok {
			continue
		}
		q, ok := listen("127.0.0.1:0")
		if !ok {
			return 0, 0, errors.New("no free loopback port for the smolvm API")
		}
		return p, q, nil
	}
	return 0, 0, errors.New("no free pair of loopback ports for the smolvm API")
}

// writePKI writes a new CA, a server certificate for 127.0.0.1 and the CA certificate to
// dir, and returns an HTTP client that trusts only that server and presents adf's client
// certificate. The CA's key and the client's key never touch the disk.
func writePKI(dir string) (*http.Client, error) {
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caTmpl := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: "adf smolvm API CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(10, 0, 0), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, err
	}
	leaf := func(cn string, usage x509.ExtKeyUsage, server bool) (*ecdsa.PrivateKey, []byte, error) {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, nil, err
		}
		t := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: cn},
			NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(10, 0, 0),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}}
		if server {
			t.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
		}
		der, err := x509.CreateCertificate(rand.Reader, t, ca, &k.PublicKey, caKey)
		return k, der, err
	}
	srvKey, srvDER, err := leaf("127.0.0.1", x509.ExtKeyUsageServerAuth, true)
	if err != nil {
		return nil, err
	}
	cliKey, cliDER, err := leaf(clientCN, x509.ExtKeyUsageClientAuth, false)
	if err != nil {
		return nil, err
	}
	srvKeyDER, err := x509.MarshalPKCS8PrivateKey(srvKey)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{
		"ca.pem":         pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		"server.pem":     pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER}),
		"server-key.pem": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: srvKeyDER}),
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			return nil, err
		}
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	cert := tls.Certificate{Certificate: [][]byte{cliDER}, PrivateKey: cliKey}
	return &http.Client{Transport: &http.Transport{
		Proxy:               nil, // never send the API through a proxy
		TLSClientConfig:     &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
	}}, nil
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return big.NewInt(time.Now().UnixNano())
	}
	return n
}

// logTail returns the last line of a log, for errors.
func logTail(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "no log"
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if last == "" {
		return "no output"
	}
	return last
}
