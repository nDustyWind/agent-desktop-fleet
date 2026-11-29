package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agent"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentclient"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/browser/browsertest"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
)

// These tests drive a real Chromium (Chrome, Edge or Chromium found on this computer, or
// ADF_TEST_CHROME) in headless mode. They are skipped when there is none.

var (
	chromeOnce sync.Once
	chrome     *browsertest.Browser
	chromeErr  error
)

// sharedChrome starts one headless browser for the package's tests.
func sharedChrome(t *testing.T) string {
	t.Helper()
	bin := browsertest.Find()
	if bin == "" {
		t.Skip("no Chrome, Edge or Chromium found; set ADF_TEST_CHROME to run the browser tests")
	}
	chromeOnce.Do(func() { chrome, chromeErr = browsertest.Start(bin) })
	if chromeErr != nil {
		t.Fatal(chromeErr)
	}
	return chrome.Addr
}

func TestMain(m *testing.M) {
	code := m.Run()
	if chrome != nil {
		chrome.Stop()
	}
	os.Exit(code)
}

// directManager reaches the test browser over plain TCP; the port is the real one.
func directManager(t *testing.T) *Manager {
	addr := sharedChrome(t)
	_, port, _ := net.SplitHostPort(addr)
	var p int
	fmt.Sscan(port, &p)
	m := New(Options{Port: p, Log: t.Logf, Dial: func(ctx context.Context, desktop, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", address)
	}})
	t.Cleanup(m.Close)
	return m
}

const formPage = `<!doctype html><title>Form</title>
<h1>Sign up</h1>
<p>Fill in the form below.</p>
<nav><a href="/next">Next page</a> <a href="/other" target="_blank">Other</a></nav>
<form onsubmit="event.preventDefault(); document.getElementById('out').textContent = 'sent ' + this.email.value + ' ' + this.plan.value + ' ' + this.terms.checked">
  <label>Email <input name="email" placeholder="you@example.com"></label>
  <label for="plan">Plan</label>
  <select id="plan" name="plan"><option value="free">Free</option><option value="pro">Pro</option></select>
  <label><input type="checkbox" name="terms"> I agree</label>
  <button type="submit">Send</button>
</form>
<div id="out"></div>
<div style="cursor:pointer" onclick="this.textContent='clicked'">Fancy button</div>
<input id="keys" aria-label="Keys">
<table><tr><th>Name</th><th>Price</th></tr>
<tr class="row"><td class="n">Apple</td><td class="p">1.20</td></tr>
<tr class="row"><td class="n">Pear</td><td class="p">0.90</td></tr></table>
<ul><li><a href="/a">First</a></li><li><a href="https://example.com/b">Second</a></li></ul>
<div style="height:3000px"></div><p id="bottom">The end</p>`

func site(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/":
			io.WriteString(w, formPage)
		case "/next":
			io.WriteString(w, `<!doctype html><title>Next</title><h1>Second page</h1>`)
		case "/other":
			io.WriteString(w, `<!doctype html><title>Other</title><p>Opened in a new tab</p>`)
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `<title>Not found</title>`)
		default:
			fmt.Fprintf(w, `<!doctype html><title>Page %s</title><h1>Item %s</h1><p class="v">value of %s</p>`, r.URL.Path, r.URL.Path, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func refOf(t *testing.T, snap, prefix string) string {
	t.Helper()
	for _, line := range strings.Split(snap, "\n") {
		if strings.Contains(strings.TrimSpace(line), prefix) {
			if i := strings.Index(line, "[ref="); i >= 0 {
				return line[i+5 : i+5+strings.Index(line[i+5:], "]")]
			}
		}
	}
	t.Fatalf("no ref for %q in snapshot:\n%s", prefix, snap)
	return ""
}

func TestSnapshotActAndExtract(t *testing.T) {
	m := directManager(t)
	srv := site(t)
	ctx := context.Background()

	tab, err := m.Open(ctx, "d", OpenRequest{URL: srv.URL + "/", NewContext: &ContextRequest{}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.CloseTab(ctx, "d", tab.ID)
	if tab.Title != "Form" || tab.Context == DefaultContext {
		t.Fatalf("tab = %+v", tab)
	}
	snap, err := m.Snapshot(ctx, "d", tab.ID, SnapshotRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`heading "Sign up" [level=1]`, `text: "Fill in the form below."`, `link "Next page"`,
		`textbox "Email"`, `combobox "Plan"`, `checkbox "I agree"`, `button "Send"`, `clickable "Fancy button"`, `-> /next`} {
		if !strings.Contains(snap.Text, want) {
			t.Errorf("snapshot lacks %q:\n%s", want, snap.Text)
		}
	}

	act := func(req ActRequest) ActResult {
		t.Helper()
		res, err := m.Act(ctx, "d", tab.ID, req)
		if err != nil {
			t.Fatalf("%s: %v", req.Action, err)
		}
		return res
	}
	act(ActRequest{Action: ActFill, Ref: refOf(t, snap.Text, `textbox "Email"`), Text: "me@example.com"})
	act(ActRequest{Action: ActSelect, Ref: refOf(t, snap.Text, `combobox "Plan"`), Values: []string{"Pro"}})
	act(ActRequest{Action: ActCheck, Ref: refOf(t, snap.Text, `checkbox "I agree"`)})
	act(ActRequest{Action: ActClick, Ref: refOf(t, snap.Text, `button "Send"`)})
	act(ActRequest{Action: ActClick, Ref: refOf(t, snap.Text, `clickable "Fancy button"`)})
	act(ActRequest{Action: ActType, Ref: refOf(t, snap.Text, `textbox "Keys"`), Text: "abc"})
	act(ActRequest{Action: ActPress, Keys: "Backspace Shift+d"})
	res := act(ActRequest{Action: ActWait, Text: "sent me@example.com pro true", Snapshot: true})
	if res.Snapshot == nil || !strings.Contains(res.Snapshot.Text, `clickable "clicked"`) && !strings.Contains(res.Snapshot.Text, `"clicked"`) {
		t.Errorf("the div click did not land:\n%v", res.Snapshot)
	}
	if !strings.Contains(res.Snapshot.Text, `textbox "Keys" [ref=`) || !strings.Contains(res.Snapshot.Text, `value="abD"`) {
		t.Errorf("typing and keys did not land:\n%s", res.Snapshot.Text)
	}

	// Refs stay valid across snapshots of the same document.
	snap2, _ := m.Snapshot(ctx, "d", tab.ID, SnapshotRequest{InteractiveOnly: true})
	if refOf(t, snap2.Text, `button "Send"`) != refOf(t, snap.Text, `button "Send"`) {
		t.Error("a ref changed between snapshots")
	}
	if strings.Contains(snap2.Text, "text:") {
		t.Error("interactive_only snapshot has text lines")
	}

	ex, err := m.Extract(ctx, "d", tab.ID, ExtractRequest{Format: FormatFields, Selector: "tr.row",
		Fields: map[string]string{"name": ".n", "price": ".p"}})
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]string
	if err := json.Unmarshal(ex.Data, &rows); err != nil || len(rows) != 2 || rows[1]["name"] != "Pear" || rows[0]["price"] != "1.20" {
		t.Fatalf("fields = %s, %v", ex.Data, err)
	}
	ex, _ = m.Extract(ctx, "d", tab.ID, ExtractRequest{Format: FormatLinks, Selector: "ul"})
	if !strings.Contains(string(ex.Data), srv.URL+"/a") || !strings.Contains(string(ex.Data), "https://example.com/b") {
		t.Fatalf("links = %s", ex.Data)
	}
	ex, _ = m.Extract(ctx, "d", tab.ID, ExtractRequest{Format: FormatMarkdown})
	var md string
	_ = json.Unmarshal(ex.Data, &md)
	for _, want := range []string{"# Sign up", "[Next page](" + srv.URL + "/next)", "| Name | Price |", "| Apple | 1.20 |", "- [First]("} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q:\n%s", want, md)
		}
	}

	// A target=_blank link opens a tab, reported by the action.
	res = act(ActRequest{Action: ActClick, Ref: refOf(t, snap.Text, `link "Other"`)})
	if len(res.Opened) != 1 {
		t.Fatalf("opened = %+v", res.Opened)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		ex, err := m.Extract(ctx, "d", res.Opened[0].ID, ExtractRequest{})
		if err == nil && strings.Contains(string(ex.Data), "Opened in a new tab") {
			if ex.Tab.Context != tab.Context {
				t.Errorf("the new tab is in context %s, want %s", ex.Tab.Context, tab.Context)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("new tab content: %v %v", ex, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = m.CloseTab(ctx, "d", res.Opened[0].ID)

	// A link navigates, and back returns.
	res = act(ActRequest{Action: ActClick, Ref: refOf(t, snap.Text, `link "Next page"`)})
	if !res.Navigated || res.Tab.Title != "Next" {
		t.Fatalf("after clicking a link: %+v", res)
	}
	if _, err := m.Act(ctx, "d", tab.ID, ActRequest{Action: ActClick, Ref: refOf(t, snap.Text, `button "Send"`)}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("a ref from the previous page must be refused: %v", err)
	}
	res = act(ActRequest{Action: ActBack})
	if res.Tab.Title != "Form" {
		t.Fatalf("after back: %+v", res.Tab)
	}

	png, err := m.Screenshot(ctx, "d", tab.ID, ScreenshotRequest{})
	if err != nil || !strings.HasPrefix(string(png), "\x89PNG") {
		t.Fatalf("screenshot: %v", err)
	}
	full, err := m.Screenshot(ctx, "d", tab.ID, ScreenshotRequest{FullPage: true, Format: "jpeg"})
	if err != nil || len(full) < 100 || full[0] != 0xFF {
		t.Fatalf("full page screenshot: %v", err)
	}

	v, err := m.Eval(ctx, "d", tab.ID, "Promise.resolve(6 * 7)")
	if err != nil || string(v) != "42" {
		t.Fatalf("eval = %s, %v", v, err)
	}
	if _, err := m.Eval(ctx, "d", tab.ID, "throw new Error('boom')"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("eval error = %v", err)
	}
}

func TestContextsAreIsolated(t *testing.T) {
	m := directManager(t)
	srv := site(t)
	ctx := context.Background()
	a, err := m.NewContext(ctx, "d", ContextRequest{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := m.NewContext(ctx, "d", ContextRequest{})
	defer m.CloseContext(ctx, "d", a.ID)
	defer m.CloseContext(ctx, "d", b.ID)
	ta, err := m.Open(ctx, "d", OpenRequest{URL: srv.URL + "/x", Context: a.ID})
	if err != nil {
		t.Fatal(err)
	}
	tb, _ := m.Open(ctx, "d", OpenRequest{URL: srv.URL + "/x", Context: b.ID})
	if _, err := m.Eval(ctx, "d", ta.ID, "document.cookie = 'who=a'; localStorage.setItem('k', 'a')"); err != nil {
		t.Fatal(err)
	}
	v, _ := m.Eval(ctx, "d", tb.ID, "document.cookie + '|' + localStorage.getItem('k')")
	if string(v) != `"|null"` {
		t.Fatalf("context b sees %s", v)
	}
	v, _ = m.Eval(ctx, "d", ta.ID, "document.cookie")
	if string(v) != `"who=a"` {
		t.Fatalf("context a sees %s", v)
	}
	list, err := m.Contexts(ctx, "d")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, c := range list {
		if (c.ID == a.ID || c.ID == b.ID) && c.Tabs == 1 {
			found++
		}
	}
	if found != 2 || list[0].ID != DefaultContext {
		t.Fatalf("contexts = %+v", list)
	}
	if err := m.CloseContext(ctx, "d", a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Snapshot(ctx, "d", ta.ID, SnapshotRequest{}); !errors.Is(err, ErrNoTab) {
		t.Fatalf("a tab of a closed context = %v", err)
	}
	// Chromium still reports the closed context's tab for a moment; that must not bring the
	// context back as one made by another client.
	for i := 0; i < 8; i++ {
		time.Sleep(100 * time.Millisecond)
		list, err := m.Contexts(ctx, "d")
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range list {
			if c.ID == a.ID {
				t.Fatalf("closed context %s is listed again: %+v", a.ID, list)
			}
		}
	}
}

// authProxy is an HTTP proxy that wants user:secret and sends every request to target,
// whatever its host, so a page on an unresolvable host loads only through it.
func authProxy(t *testing.T, target string) (proxyURL string, hits *atomic.Int32) {
	t.Helper()
	hits = &atomic.Int32{}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:secret"))
	tu, _ := url.Parse(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != want {
			w.Header().Set("Proxy-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		hits.Add(1)
		if r.Method == http.MethodConnect {
			http.Error(w, "no tunnels here", http.StatusMethodNotAllowed)
			return
		}
		out, err := http.NewRequest(r.Method, "http://"+tu.Host+r.URL.Path, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		res, err := http.DefaultTransport.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer res.Body.Close()
		for k, v := range res.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(res.StatusCode)
		_, _ = io.Copy(w, res.Body)
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return "http://user:secret@" + u.Host, hits
}

func TestContextProxyWithCredentials(t *testing.T) {
	m := directManager(t)
	srv := site(t)
	ctx := context.Background()
	proxy, hits := authProxy(t, srv.URL)
	tab, err := m.Open(ctx, "d", OpenRequest{URL: "http://shop.adf-test.invalid/item7", NewContext: &ContextRequest{Proxy: proxy}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.CloseTab(ctx, "d", tab.ID)
	if tab.Title != "Page /item7" || hits.Load() == 0 {
		t.Fatalf("through the proxy: tab %+v, %d proxied requests", tab, hits.Load())
	}
	list, _ := m.Contexts(ctx, "d")
	for _, c := range list {
		if strings.Contains(c.Proxy, "secret") {
			t.Fatalf("a context listing shows the proxy password: %+v", c)
		}
	}

	// Wrong credentials fail instead of looping.
	bad := strings.Replace(proxy, "secret", "wrong", 1)
	tab2, err := m.Open(ctx, "d", OpenRequest{URL: "http://shop.adf-test.invalid/x", NewContext: &ContextRequest{Proxy: bad}, TimeoutMS: 10000})
	if err == nil && tab2.Title == "Page /x" {
		t.Fatal("wrong proxy credentials loaded the page")
	}
	if tab2.ID != "" {
		_ = m.CloseTab(ctx, "d", tab2.ID)
	}
}

func TestRunFansOutAcrossTabs(t *testing.T) {
	m := directManager(t)
	srv := site(t)
	var urls []string
	for i := range 12 {
		urls = append(urls, fmt.Sprintf("%s/item%d", srv.URL, i))
	}
	urls = append(urls, srv.URL+"/missing")
	retries := 0
	var mu sync.Mutex
	var progressLines []string
	ctx := fleet.WithProgress(context.Background(), func(msg string) {
		mu.Lock()
		progressLines = append(progressLines, msg)
		mu.Unlock()
	})
	res, err := m.Run(ctx, RunRequest{Desktops: []string{"d"}, URLs: urls, Concurrency: 4, Retries: &retries,
		Extract: &ExtractRequest{Format: FormatFields, Selector: "body", Fields: map[string]string{"h": "h1", "v": ".v"}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.OK != 12 || res.Failed != 1 || len(res.Items) != 13 {
		t.Fatalf("run = ok %d failed %d", res.OK, res.Failed)
	}
	for i, it := range res.Items[:12] {
		want := fmt.Sprintf("Item /item%d", i)
		if !it.OK || it.Status != 200 || !strings.Contains(string(it.Data), want) {
			t.Errorf("item %d = %+v", i, it)
		}
	}
	if miss := res.Items[12]; miss.OK || miss.Status != 404 || !strings.Contains(miss.Error, "404") {
		t.Errorf("missing = %+v", miss)
	}
	if len(progressLines) != 13 {
		t.Errorf("progress lines = %d", len(progressLines))
	}
	// Every URL had its own context, and all were closed.
	list, _ := m.Contexts(context.Background(), "d")
	for _, c := range list {
		if c.ID != DefaultContext && c.Tabs > 0 {
			t.Errorf("context left open: %+v", c)
		}
	}
}

func TestThroughTheAgentTunnel(t *testing.T) {
	addr := sharedChrome(t)
	// A real agent on pipes, dialing the browser for the host, as it does in a desktop.
	h2aR, h2aW := io.Pipe()
	a2hR, a2hW := io.Pipe()
	go func() {
		_ = agent.Serve(context.Background(), h2aR, a2hW, agent.Options{Capture: blank{}, Exec: noExec})
		_ = a2hW.Close()
	}()
	c, err := agentclient.Connect(context.Background(), rwc{a2hR, h2aW}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, port, _ := net.SplitHostPort(addr)
	var p int
	fmt.Sscan(port, &p)
	m := New(Options{Port: p, Dial: func(ctx context.Context, desktop, address string) (net.Conn, error) {
		return c.Dial(ctx, address)
	}})
	defer m.Close()
	srv := site(t)
	tab, err := m.Open(context.Background(), "d", OpenRequest{URL: srv.URL + "/", NewContext: &ContextRequest{}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.CloseTab(context.Background(), "d", tab.ID)
	snap, err := m.Snapshot(context.Background(), "d", tab.ID, SnapshotRequest{})
	if err != nil || !strings.Contains(snap.Text, `button "Send"`) {
		t.Fatalf("snapshot through the tunnel: %v\n%s", err, snap.Text)
	}
	png, err := m.Screenshot(context.Background(), "d", tab.ID, ScreenshotRequest{FullPage: true})
	if err != nil || len(png) < 1000 {
		t.Fatalf("full-page screenshot through the tunnel: %d bytes, %v", len(png), err)
	}
}

func TestStartsChromiumWhenItIsNotRunning(t *testing.T) {
	var calls []string
	var mu sync.Mutex
	up := false
	addr := sharedChrome(t)
	_, port, _ := net.SplitHostPort(addr)
	var p int
	fmt.Sscan(port, &p)
	m := New(Options{Port: p,
		Dial: func(ctx context.Context, desktop, address string) (net.Conn, error) {
			mu.Lock()
			defer mu.Unlock()
			if !up {
				return nil, errors.New("connection refused")
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", address)
		},
		Exec: func(ctx context.Context, desktop string, stdin io.Reader, argv ...string) ([]byte, error) {
			b, _ := io.ReadAll(stdin)
			mu.Lock()
			defer mu.Unlock()
			script := string(b)
			switch {
			case strings.Contains(script, "apt-get install"):
				calls = append(calls, "install")
				return []byte("installed"), nil
			case strings.Contains(script, "remote-debugging-port"):
				calls = append(calls, "start")
				if len(calls) == 1 {
					return nil, exitErr(exitNotInstalled)
				}
				up = true
				return []byte("started"), nil
			}
			return nil, fmt.Errorf("unexpected script %q", script)
		}})
	defer m.Close()
	if _, err := m.Tabs(context.Background(), "d"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, ",") != "start,install,start" {
		t.Fatalf("calls = %v", calls)
	}
}

type exitErr int

func (e exitErr) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitErr) ExitCode() int { return int(e) }

func TestParseKeys(t *testing.T) {
	cs, err := parseKeys("Control+Shift+a Enter F5 tab")
	if err != nil || len(cs) != 4 || cs[0].mods != 10 || cs[0].key.code != "KeyA" || cs[1].key.keyCode != 13 ||
		cs[2].key.keyCode != 116 || cs[3].key.key != "Tab" {
		t.Fatalf("parseKeys = %+v, %v", cs, err)
	}
	if _, err := parseKeys("Foo+a"); !errors.Is(err, ErrBadInput) {
		t.Fatalf("bad modifier: %v", err)
	}
	if _, err := parseKeys("NotAKey"); !errors.Is(err, ErrBadInput) {
		t.Fatalf("bad key: %v", err)
	}
}

func TestProxySettings(t *testing.T) {
	for _, tc := range []struct{ in, server, shown, user, pass, err string }{
		{in: "http://u:p@host:8080", server: "http://host:8080", shown: "http://u@host:8080", user: "u", pass: "p"},
		{in: "host:3128", server: "http://host:3128", shown: "http://host:3128"},
		{in: "socks5h://h:1080", server: "socks5://h:1080", shown: "socks5://h:1080"},
		{in: "socks5://u:p@h:1080", err: "cannot sign in"},
		{in: "ftp://h:21", err: "scheme"},
		{in: "http://host", err: "port"},
	} {
		server, shown, user, pass, err := proxySettings(tc.in)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: err = %v, want %q", tc.in, err, tc.err)
			}
			continue
		}
		if err != nil || server != tc.server || shown != tc.shown || user != tc.user || pass != tc.pass {
			t.Errorf("%s = %q %q %q %q %v", tc.in, server, shown, user, pass, err)
		}
	}
}

// Helpers for the tunnel test.

type blank struct{}

func (blank) Capture(context.Context) (image.Image, error) { return nil, errors.New("no screen") }

func noExec(context.Context, []string, []string, []byte) ([]byte, []byte, int, error) {
	return nil, nil, 0, errors.New("no exec in this test")
}

type rwc struct {
	io.Reader
	io.WriteCloser
}

func TestEmulateViewportAndColorScheme(t *testing.T) {
	m := directManager(t)
	srv := site(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tab, err := m.Open(ctx, "d", OpenRequest{URL: srv.URL + "/next"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Emulate(ctx, "d", tab.ID, EmulateRequest{Width: 390, Height: 844, ColorScheme: "dark"}); err != nil {
		t.Fatal(err)
	}
	raw, err := m.Eval(ctx, "d", tab.ID, `[innerWidth, innerHeight, matchMedia("(prefers-color-scheme: dark)").matches].join(" ")`)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `"390 844 true"` {
		t.Fatalf("after emulate: %s", raw)
	}
	if err := m.Emulate(ctx, "d", tab.ID, EmulateRequest{Width: 800, Height: 600, ColorScheme: "light"}); err != nil {
		t.Fatal(err)
	}
	raw, _ = m.Eval(ctx, "d", tab.ID, `[innerWidth, matchMedia("(prefers-color-scheme: light)").matches].join(" ")`)
	if string(raw) != `"800 true"` {
		t.Fatalf("after second emulate: %s", raw)
	}
	if err := m.Emulate(ctx, "d", tab.ID, EmulateRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := m.Emulate(ctx, "d", tab.ID, EmulateRequest{ColorScheme: "sepia"}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("bad scheme: %v", err)
	}
}
