package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentclient"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
)

// Egress applies each desktop's egress rules in every place they live: the host's gateway,
// the local proxy in the desktop's agent, the runtime's allow list for strict mode, and
// Chromium's proxy flags. Create it with NewEgress.
type Egress struct {
	// ProxyListen is where the local proxy listens in each desktop; "" is
	// agentproto.DefaultProxyAddr. Tests, whose desktops share one network, use "127.0.0.1:0".
	ProxyListen string

	fleet *fleet.Manager
	pool  *agentclient.Pool
	gw    *egress.Gateway
	// allowList sets a machine's runtime allow list: everything, or its loopback only.
	allowList func(ctx context.Context, machine string, allowAll bool) error
	log       io.Writer

	mu      sync.Mutex // one change at a time
	lmu     sync.Mutex
	listens map[string]string // where each desktop's local proxy listens, as its agent said
	browser interface {
		Reload(ctx context.Context, desktop string) error
		Forget(desktop string)
	}
}

var _ service.Egress = (*Egress)(nil)

// NewEgress returns the egress service for a fleet whose agents come from pool. It takes
// over pool.OnConnect and m.Deleted. allowList may be nil where the runtime has none, and
// then strict mode is refused.
func NewEgress(m *fleet.Manager, pool *agentclient.Pool, gw *egress.Gateway,
	allowList func(ctx context.Context, machine string, allowAll bool) error, log io.Writer) *Egress {
	if log == nil {
		log = io.Discard
	}
	e := &Egress{fleet: m, pool: pool, gw: gw, allowList: allowList, log: log}
	pool.OnConnect = e.onConnect
	prev := m.Deleted
	m.Deleted = func(name string) {
		if err := gw.Delete(name); err != nil {
			fmt.Fprintf(log, "egress: forget %s: %v\n", name, err)
		}
		if prev != nil {
			prev(name)
		}
	}
	prevForked := m.Forked
	m.Forked = func(from, to string) {
		// A fork is a copy: it goes out the way its source does. Its agent, copied with the
		// source's memory, gets its opener when adf connects to it.
		if r, ok := gw.Rules(from); ok {
			if _, err := gw.Set(to, r); err != nil {
				fmt.Fprintf(log, "egress: copy the rules of %s to %s: %v\n", from, to, err)
			}
		}
		if prevForked != nil {
			prevForked(from, to)
		}
	}
	return e
}

// UseBrowser lets egress changes relaunch the desktop's Chromium with the right proxy.
func (e *Egress) UseBrowser(b interface {
	Reload(ctx context.Context, desktop string) error
	Forget(desktop string)
}) {
	e.mu.Lock()
	e.browser = b
	e.mu.Unlock()
}

// onConnect sets up a desktop's local proxy each time adf connects to its agent.
func (e *Egress) onConnect(ctx context.Context, machine string, c *agentclient.Client) error {
	d := e.fleet.DesktopName(ctx, machine)
	if _, ok := e.gw.Rules(d); d == "" || !ok {
		return nil
	}
	_, err := e.configure(ctx, d, c)
	return err
}

// configure points the agent's local proxy at the gateway, with a port for each route.
func (e *Egress) configure(ctx context.Context, desktop string, c *agentclient.Client) (agentproto.EgressResult, error) {
	_, on := e.gw.Rules(desktop)
	if !on {
		c.SetOpener(nil)
		e.lmu.Lock()
		delete(e.listens, desktop)
		e.lmu.Unlock()
		return c.Egress(ctx, agentproto.EgressParams{})
	}
	c.SetOpener(agentclient.Opener(e.gw.Connector(desktop)))
	res, err := c.Egress(ctx, agentproto.EgressParams{Enabled: true, Listen: e.ProxyListen, Routes: e.gw.RouteNames(desktop)})
	if err == nil {
		e.lmu.Lock()
		if e.listens == nil {
			e.listens = map[string]string{}
		}
		e.listens[desktop] = res.Listen
		e.lmu.Unlock()
	}
	return res, err
}

// agent returns the desktop's connected agent, connecting if it runs, or nil if it does not.
func (e *Egress) agent(ctx context.Context, desktop string) (*agentclient.Client, error) {
	d, err := e.desktop(ctx, desktop)
	if err != nil {
		return nil, err
	}
	if d.State != "running" {
		return nil, nil // applied when the desktop starts and adf connects
	}
	cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if c := e.pool.Client(cctx, d.Machine); c != nil {
		return c, nil
	}
	return nil, fmt.Errorf("no guest agent answers in %s", desktop)
}

func (e *Egress) desktop(ctx context.Context, name string) (fleet.Desktop, error) {
	all, err := e.fleet.List(ctx)
	if err != nil {
		return fleet.Desktop{}, err
	}
	for _, d := range all {
		if d.Name == name {
			return d, nil
		}
	}
	return fleet.Desktop{}, fmt.Errorf("%w %q", fleet.ErrNotFound, name)
}

// EgressStatus implements service.Egress.
func (e *Egress) EgressStatus(ctx context.Context, desktop string) (service.EgressStatus, error) {
	if _, err := e.desktop(ctx, desktop); err != nil {
		return service.EgressStatus{}, err
	}
	return e.status(ctx, desktop, ""), nil
}

func (e *Egress) status(ctx context.Context, desktop, note string) service.EgressStatus {
	r, on := e.gw.Rules(desktop)
	st := service.EgressStatus{Desktop: desktop, Enabled: on, Rules: r.Redacted(), Totals: e.gw.Totals(desktop), Note: note}
	if on {
		st.Summary = r.Summary()
	} else {
		st.Summary = "direct (no egress rules)"
	}
	health := e.gw.ProxyHealth()
	for _, p := range r.Proxies {
		if until, ok := health[egress.Redact(p)]; ok {
			if st.DownTill == nil {
				st.DownTill = map[string]time.Time{}
			}
			st.DownTill[egress.Redact(p)] = until
		}
	}
	if on {
		st.Proxy = e.proxyAddr(desktop)
	}
	return st
}

// SetEgress implements service.Egress.
func (e *Egress) SetEgress(ctx context.Context, desktop string, r egress.Rules) (service.EgressStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, err := e.desktop(ctx, desktop); err != nil {
		return service.EgressStatus{}, err
	}
	if r.Strict && e.allowList == nil {
		return service.EgressStatus{}, errors.New("strict egress needs a runtime with allow lists (smolvm)")
	}
	old, had := e.gw.Rules(desktop)
	r, err := r.KeepSecrets(old)
	if err != nil {
		return service.EgressStatus{}, err
	}
	if _, err := e.gw.Set(desktop, r); err != nil {
		return service.EgressStatus{}, err
	}
	var notes []string
	// The proxy first: in strict mode it is the only way out, so it must already run.
	if c, err := e.agent(ctx, desktop); err != nil {
		notes = append(notes, "the desktop's agent could not be reached; the rules apply once it is ("+err.Error()+")")
	} else if c != nil {
		if _, err := e.configure(ctx, desktop, c); err != nil {
			notes = append(notes, "could not start the desktop's local proxy: "+err.Error())
		}
	}
	if r.Strict != (had && old.Strict) {
		note, err := e.applyStrict(ctx, desktop, r.Strict)
		if err != nil {
			return e.status(ctx, desktop, strings.Join(notes, "; ")), fmt.Errorf("strict egress: %w", err)
		}
		if note != "" {
			notes = append(notes, note)
		}
	}
	if !had {
		e.reloadBrowser(ctx, desktop)
	}
	return e.status(ctx, desktop, strings.Join(notes, "; ")), nil
}

// ClearEgress implements service.Egress.
func (e *Egress) ClearEgress(ctx context.Context, desktop string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, err := e.desktop(ctx, desktop); err != nil {
		return err
	}
	old, had := e.gw.Rules(desktop)
	if !had {
		return nil
	}
	if old.Strict {
		if _, err := e.applyStrict(ctx, desktop, false); err != nil {
			return fmt.Errorf("lift strict egress: %w", err)
		}
	}
	if err := e.gw.Delete(desktop); err != nil {
		return err
	}
	if c, err := e.agent(ctx, desktop); err == nil && c != nil {
		if _, err := e.configure(ctx, desktop, c); err != nil {
			fmt.Fprintf(e.log, "egress: stop the local proxy in %s: %v\n", desktop, err)
		}
	}
	e.reloadBrowser(ctx, desktop)
	return nil
}

// EgressFlows implements service.Egress.
func (e *Egress) EgressFlows(ctx context.Context, desktop string, n int) ([]egress.Flow, error) {
	if _, err := e.desktop(ctx, desktop); err != nil {
		return nil, err
	}
	flows := e.gw.Flows(desktop, n)
	if flows == nil {
		flows = []egress.Flow{}
	}
	return flows, nil
}

func (e *Egress) reloadBrowser(ctx context.Context, desktop string) {
	if e.browser == nil {
		return
	}
	if d, err := e.desktop(ctx, desktop); err != nil || d.State != "running" {
		e.browser.Forget(desktop)
		return
	}
	if err := e.browser.Reload(ctx, desktop); err != nil {
		fmt.Fprintf(e.log, "egress: relaunch the browser in %s: %v\n", desktop, err)
	}
}

// applyStrict narrows the desktop's own network to its loopback, or opens it again. smolvm
// changes a running machine's allow list only if the machine was started with one; a
// desktop that was not is restarted once with an open list, after which strict mode turns
// on and off live.
func (e *Egress) applyStrict(ctx context.Context, desktop string, strict bool) (string, error) {
	machine, err := e.fleet.Machine(ctx, desktop)
	if err != nil {
		return "", err
	}
	err = e.allowList(ctx, machine, !strict)
	if err == nil {
		return "", nil
	}
	d, derr := e.desktop(ctx, desktop)
	if derr != nil {
		return "", derr
	}
	if !strict || d.State != "running" {
		return "", err
	}
	if report := fleet.ProgressFrom(ctx); report != nil {
		report("restarting " + desktop + " once so its network can be narrowed while it runs")
	}
	if err := e.fleet.Stop(ctx, desktop); err != nil {
		return "", fmt.Errorf("stop %s: %w", desktop, err)
	}
	// Mark it first, so it starts without --branchable: smolvm stalls booting a branch source
	// that has an allow list.
	if err := e.fleet.MarkAllowList(ctx, desktop); err != nil {
		return "", err
	}
	if err := e.allowList(ctx, machine, true); err != nil {
		return "", err
	}
	if err := e.fleet.Start(ctx, desktop); err != nil {
		return "", fmt.Errorf("start %s: %w", desktop, err)
	}
	if err := e.allowList(ctx, machine, false); err != nil {
		return "", err
	}
	if e.browser != nil {
		e.browser.Forget(desktop)
	}
	// Connect now, so the local proxy is up before anything in the desktop needs it.
	if c, err := e.agent(ctx, desktop); err == nil && c != nil {
		_, _ = e.configure(ctx, desktop, c)
	}
	return "the desktop was restarted once to apply strict mode; open apps and tabs were closed", nil
}

// BrowserFlags returns the Chromium flags for a desktop: its local proxy while it has egress
// rules, with WebRTC kept to the proxy so it cannot reveal the desktop's own address.
func (e *Egress) BrowserFlags(desktop string) []string {
	if _, on := e.gw.Rules(desktop); !on {
		return nil
	}
	return []string{"--proxy-server=http://" + e.proxyAddr(desktop),
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp"}
}

// ContextProxy gives a browser context with its own proxy a route through the gateway, so
// its login stays on the host. Desktops without egress rules keep the old way: Chromium
// signs in to the proxy itself.
func (e *Egress) ContextProxy(ctx context.Context, desktop, key, proxyURL string) (string, func(), error) {
	if _, on := e.gw.Rules(desktop); !on {
		return "", nil, nil
	}
	remove, err := e.gw.AddRoute(desktop, key, []string{proxyURL})
	if err != nil {
		return "", nil, err
	}
	c, err := e.agent(ctx, desktop)
	if err == nil && c == nil {
		err = errors.New("the desktop is not running")
	}
	if err != nil {
		remove()
		return "", nil, err
	}
	res, err := e.configure(ctx, desktop, c)
	if err != nil {
		remove()
		return "", nil, err
	}
	addr := res.Routes[key]
	if _, _, serr := net.SplitHostPort(addr); serr != nil {
		remove()
		return "", nil, fmt.Errorf("the desktop's agent opened no port for route %s", key)
	}
	release := func() {
		remove()
		go func() { // close the port; the context is gone either way
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			machine, err := e.fleet.Machine(ctx, desktop)
			if err != nil {
				return
			}
			if c := e.pool.Get(ctx, machine); c != nil {
				if ac, ok := c.(*agentclient.Client); ok {
					_, _ = e.configure(ctx, desktop, ac)
				}
			}
		}()
	}
	return "http://" + addr, release, nil
}

// proxyAddr is where the desktop's local proxy listens.
func (e *Egress) proxyAddr(desktop string) string {
	e.lmu.Lock()
	defer e.lmu.Unlock()
	if a := e.listens[desktop]; a != "" {
		return a
	}
	if e.ProxyListen != "" && !strings.HasSuffix(e.ProxyListen, ":0") {
		return e.ProxyListen
	}
	return agentproto.DefaultProxyAddr
}
