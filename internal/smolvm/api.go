package smolvm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
)

// API reaches a `smolvm serve` HTTP API. Server starts one and keeps an API pointed at it.
// The zero API is down: every call reports errAPIDown, and the Client uses the CLI.
type API struct {
	mu   sync.RWMutex
	base string // such as https://127.0.0.1:PORT; "" while the server is down
	http *http.Client
	// exited, when set, reports whether the server at base has exited, waiting up to d for it
	// to. A call that loses its connection to a server that exited was not served.
	exited func(d time.Duration) bool
}

// errAPIDown means the API could not be reached at all, so nothing was done and the call
// can safely be made through the CLI instead.
var errAPIDown = errors.New("smolvm API is not reachable")

// NewAPI returns an API at base (such as http://127.0.0.1:8080) through hc. Tests use it;
// the daemon gets its API from a Server.
func NewAPI(base string, hc *http.Client) *API {
	a := &API{}
	a.set(base, hc)
	return a
}

func (a *API) set(base string, hc *http.Client) {
	a.mu.Lock()
	a.base, a.http, a.exited = strings.TrimRight(base, "/"), hc, nil
	a.mu.Unlock()
}

// Up reports whether the API is believed to be reachable.
func (a *API) Up() bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.base != ""
}

// call sends one request and decodes a 2xx JSON reply into out. smolvm's errors come back
// as *Error, with the same codes the CLI uses.
func (a *API) call(ctx context.Context, method, path string, body, out any) error {
	if a == nil {
		return errAPIDown
	}
	a.mu.RLock()
	base, hc, exited := a.base, a.http, a.exited
	a.mu.RUnlock()
	if base == "" {
		return errAPIDown
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		var op *net.OpError
		if ctx.Err() == nil && errors.As(err, &op) && op.Op == "dial" {
			return fmt.Errorf("%w: %v", errAPIDown, err) // the request never left
		}
		if ctx.Err() == nil && exited != nil && exited(time.Second) {
			return fmt.Errorf("%w: %v", errAPIDown, err) // the server died before it could serve this
		}
		return fmt.Errorf("smolvm API %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return fmt.Errorf("smolvm API %s %s: %w", method, path, err)
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			if e.Code == "" {
				e.Code = "SMOLVM_ERROR"
			}
			return &Error{Code: e.Code, Message: e.Error}
		}
		return &Error{Code: "HTTP_" + strconv.Itoa(resp.StatusCode), Message: strings.TrimSpace(string(b))}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("smolvm API %s %s: parse reply: %w", method, path, err)
	}
	return nil
}

// apiMachine is the API's MachineInfo, the fields adf uses. The API does not report labels.
type apiMachine struct {
	Name          string `json:"name"`
	State         string `json:"state"`
	PID           int    `json:"pid"`
	Image         string `json:"image"`
	CPUs          int    `json:"cpus"`
	MemoryMb      int    `json:"memoryMb"`
	Branchable    bool   `json:"branchable"`
	ParentMachine string `json:"parentMachine"`
	CreatedAt     int64  `json:"createdAt"`
}

func (m apiMachine) machine() Machine {
	return Machine{Name: m.Name, State: m.State, PID: m.PID, Image: m.Image, CPUs: m.CPUs, MemoryMiB: m.MemoryMb,
		Branchable: m.Branchable, ParentMachine: m.ParentMachine, CreatedAt: m.CreatedAt}
}

func machinePath(name string, rest string) string {
	return "/api/v1/machines/" + url.PathEscape(name) + rest
}

func (a *API) list(ctx context.Context) ([]apiMachine, error) {
	var out struct {
		Machines []apiMachine `json:"machines"`
	}
	err := a.call(ctx, http.MethodGet, "/api/v1/machines", nil, &out)
	return out.Machines, err
}

func (a *API) start(ctx context.Context, name string, branchable bool) error {
	return a.call(ctx, http.MethodPost, machinePath(name, "/start"), map[string]any{"branchable": branchable}, nil)
}

type apiPort struct {
	Host  int `json:"host"`
	Guest int `json:"guest"`
}

func parsePorts(ports []string) ([]apiPort, error) {
	var out []apiPort
	for _, p := range ports {
		h, g, ok := strings.Cut(p, ":")
		hp, herr := strconv.Atoi(h)
		gp, gerr := strconv.Atoi(g)
		if !ok || herr != nil || gerr != nil {
			return nil, fmt.Errorf("port %q is not HOST:GUEST", p)
		}
		out = append(out, apiPort{Host: hp, Guest: gp})
	}
	return out, nil
}

func (a *API) branch(ctx context.Context, o BranchOpts) error {
	ports, err := parsePorts(o.Ports)
	if err != nil {
		return err
	}
	body := map[string]any{"name": o.Name, "freezeSource": o.FreezeSource, "branchable": o.Branchable}
	if len(o.Labels) > 0 {
		body["labels"] = o.Labels
	}
	if len(ports) > 0 {
		body["ports"] = ports
	}
	return a.call(ctx, http.MethodPost, machinePath(o.From, "/branches"), body, nil)
}

func (a *API) stop(ctx context.Context, name string) error {
	return a.call(ctx, http.MethodPost, machinePath(name, "/stop"), nil, nil)
}

func (a *API) delete(ctx context.Context, name string, cascade bool) error {
	q := ""
	if cascade {
		q = "?cascade=true"
	}
	return a.call(ctx, http.MethodDelete, machinePath(name, q), nil, nil)
}

func (a *API) pause(ctx context.Context, name string) error {
	return a.call(ctx, http.MethodPost, machinePath(name, "/pause"), nil, nil)
}

func (a *API) resume(ctx context.Context, name string) error {
	return a.call(ctx, http.MethodPost, machinePath(name, "/resume"), nil, nil)
}

// maxAPIStdin is the most stdin sent through the API, which carries it as a JSON string.
const maxAPIStdin = 8 << 20

// errStdinNotText means stdin cannot go through the API (it must be UTF-8 text).
var errStdinNotText = errors.New("stdin is not text")

// exec runs argv in a running machine. A non-zero exit is *runner.ExitError, as from the CLI.
func (a *API) exec(ctx context.Context, name string, stdin []byte, background bool, argv []string) ([]byte, error) {
	body := map[string]any{"command": argv, "autoStart": false}
	if stdin != nil {
		if len(stdin) > maxAPIStdin || !utf8.Valid(stdin) {
			return nil, errStdinNotText
		}
		body["stdin"] = string(stdin)
	}
	if background {
		body["background"] = true
	}
	if dl, ok := ctx.Deadline(); ok {
		if secs := math.Ceil(time.Until(dl).Seconds()); secs >= 1 {
			body["timeoutSecs"] = int64(secs)
		}
	}
	var out struct {
		ExitCode  int    `json:"exitCode"`
		Stdout    string `json:"stdout"`
		Stderr    string `json:"stderr"`
		StdoutB64 string `json:"stdoutB64"`
		StderrB64 string `json:"stderrB64"`
	}
	if err := a.call(ctx, http.MethodPost, machinePath(name, "/exec"), body, &out); err != nil {
		return nil, err
	}
	stdout := decodeB64(out.StdoutB64, out.Stdout)
	if out.ExitCode != 0 {
		return stdout, &runner.ExitError{Name: "smolvm", Args: argv, Code: out.ExitCode, Stderr: decodeB64(out.StderrB64, out.Stderr)}
	}
	return stdout, nil
}

func decodeB64(b64, text string) []byte {
	if b64 != "" {
		if b, err := base64.StdEncoding.DecodeString(b64); err == nil {
			return b
		}
	}
	if text == "" {
		return []byte{}
	}
	return []byte(text)
}
