// Package browser drives Chromium inside desktops over the DevTools protocol: tabs that
// run in parallel, isolated contexts with their own proxies, text snapshots of a page
// with element refs to act on, extraction, and fan-out jobs over many URLs.
//
// Chromium runs on each desktop's display, so people watching the console see every tab.
// Its DevTools port listens on the desktop's loopback only; the daemon reaches it through
// the guest agent's tunnel, so nothing is exposed on the host or the network.
package browser

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/cdp"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
)

//go:embed js/*.js
var scripts embed.FS

func script(name string) string {
	b, err := scripts.ReadFile("js/" + name)
	if err != nil {
		panic(err) // embedded at build time
	}
	return string(b)
}

var (
	jsSnapshot = script("snapshot.js")
	jsPoint    = script("point.js")
	jsFocus    = script("focus.js")
	jsValue    = script("value.js")
	jsSelect   = script("select.js")
	jsExtract  = script("extract.js")
)

// DefaultContext names the browser's persistent profile.
const DefaultContext = "default"

// Errors.
var (
	ErrNoTab     = errors.New("no such tab")
	ErrNoContext = errors.New("no such browser context")
	ErrBadInput  = errors.New("invalid browser request")
)

// DialFunc opens a TCP connection to address inside a desktop.
type DialFunc func(ctx context.Context, desktop, address string) (net.Conn, error)

// ExecFunc runs argv inside a desktop. A non-zero exit is an error.
type ExecFunc func(ctx context.Context, desktop string, stdin io.Reader, argv ...string) ([]byte, error)

// Options configures a Manager.
type Options struct {
	Dial DialFunc
	// Exec starts Chromium in a desktop when it is not running. Nil assumes it is running.
	Exec ExecFunc
	// Port is the DevTools port inside the desktop; 0 means DevToolsPort.
	Port int
	// Log receives diagnostics; nil discards them.
	Log func(format string, args ...any)
	// Flags, when set, returns extra Chromium flags for a desktop, such as its proxy. When
	// they change, Restart (or the next start) relaunches Chromium with them.
	Flags func(desktop string) []string
	// ContextProxy, when set, may take over a context's proxy: it returns the proxy server
	// Chromium should use instead (one that needs no login, such as a route port of the
	// desktop's local proxy) and a release func for when the context closes. An empty server
	// leaves the proxy to Chromium, which then signs in itself.
	ContextProxy func(ctx context.Context, desktop, key, proxyURL string) (server string, release func(), err error)
}

// Manager keeps one DevTools connection per desktop. It is safe for concurrent use.
type Manager struct {
	opts Options

	mu       sync.Mutex
	sessions map[string]*session
	starting map[string]chan struct{}
}

// New returns a Manager.
func New(o Options) *Manager {
	if o.Port == 0 {
		o.Port = DevToolsPort
	}
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}
	return &Manager{opts: o, sessions: map[string]*session{}, starting: map[string]chan struct{}{}}
}

// Close drops every connection. Browsers keep running in their desktops.
func (m *Manager) Close() {
	m.mu.Lock()
	all := m.sessions
	m.sessions = map[string]*session{}
	m.mu.Unlock()
	for _, s := range all {
		_ = s.conn.Close()
		s.releaseAll()
	}
}

// Forget drops the connection to desktop, for when it stopped or was deleted.
func (m *Manager) Forget(desktop string) {
	m.mu.Lock()
	s := m.sessions[desktop]
	delete(m.sessions, desktop)
	m.mu.Unlock()
	if s != nil {
		_ = s.conn.Close()
		s.releaseAll()
	}
}

func (m *Manager) addr() string { return "127.0.0.1:" + strconv.Itoa(m.opts.Port) }

// session returns the live connection to desktop's browser, starting Chromium and
// connecting when needed. Concurrent callers share one attempt.
func (m *Manager) session(ctx context.Context, desktop string) (*session, error) {
	for {
		m.mu.Lock()
		if s := m.sessions[desktop]; s != nil {
			select {
			case <-s.conn.Done():
				delete(m.sessions, desktop)
				go s.releaseAll()
			default:
				m.mu.Unlock()
				return s, nil
			}
		}
		if wait, ok := m.starting[desktop]; ok {
			m.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		m.starting[desktop] = done
		m.mu.Unlock()

		s, err := m.connect(ctx, desktop)
		m.mu.Lock()
		delete(m.starting, desktop)
		if err == nil {
			m.sessions[desktop] = s
		}
		m.mu.Unlock()
		close(done)
		return s, err
	}
}

// healthTimeout is how long Health waits for DevTools to answer.
var healthTimeout = 3 * time.Second

// Browser health, as Health reports it.
const (
	HealthOK           = "ok"           // DevTools answered
	HealthOff          = "off"          // Chromium is not running; the next browser call starts it
	HealthUnresponsive = "unresponsive" // Chromium accepts connections and does not answer
)

// Health checks whether the Chromium in desktop answers, without starting it. A Chromium
// that has run out of memory keeps its port open and stops answering, which is what
// HealthUnresponsive means: delete the desktop and start a fresh one.
func (m *Manager) Health(ctx context.Context, desktop string) string {
	if m.opts.Dial == nil {
		return HealthOff
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	_, err := cdp.FetchVersion(ctx, m.dialer(desktop), m.addr())
	switch {
	case err == nil:
		return HealthOK
	case parent.Err() != nil:
		return "" // the caller gave up first, so nothing is known about the browser
	case ctx.Err() != nil:
		return HealthUnresponsive
	default:
		return HealthOff
	}
}

func (m *Manager) dialer(desktop string) cdp.DialFunc {
	return func(ctx context.Context, addr string) (net.Conn, error) { return m.opts.Dial(ctx, desktop, addr) }
}

func (m *Manager) connect(ctx context.Context, desktop string) (*session, error) {
	if m.opts.Dial == nil {
		return nil, errors.New("browser: no tunnel to desktops")
	}
	conn, err := cdp.Dial(ctx, m.dialer(desktop), m.addr())
	if err != nil && m.opts.Exec != nil {
		if serr := m.start(ctx, desktop); serr != nil {
			return nil, serr
		}
		conn, err = cdp.Dial(ctx, m.dialer(desktop), m.addr())
	}
	if err != nil {
		return nil, fmt.Errorf("connect to the browser in %s: %w", desktop, err)
	}
	s := newSession(m, desktop, conn)
	if err := s.init(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("set up the browser in %s: %w", desktop, err)
	}
	m.opts.Log("browser connected in %s (%s)", desktop, conn.Version().Browser)
	return s, nil
}

// start runs Chromium in desktop, installing it first in desktops made from a template
// that predates it.
func (m *Manager) start(ctx context.Context, desktop string) error {
	return m.run(ctx, desktop, "start")
}

// Reload relaunches Chromium in desktop if it runs with flags other than Flags gives now.
// Its tabs are then lost. A desktop whose browser is not running is left alone.
func (m *Manager) Reload(ctx context.Context, desktop string) error {
	if m.opts.Exec == nil {
		return nil
	}
	m.Forget(desktop)
	return m.run(ctx, desktop, "reload")
}

// Restart relaunches Chromium in desktop, for example with new Flags. Its tabs are lost.
func (m *Manager) Restart(ctx context.Context, desktop string) error {
	m.Forget(desktop)
	if m.opts.Exec == nil {
		return nil
	}
	return m.run(ctx, desktop, "restart")
}

func (m *Manager) run(ctx context.Context, desktop, mode string) error {
	port := strconv.Itoa(m.opts.Port)
	args := []string{"sh", "-s", "--", port, mode}
	if m.opts.Flags != nil {
		args = append(args, m.opts.Flags(desktop)...)
	}
	_, err := m.opts.Exec(ctx, desktop, strings.NewReader(startScript), args...)
	if err != nil && exitCode(err) == exitNotInstalled {
		progress(ctx, "installing Chromium in %s (one time, about a minute)", desktop)
		if _, ierr := m.opts.Exec(ctx, desktop, strings.NewReader(installScript), "sh", "-s"); ierr != nil {
			return fmt.Errorf("install Chromium in %s: %w", desktop, ierr)
		}
		_, err = m.opts.Exec(ctx, desktop, strings.NewReader(startScript), args...)
	}
	if err != nil {
		return fmt.Errorf("start Chromium in %s: %w", desktop, err)
	}
	return nil
}

func exitCode(err error) int {
	var ec interface{ ExitCode() int }
	if errors.As(err, &ec) {
		return ec.ExitCode()
	}
	return -1
}

func progress(ctx context.Context, format string, args ...any) {
	if fn := fleet.ProgressFrom(ctx); fn != nil {
		fn(fmt.Sprintf(format, args...))
	}
}

// session is one desktop's browser.
type session struct {
	m       *Manager
	desktop string
	conn    *cdp.Conn

	mu       sync.Mutex
	pages    map[string]*page     // by target ID
	contexts map[string]*bcontext // contexts other than the default, by browser context ID
	disposed map[string]bool      // contexts this session closed, whose last events may still arrive
	defaultC string               // the default context's ID, once seen
}

type bcontext struct {
	id        string
	proxy     string // shown to users, without the password
	user      string
	pass      string
	ephemeral bool   // closed with its last tab
	release   func() // gives back a route taken by Options.ContextProxy; may be nil
}

type page struct {
	targetID  string
	contextID string
	sessionID string
	url       string
	title     string
	ready     chan struct{} // closed once the page's session is set up
	readyOnce sync.Once
	act       sync.Mutex // one action at a time per tab
	authTried sync.Map   // request IDs already answered with credentials
}

func (p *page) markReady() { p.readyOnce.Do(func() { close(p.ready) }) }

func newSession(m *Manager, desktop string, conn *cdp.Conn) *session {
	s := &session{m: m, desktop: desktop, conn: conn, pages: map[string]*page{}, contexts: map[string]*bcontext{}, disposed: map[string]bool{}}
	conn.Subscribe(s.onEvent)
	return s
}

type targetInfo struct {
	TargetID         string `json:"targetId"`
	Type             string `json:"type"`
	Title            string `json:"title"`
	URL              string `json:"url"`
	BrowserContextID string `json:"browserContextId"`
	OpenerID         string `json:"openerId"`
}

func (s *session) init(ctx context.Context) error {
	var bc struct {
		BrowserContextIDs []string `json:"browserContextIds"`
		Default           string   `json:"defaultBrowserContextId"` // Chromium 118 and later
	}
	if err := s.conn.Call(ctx, "", "Target.getBrowserContexts", nil, &bc); err != nil {
		return err
	}
	s.mu.Lock()
	s.defaultC = bc.Default
	for _, id := range bc.BrowserContextIDs {
		s.contexts[id] = &bcontext{id: id}
	}
	s.mu.Unlock()
	if err := s.conn.Call(ctx, "", "Target.setDiscoverTargets", map[string]any{"discover": true}, nil); err != nil {
		return err
	}
	// Attach to every page, existing and new, and hold new ones until they are set up, so
	// a tab a click opens is ready (and signs in to its proxy) before its first request.
	return s.conn.Call(ctx, "", "Target.setAutoAttach",
		map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true}, nil)
}

// onEvent runs on the connection's reader: it never blocks and never waits for a call.
func (s *session) onEvent(ev cdp.Event) {
	switch ev.Method {
	case "Target.targetCreated", "Target.targetInfoChanged":
		var e struct {
			TargetInfo targetInfo `json:"targetInfo"`
		}
		if json.Unmarshal(ev.Params, &e) == nil && e.TargetInfo.Type == "page" {
			s.mu.Lock()
			p := s.pageLocked(e.TargetInfo)
			p.url, p.title = e.TargetInfo.URL, e.TargetInfo.Title
			s.mu.Unlock()
		}
	case "Target.targetDestroyed":
		var e struct {
			TargetID string `json:"targetId"`
		}
		if json.Unmarshal(ev.Params, &e) == nil {
			s.mu.Lock()
			delete(s.pages, e.TargetID)
			s.mu.Unlock()
		}
	case "Target.attachedToTarget":
		var e struct {
			SessionID          string     `json:"sessionId"`
			TargetInfo         targetInfo `json:"targetInfo"`
			WaitingForDebugger bool       `json:"waitingForDebugger"`
		}
		if json.Unmarshal(ev.Params, &e) != nil {
			return
		}
		if e.TargetInfo.Type != "page" {
			// Workers, iframes and the like: let them run; adf does not drive them.
			if e.WaitingForDebugger {
				go s.resume(e.SessionID)
			}
			return
		}
		s.mu.Lock()
		p := s.pageLocked(e.TargetInfo)
		p.sessionID = e.SessionID
		s.mu.Unlock()
		go s.setupPage(p, e.SessionID, e.WaitingForDebugger)
	case "Target.detachedFromTarget":
		var e struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(ev.Params, &e) == nil {
			s.mu.Lock()
			for _, p := range s.pages {
				if p.sessionID == e.SessionID {
					p.sessionID = ""
				}
			}
			s.mu.Unlock()
		}
	case "Fetch.requestPaused":
		var e struct {
			RequestID string `json:"requestId"`
		}
		if json.Unmarshal(ev.Params, &e) == nil {
			go s.call(ev.SessionID, "Fetch.continueRequest", map[string]any{"requestId": e.RequestID})
		}
	case "Fetch.authRequired":
		var e struct {
			RequestID     string `json:"requestId"`
			AuthChallenge struct {
				Source string `json:"source"`
			} `json:"authChallenge"`
		}
		if json.Unmarshal(ev.Params, &e) == nil {
			go s.answerAuth(ev.SessionID, e.RequestID, e.AuthChallenge.Source)
		}
	}
}

// pageLocked returns the page for info, creating it. s.mu must be held.
func (s *session) pageLocked(info targetInfo) *page {
	if s.disposed[info.BrowserContextID] {
		// A tab of a context this session closed: Chromium still reports it for a moment.
		// Give it a page that is not kept, so it does not bring the context back.
		return &page{targetID: info.TargetID, contextID: info.BrowserContextID, ready: make(chan struct{})}
	}
	p := s.pages[info.TargetID]
	if p == nil {
		p = &page{targetID: info.TargetID, ready: make(chan struct{})}
		s.pages[info.TargetID] = p
	}
	if info.BrowserContextID != "" {
		p.contextID = info.BrowserContextID
		if _, ok := s.contexts[info.BrowserContextID]; !ok && info.BrowserContextID != s.defaultC {
			if s.defaultC == "" {
				s.defaultC = info.BrowserContextID // an older Chromium: the first unknown one is the default
			} else {
				s.contexts[info.BrowserContextID] = &bcontext{id: info.BrowserContextID} // made by another client
			}
		}
	}
	return p
}

func (s *session) call(sessionID, method string, params any) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = s.conn.Call(ctx, sessionID, method, params, nil)
}

func (s *session) resume(sessionID string) {
	s.call(sessionID, "Runtime.runIfWaitingForDebugger", nil)
}

func (s *session) setupPage(p *page, sessionID string, waiting bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	defer p.markReady()
	s.mu.Lock()
	bc := s.contexts[p.contextID]
	s.mu.Unlock()
	// Sent in order without waiting: a held page answers some of these only once resumed.
	calls := []struct {
		method string
		params any
	}{
		{"Page.enable", nil},
		{"Page.setLifecycleEventsEnabled", map[string]any{"enabled": true}},
	}
	if bc != nil && bc.user != "" {
		calls = append(calls, struct {
			method string
			params any
		}{"Fetch.enable", map[string]any{"handleAuthRequests": true, "patterns": []map[string]any{{"urlPattern": "*"}}}})
	}
	if waiting {
		calls = append(calls, struct {
			method string
			params any
		}{"Runtime.runIfWaitingForDebugger", nil})
	}
	replies := make([]<-chan error, len(calls))
	for i, c := range calls {
		replies[i] = s.conn.Send(ctx, sessionID, c.method, c.params)
	}
	for i, r := range replies {
		if err := <-r; err != nil {
			s.m.opts.Log("browser in %s: set up tab %s: %s: %v", s.desktop, shortID(p.targetID), calls[i].method, err)
		}
	}
}

func (s *session) answerAuth(sessionID, requestID, source string) {
	s.mu.Lock()
	var p *page
	for _, pg := range s.pages {
		if pg.sessionID == sessionID {
			p = pg
		}
	}
	var bc *bcontext
	if p != nil {
		bc = s.contexts[p.contextID]
	}
	s.mu.Unlock()
	resp := map[string]any{"response": "Default"}
	if source == "Proxy" && bc != nil && bc.user != "" {
		if _, tried := p.authTried.LoadOrStore(requestID, true); tried {
			resp = map[string]any{"response": "CancelAuth"} // the credentials were refused
		} else {
			resp = map[string]any{"response": "ProvideCredentials", "username": bc.user, "password": bc.pass}
		}
	}
	s.call(sessionID, "Fetch.continueWithAuth", map[string]any{"requestId": requestID, "authChallengeResponse": resp})
}

// shortID is the user-facing form of a target or context ID.
func shortID(id string) string {
	if len(id) > 8 {
		return strings.ToLower(id[:8])
	}
	return strings.ToLower(id)
}

func (s *session) contextName(id string) string {
	if id == "" || id == s.defaultC {
		return DefaultContext
	}
	if _, ok := s.contexts[id]; !ok {
		return DefaultContext
	}
	return shortID(id)
}

// tabLocked describes p. s.mu must be held.
func (s *session) tabLocked(p *page) Tab {
	return Tab{ID: shortID(p.targetID), Context: s.contextName(p.contextID), URL: p.url, Title: p.title}
}

// find resolves a tab ID (or a prefix of a target ID) to its page, and waits until the
// page's session is ready.
func (s *session) find(ctx context.Context, tab string) (*page, error) {
	want := strings.ToLower(strings.TrimSpace(tab))
	if want == "" {
		return nil, fmt.Errorf("%w: give a tab ID (list them with browser tabs)", ErrBadInput)
	}
	s.mu.Lock()
	var found []*page
	for id, p := range s.pages {
		if strings.HasPrefix(strings.ToLower(id), want) {
			found = append(found, p)
		}
	}
	s.mu.Unlock()
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("%w %q in %s", ErrNoTab, tab, s.desktop)
	case 1:
	default:
		return nil, fmt.Errorf("%w: tab ID %q is ambiguous; give more of it", ErrBadInput, tab)
	}
	p := found[0]
	select {
	case <-p.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(10 * time.Second):
		return nil, fmt.Errorf("tab %s in %s is not attached; is the browser busy?", tab, s.desktop)
	}
	s.mu.Lock()
	attached := p.sessionID != ""
	s.mu.Unlock()
	if !attached {
		return nil, fmt.Errorf("%w %q in %s (it was closed)", ErrNoTab, tab, s.desktop)
	}
	return p, nil
}

func (s *session) sessionOf(p *page) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return p.sessionID
}

// evalParams are the Runtime.evaluate parameters for a script. In replMode the result is not
// returned by value: a promise that is the script's last value is not awaited in that mode, so
// evalOnce settles the result itself.
func evalParams(expression string, repl bool) map[string]any {
	p := map[string]any{"expression": expression, "returnByValue": true, "awaitPromise": true, "userGesture": true}
	if repl {
		p["replMode"] = true
		p["returnByValue"] = false
		p["objectGroup"] = "adf-eval"
	}
	return p
}

// eval runs a script in the page's main frame and decodes its value into out. It uses the
// protocol's replMode, which allows top-level await and statements and returns the value of the
// last statement ("var a = 1; await 0; a"), and lets a later call declare the same `let` again.
// A browser that rejects the flag gets the plain evaluation, with an async wrapper when the
// script awaits at its top level.
func (s *session) eval(ctx context.Context, p *page, expression string, out any) error {
	err := s.evalOnce(ctx, p, expression, true, out)
	if replRejected(err) {
		return s.evalPlain(ctx, p, expression, out)
	}
	return err
}

// replRejected reports whether err is the browser refusing the replMode parameter, as an old
// Chromium does, rather than anything the script did. Script errors never count.
func replRejected(err error) bool {
	if err == nil || strings.HasPrefix(err.Error(), "script error") {
		return false
	}
	return strings.Contains(err.Error(), "replMode") || strings.Contains(err.Error(), "Invalid parameters")
}

// evalTimeout bounds a script that has no deadline of its own: a promise that never settles
// would otherwise hold the tab for the protocol's two minutes and be blamed on the browser.
var evalTimeout = 60 * time.Second

func (s *session) evalPlain(ctx context.Context, p *page, expression string, out any) error {
	err := s.evalOnce(ctx, p, expression, false, out)
	if err != nil && (strings.Contains(err.Error(), "await is only valid") || strings.Contains(err.Error(), "await is not defined")) {
		err2 := s.evalOnce(ctx, p, "(async () => (\n"+expression+"\n))()", false, out)
		// If the wrapped script does not parse either (statements, not an expression), the
		// first error is the useful one; any other error is the script's own.
		if err2 == nil || !strings.Contains(err2.Error(), "SyntaxError") {
			return err2
		}
	}
	return err
}

type evalResult struct {
	Result struct {
		Type                string          `json:"type"`
		Subtype             string          `json:"subtype"`
		Value               json.RawMessage `json:"value"`
		UnserializableValue string          `json:"unserializableValue"` // NaN, Infinity, 10n
		ObjectID            string          `json:"objectId"`
	} `json:"result"`
	ExceptionDetails *struct {
		Text      string `json:"text"`
		Exception *struct {
			Description string          `json:"description"`
			Value       json.RawMessage `json:"value"` // a thrown string, number or null
		} `json:"exception"`
	} `json:"exceptionDetails"`
}

func (r *evalResult) err() error {
	d := r.ExceptionDetails
	if d == nil {
		return nil
	}
	msg := d.Text
	if d.Exception != nil && d.Exception.Description != "" {
		msg = d.Exception.Description
	} else if d.Exception != nil && len(d.Exception.Value) > 0 {
		// throw 'text' and throw 42 have a value but no description.
		var str string
		if json.Unmarshal(d.Exception.Value, &str) == nil {
			msg = msg + ": " + str
		} else {
			msg = msg + ": " + string(d.Exception.Value)
		}
	}
	return fmt.Errorf("script error: %s", firstLine(msg))
}

// plainValueFn turns what a script returned into JSON that says something: functions, symbols
// and DOM nodes become short strings instead of {}.
const plainValueFn = `function() { 'use strict'; var v = this, t = typeof v;
  if (t === 'function' || t === 'symbol' || t === 'bigint') return String(v);
  if (typeof Node === 'function' && v instanceof Node) return '<' + String(v.nodeName).toLowerCase() + '>';
  return v }`

func (s *session) evalOnce(ctx context.Context, p *page, expression string, repl bool, out any) (err error) {
	parent := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, evalTimeout)
		defer cancel()
	}
	defer func() {
		// The script's own limit ran out while the caller was still waiting.
		if err != nil && ctx.Err() != nil && parent.Err() == nil {
			err = fmt.Errorf("the script did not finish within %s (a promise that never settles?)", evalTimeout)
		}
	}()
	sid := s.sessionOf(p)
	if repl {
		// Free the remote objects (results, promises, exceptions) however this ends.
		defer func() {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
			defer cancel()
			_ = s.conn.Call(rctx, sid, "Runtime.releaseObjectGroup", map[string]any{"objectGroup": "adf-eval"}, nil)
		}()
	}
	var r evalResult
	if err := s.conn.Call(ctx, sid, "Runtime.evaluate", evalParams(expression, repl), &r); err != nil {
		return err
	}
	if err := r.err(); err != nil {
		return err
	}
	if id := r.Result.ObjectID; repl && id != "" {
		// Turn the remote object into a value, awaiting it first when it is a promise.
		var v evalResult
		var err error
		if r.Result.Subtype == "promise" {
			err = s.conn.Call(ctx, sid, "Runtime.awaitPromise", map[string]any{"promiseObjectId": id, "returnByValue": true}, &v)
		} else {
			err = s.conn.Call(ctx, sid, "Runtime.callFunctionOn", map[string]any{
				"objectId": id, "functionDeclaration": plainValueFn, "returnByValue": true}, &v)
		}
		if err != nil {
			return err
		}
		if err := v.err(); err != nil {
			return err
		}
		r = v
	}
	if out == nil {
		return nil
	}
	if u := r.Result.UnserializableValue; u != "" {
		// NaN, Infinity and BigInts have no JSON form: say what they are.
		q, _ := json.Marshal(u)
		r.Result.Value = q
	}
	if r.Result.Type == "undefined" || len(r.Result.Value) == 0 {
		r.Result.Value = json.RawMessage("null")
	}
	if raw, ok := out.(*json.RawMessage); ok {
		*raw = r.Result.Value
		return nil
	}
	return json.Unmarshal(r.Result.Value, out)
}

// run calls one of the page scripts with args. A result with an error field is an error.
func (s *session) run(ctx context.Context, p *page, src string, args any, out any) error {
	a, err := json.Marshal(args)
	if err != nil {
		return err
	}
	var raw json.RawMessage
	if err := s.eval(ctx, p, "("+strings.TrimSpace(src)+")("+string(a)+")", &raw); err != nil {
		return err
	}
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Error != "" {
		return fmt.Errorf("%w: %s", ErrBadInput, e.Error)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// refresh reads the tab's current URL and title from the page itself.
func (s *session) refresh(ctx context.Context, p *page) Tab {
	var info struct {
		URL   string `json:"url"`
		Title string `json:"title"`
	}
	if s.eval(ctx, p, "({url: location.href, title: document.title})", &info) == nil {
		s.mu.Lock()
		p.url, p.title = info.URL, info.Title
		s.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tabLocked(p)
}

// Tabs lists the tabs in desktop's browser.
func (m *Manager) Tabs(ctx context.Context, desktop string) ([]Tab, error) {
	s, err := m.session(ctx, desktop)
	if err != nil {
		return nil, err
	}
	var infos struct {
		TargetInfos []targetInfo `json:"targetInfos"`
	}
	if err := s.conn.Call(ctx, "", "Target.getTargets", nil, &infos); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Tab{}
	for _, info := range infos.TargetInfos {
		if info.Type != "page" {
			continue
		}
		p := s.pageLocked(info)
		p.url, p.title = info.URL, info.Title
		out = append(out, s.tabLocked(p))
	}
	return out, nil
}

// Contexts lists the desktop's browser contexts, the default one first.
func (m *Manager) Contexts(ctx context.Context, desktop string) ([]Context, error) {
	if _, err := m.Tabs(ctx, desktop); err != nil { // counts tabs from a fresh list
		return nil, err
	}
	s, err := m.session(ctx, desktop)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := map[string]int{}
	for _, p := range s.pages {
		counts[s.contextName(p.contextID)]++
	}
	out := []Context{{ID: DefaultContext, Tabs: counts[DefaultContext]}}
	for id, bc := range s.contexts {
		out = append(out, Context{ID: shortID(id), Proxy: bc.proxy, Tabs: counts[shortID(id)]})
	}
	return out, nil
}

// proxySettings parses a proxy URL into Chromium's proxy server form and credentials.
func proxySettings(raw string) (server, shown, user, pass string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", "", "", nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", "", "", "", fmt.Errorf("%w: proxy %q is not a URL such as http://user:pass@host:port", ErrBadInput, raw)
	}
	switch u.Scheme {
	case "http", "https", "socks4", "socks5":
	case "socks5h":
		u.Scheme = "socks5"
	default:
		return "", "", "", "", fmt.Errorf("%w: proxy scheme %q (want http, https, socks4 or socks5)", ErrBadInput, u.Scheme)
	}
	if u.Port() == "" {
		return "", "", "", "", fmt.Errorf("%w: proxy %q needs a port", ErrBadInput, raw)
	}
	if u.User != nil {
		user = u.User.Username()
		pass, _ = u.User.Password()
		if strings.HasPrefix(u.Scheme, "socks") {
			return "", "", "", "", fmt.Errorf("%w: Chromium cannot sign in to SOCKS proxies; use an http:// proxy URL for %s", ErrBadInput, u.Host)
		}
	}
	server = u.Scheme + "://" + u.Host
	shown = server
	if user != "" {
		shown = u.Scheme + "://" + user + "@" + u.Host
	}
	return server, shown, user, pass, nil
}

// NewContext creates an isolated context in desktop's browser.
func (m *Manager) NewContext(ctx context.Context, desktop string, req ContextRequest) (Context, error) {
	s, err := m.session(ctx, desktop)
	if err != nil {
		return Context{}, err
	}
	bc, err := s.newContext(ctx, req, false)
	if err != nil {
		return Context{}, err
	}
	return Context{ID: shortID(bc.id), Proxy: bc.proxy}, nil
}

func (s *session) newContext(ctx context.Context, req ContextRequest, ephemeral bool) (*bcontext, error) {
	server, shown, user, pass, err := proxySettings(req.Proxy)
	if err != nil {
		return nil, err
	}
	var release func()
	if server != "" && s.m.opts.ContextProxy != nil {
		// The desktop routes through the host: the context gets a local route port, and its
		// proxy login never enters the desktop.
		local, rel, err := s.m.opts.ContextProxy(ctx, s.desktop, "ctx-"+randomKey(), strings.TrimSpace(req.Proxy))
		if err != nil {
			return nil, err
		}
		if local != "" {
			server, user, pass, release = local, "", "", rel
		}
	}
	params := map[string]any{"disposeOnDetach": false}
	if server != "" {
		params["proxyServer"] = server
		// Chromium always sends the desktop's own loopback addresses direct, unless the
		// list holds "<-loopback>".
		if req.Bypass != "" {
			params["proxyBypassList"] = req.Bypass
		}
	}
	var r struct {
		BrowserContextID string `json:"browserContextId"`
	}
	if err := s.conn.Call(ctx, "", "Target.createBrowserContext", params, &r); err != nil {
		if release != nil {
			release()
		}
		return nil, err
	}
	bc := &bcontext{id: r.BrowserContextID, proxy: shown, user: user, pass: pass, ephemeral: ephemeral, release: release}
	s.mu.Lock()
	s.contexts[bc.id] = bc
	s.mu.Unlock()
	return bc, nil
}

func (s *session) findContext(id string) (string, error) {
	want := strings.ToLower(strings.TrimSpace(id))
	if want == "" || want == DefaultContext {
		return "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []string
	for cid := range s.contexts {
		if strings.HasPrefix(strings.ToLower(cid), want) {
			found = append(found, cid)
		}
	}
	switch len(found) {
	case 0:
		return "", fmt.Errorf("%w %q in %s", ErrNoContext, id, s.desktop)
	case 1:
		return found[0], nil
	}
	return "", fmt.Errorf("%w: context ID %q is ambiguous", ErrBadInput, id)
}

// CloseContext closes a context and every tab in it.
func (m *Manager) CloseContext(ctx context.Context, desktop, id string) error {
	s, err := m.session(ctx, desktop)
	if err != nil {
		return err
	}
	cid, err := s.findContext(id)
	if err != nil {
		return err
	}
	if cid == "" {
		return fmt.Errorf("%w: the default context cannot be closed; close its tabs instead", ErrBadInput)
	}
	return s.disposeContext(ctx, cid)
}

func (s *session) disposeContext(ctx context.Context, cid string) error {
	err := s.conn.Call(ctx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": cid}, nil)
	s.mu.Lock()
	if bc := s.contexts[cid]; bc != nil && bc.release != nil {
		defer bc.release()
	}
	delete(s.contexts, cid)
	if err == nil {
		s.disposed[cid] = true // only a context that is really gone; a live one keeps its pages
	}
	for id, p := range s.pages {
		if p.contextID == cid {
			delete(s.pages, id)
		}
	}
	s.mu.Unlock()
	return err
}

func timeoutOr(ms int, d time.Duration) time.Duration {
	if ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return d
}

// Open opens a tab, in a new window so it renders and runs at full speed alongside the
// others, and loads req.URL in it.
func (m *Manager) Open(ctx context.Context, desktop string, req OpenRequest) (Tab, error) {
	s, err := m.session(ctx, desktop)
	if err != nil {
		return Tab{}, err
	}
	cid, err := s.findContext(req.Context)
	if err != nil {
		return Tab{}, err
	}
	if req.NewContext != nil {
		if req.Context != "" {
			return Tab{}, fmt.Errorf("%w: give context or new_context, not both", ErrBadInput)
		}
		bc, err := s.newContext(ctx, *req.NewContext, true)
		if err != nil {
			return Tab{}, err
		}
		cid = bc.id
	}
	p, err := s.createPage(ctx, cid)
	if err != nil {
		if req.NewContext != nil {
			_ = s.disposeContext(context.WithoutCancel(ctx), cid)
		}
		return Tab{}, err
	}
	if req.URL == "" {
		return s.refresh(ctx, p), nil
	}
	p.act.Lock()
	defer p.act.Unlock()
	if err := s.navigate(ctx, p, req.URL, req.Wait, timeoutOr(req.TimeoutMS, 30*time.Second)); err != nil {
		return s.refresh(ctx, p), err
	}
	return s.refresh(ctx, p), nil
}

func (s *session) createPage(ctx context.Context, cid string) (*page, error) {
	params := map[string]any{"url": "about:blank", "newWindow": true}
	if cid != "" {
		params["browserContextId"] = cid
	}
	var r struct {
		TargetID string `json:"targetId"`
	}
	if err := s.conn.Call(ctx, "", "Target.createTarget", params, &r); err != nil {
		return nil, err
	}
	s.mu.Lock()
	p := s.pageLocked(targetInfo{TargetID: r.TargetID, Type: "page", BrowserContextID: cid})
	s.mu.Unlock()
	select {
	case <-p.ready:
		return p, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(10 * time.Second):
		return nil, errors.New("the new tab was not attached within 10 s")
	}
}

// CloseTab closes a tab, and its context too when the tab opened one for itself.
func (m *Manager) CloseTab(ctx context.Context, desktop, tab string) error {
	s, err := m.session(ctx, desktop)
	if err != nil {
		return err
	}
	p, err := s.find(ctx, tab)
	if err != nil {
		return err
	}
	return s.closePage(ctx, p)
}

func (s *session) closePage(ctx context.Context, p *page) error {
	err := s.conn.Call(ctx, "", "Target.closeTarget", map[string]any{"targetId": p.targetID}, nil)
	s.mu.Lock()
	delete(s.pages, p.targetID)
	bc := s.contexts[p.contextID]
	left := 0
	for _, q := range s.pages {
		if q.contextID == p.contextID {
			left++
		}
	}
	s.mu.Unlock()
	if bc != nil && bc.ephemeral && left == 0 {
		if derr := s.disposeContext(ctx, bc.id); err == nil {
			err = derr
		}
	}
	return err
}

func normalizeURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("%w: url is empty", ErrBadInput)
	}
	if strings.HasPrefix(raw, "about:") || strings.HasPrefix(raw, "data:") || strings.HasPrefix(raw, "chrome:") ||
		strings.HasPrefix(raw, "file:") {
		return raw, nil
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%w: %q is not a URL", ErrBadInput, raw)
	}
	return u.String(), nil
}

var lifecycleName = map[string]string{
	"": "load", WaitLoad: "load", WaitDOM: "DOMContentLoaded", WaitNetworkIdle: "networkIdle",
}

// navigate loads rawURL in p and waits as asked. p.act must be held.
func (s *session) navigate(ctx context.Context, p *page, rawURL, wait string, timeout time.Duration) error {
	u, err := normalizeURL(rawURL)
	if err != nil {
		return err
	}
	name, ok := lifecycleName[wait]
	if !ok && wait != WaitNone {
		return fmt.Errorf("%w: wait %q (want load, domcontentloaded, networkidle or none)", ErrBadInput, wait)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	sid := s.sessionOf(p)
	events := s.lifecycle(sid, p.targetID)
	defer events.stop()
	var r struct {
		LoaderID  string `json:"loaderId"`
		ErrorText string `json:"errorText"`
	}
	if err := s.conn.Call(ctx, sid, "Page.navigate", map[string]any{"url": u}, &r); err != nil {
		return err
	}
	if r.ErrorText != "" {
		return fmt.Errorf("load %s: %s", u, r.ErrorText)
	}
	if wait == WaitNone || r.LoaderID == "" { // a same-document navigation has no loader
		return nil
	}
	return events.wait(ctx, r.LoaderID, name)
}

// lifecycleEvents collects a page's main-frame lifecycle events.
type lifecycleEvents struct {
	ch   chan [2]string // loader ID, event name
	stop func()
}

func (s *session) lifecycle(sessionID, frameID string) *lifecycleEvents {
	le := &lifecycleEvents{ch: make(chan [2]string, 256)}
	le.stop = s.conn.Subscribe(func(ev cdp.Event) {
		if ev.SessionID != sessionID || ev.Method != "Page.lifecycleEvent" {
			return
		}
		var e struct {
			FrameID  string `json:"frameId"`
			LoaderID string `json:"loaderId"`
			Name     string `json:"name"`
		}
		if json.Unmarshal(ev.Params, &e) == nil && e.FrameID == frameID {
			select {
			case le.ch <- [2]string{e.LoaderID, e.Name}:
			default:
			}
		}
	})
	return le
}

func (le *lifecycleEvents) wait(ctx context.Context, loaderID, name string) error {
	for {
		select {
		case e := <-le.ch:
			if (loaderID == "" || e[0] == loaderID) && e[1] == name {
				return nil
			}
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("the page did not reach %s in time (pass wait: none or a longer timeout_ms)", name)
			}
			return ctx.Err()
		}
	}
}

// Navigate loads a URL in a tab.
func (m *Manager) Navigate(ctx context.Context, desktop, tab string, req NavigateRequest) (Tab, error) {
	s, p, err := m.page(ctx, desktop, tab)
	if err != nil {
		return Tab{}, err
	}
	p.act.Lock()
	defer p.act.Unlock()
	err = s.navigate(ctx, p, req.URL, req.Wait, timeoutOr(req.TimeoutMS, 30*time.Second))
	return s.refresh(ctx, p), err
}

func (m *Manager) page(ctx context.Context, desktop, tab string) (*session, *page, error) {
	s, err := m.session(ctx, desktop)
	if err != nil {
		return nil, nil, err
	}
	p, err := s.find(ctx, tab)
	if err != nil {
		return nil, nil, err
	}
	return s, p, nil
}

// Snapshot describes a tab as text with element refs.
func (m *Manager) Snapshot(ctx context.Context, desktop, tab string, req SnapshotRequest) (Snapshot, error) {
	s, p, err := m.page(ctx, desktop, tab)
	if err != nil {
		return Snapshot{}, err
	}
	p.act.Lock()
	defer p.act.Unlock()
	return s.snapshot(ctx, p, req)
}

func (s *session) snapshot(ctx context.Context, p *page, req SnapshotRequest) (Snapshot, error) {
	var r struct {
		Text      string `json:"text"`
		Refs      int    `json:"refs"`
		Truncated bool   `json:"truncated"`
	}
	args := map[string]any{"maxChars": req.MaxChars, "interactiveOnly": req.InteractiveOnly, "root": req.Root}
	if err := s.run(ctx, p, jsSnapshot, args, &r); err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Tab: s.refresh(ctx, p), Text: r.Text, Refs: r.Refs, Truncated: r.Truncated}, nil
}

// Extract pulls content from a tab.
func (m *Manager) Extract(ctx context.Context, desktop, tab string, req ExtractRequest) (ExtractResult, error) {
	s, p, err := m.page(ctx, desktop, tab)
	if err != nil {
		return ExtractResult{}, err
	}
	p.act.Lock()
	defer p.act.Unlock()
	return s.extract(ctx, p, req)
}

func (s *session) extract(ctx context.Context, p *page, req ExtractRequest) (ExtractResult, error) {
	var r struct {
		Data json.RawMessage `json:"data"`
	}
	args := map[string]any{"format": req.Format, "selector": req.Selector, "fields": req.Fields, "maxChars": req.MaxChars}
	if err := s.run(ctx, p, jsExtract, args, &r); err != nil {
		return ExtractResult{}, err
	}
	if len(r.Data) == 0 {
		r.Data = json.RawMessage("null")
	}
	return ExtractResult{Tab: s.refresh(ctx, p), Data: r.Data}, nil
}

// Eval runs a JavaScript expression in a tab and returns its value as JSON. Promises are
// awaited.
func (m *Manager) Eval(ctx context.Context, desktop, tab, expression string) (json.RawMessage, error) {
	s, p, err := m.page(ctx, desktop, tab)
	if err != nil {
		return nil, err
	}
	p.act.Lock()
	defer p.act.Unlock()
	var raw json.RawMessage
	err = s.eval(ctx, p, expression, &raw)
	return raw, err
}

// Screenshot captures a tab as PNG or JPEG.
func (m *Manager) Screenshot(ctx context.Context, desktop, tab string, req ScreenshotRequest) ([]byte, error) {
	s, p, err := m.page(ctx, desktop, tab)
	if err != nil {
		return nil, err
	}
	p.act.Lock()
	defer p.act.Unlock()
	return s.screenshot(ctx, p, req)
}

func (s *session) screenshot(ctx context.Context, p *page, req ScreenshotRequest) ([]byte, error) {
	format := req.Format
	switch format {
	case "", "png":
		format = "png"
	case "jpeg", "jpg":
		format = "jpeg"
	default:
		return nil, fmt.Errorf("%w: format %q (want png or jpeg)", ErrBadInput, req.Format)
	}
	params := map[string]any{"format": format}
	if format == "jpeg" {
		q := req.Quality
		if q == 0 {
			q = 80
		}
		params["quality"] = q
	}
	sid := s.sessionOf(p)
	if req.FullPage {
		var lm struct {
			CSSContentSize struct {
				Width  float64 `json:"width"`
				Height float64 `json:"height"`
			} `json:"cssContentSize"`
		}
		if err := s.conn.Call(ctx, sid, "Page.getLayoutMetrics", nil, &lm); err != nil {
			return nil, err
		}
		h := min(lm.CSSContentSize.Height, 16384) // Chromium's texture limit
		params["captureBeyondViewport"] = true
		params["clip"] = map[string]any{"x": 0, "y": 0, "width": lm.CSSContentSize.Width, "height": h, "scale": 1}
	}
	var r struct {
		Data string `json:"data"`
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := s.conn.Call(cctx, sid, "Page.captureScreenshot", params, &r)
	cancel()
	if err != nil && ctx.Err() == nil {
		// A window that is not painting cannot be captured; bring it forward and retry.
		_ = s.conn.Call(ctx, sid, "Page.bringToFront", nil, nil)
		err = s.conn.Call(ctx, sid, "Page.captureScreenshot", params, &r)
	}
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(r.Data)
}

// DialDevTools opens a raw connection to desktop's DevTools port, starting Chromium if
// needed, for clients such as Playwright that speak the protocol themselves.
func (m *Manager) DialDevTools(ctx context.Context, desktop string) (net.Conn, error) {
	if _, err := m.session(ctx, desktop); err != nil {
		return nil, err
	}
	return m.opts.Dial(ctx, desktop, m.addr())
}

// DevToolsAddr is the DevTools address as the desktop sees it.
func (m *Manager) DevToolsAddr() string { return m.addr() }

func randomKey() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// releaseAll gives back every route the session's contexts took, for when the browser is
// gone and its contexts with it.
func (s *session) releaseAll() {
	s.mu.Lock()
	var rel []func()
	for id, bc := range s.contexts {
		if bc.release != nil {
			rel = append(rel, bc.release)
		}
		delete(s.contexts, id)
	}
	s.mu.Unlock()
	for _, r := range rel {
		r()
	}
}

// Emulate sets a tab's viewport and preferred colour scheme, for pages that adapt to them.
func (m *Manager) Emulate(ctx context.Context, desktop, tab string, req EmulateRequest) error {
	switch req.ColorScheme {
	case "", "light", "dark":
	default:
		return fmt.Errorf("%w: color_scheme %q (want light, dark or empty)", ErrBadInput, req.ColorScheme)
	}
	if req.Width < 0 || req.Height < 0 || req.Width > 10000 || req.Height > 10000 {
		return fmt.Errorf("%w: viewport %dx%d", ErrBadInput, req.Width, req.Height)
	}
	s, p, err := m.page(ctx, desktop, tab)
	if err != nil {
		return err
	}
	p.act.Lock()
	defer p.act.Unlock()
	sid := s.sessionOf(p)
	if req.Width == 0 && req.Height == 0 {
		if err := s.conn.Call(ctx, sid, "Emulation.clearDeviceMetricsOverride", nil, nil); err != nil {
			return err
		}
	} else {
		scale := req.Scale
		if scale == 0 {
			scale = 1
		}
		params := map[string]any{"width": req.Width, "height": req.Height, "deviceScaleFactor": scale, "mobile": req.Mobile}
		if err := s.conn.Call(ctx, sid, "Emulation.setDeviceMetricsOverride", params, nil); err != nil {
			return err
		}
	}
	features := []map[string]string{{"name": "prefers-color-scheme", "value": req.ColorScheme}}
	return s.conn.Call(ctx, sid, "Emulation.setEmulatedMedia", map[string]any{"features": features}, nil)
}
