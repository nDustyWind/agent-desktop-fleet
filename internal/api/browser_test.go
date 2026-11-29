package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/browser"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/browser/browsertest"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/mcpserver"
)

// browserDaemon serves the API with a browser manager on a real headless Chromium.
func browserDaemon(t *testing.T) (*httptest.Server, *Client) {
	t.Helper()
	bin := browsertest.Find()
	if bin == "" {
		t.Skip("no Chrome, Edge or Chromium found; set ADF_TEST_CHROME to run the browser tests")
	}
	b, err := browsertest.Start(bin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Stop)
	m := browser.New(browser.Options{Port: b.Port, Dial: func(ctx context.Context, desktop, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", address)
	}})
	t.Cleanup(m.Close)
	srv := httptest.NewServer(NewServer(ServerOptions{Token: "tok", Browser: m}).Handler())
	t.Cleanup(srv.Close)
	return srv, NewClient(srv.URL, "tok")
}

func page(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, `<title>Shop</title><h1>Shop</h1><input aria-label="Search"><button onclick="document.title='searched '+document.querySelector('input').value">Go</button>
<div class="item"><b>Tea</b><i>3</i></div><div class="item"><b>Cake</b><i>5</i></div>`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func ref(t *testing.T, snap, prefix string) string {
	t.Helper()
	for _, line := range strings.Split(snap, "\n") {
		if strings.Contains(line, prefix) {
			if i := strings.Index(line, "[ref="); i >= 0 {
				return line[i+5 : i+5+strings.Index(line[i+5:], "]")]
			}
		}
	}
	t.Fatalf("no %q in %s", prefix, snap)
	return ""
}

func TestBrowserThroughTheAPI(t *testing.T) {
	_, c := browserDaemon(t)
	url := page(t)
	var steps []string
	ctx := fleet.WithProgress(context.Background(), func(m string) { steps = append(steps, m) })

	tab, err := c.Open(ctx, "d", browser.OpenRequest{URL: url, NewContext: &browser.ContextRequest{}})
	if err != nil || tab.Title != "Shop" {
		t.Fatalf("open = %+v, %v", tab, err)
	}
	snap, err := c.Snapshot(ctx, "d", tab.ID, browser.SnapshotRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Act(ctx, "d", tab.ID, browser.ActRequest{Action: "fill", Ref: ref(t, snap.Text, `textbox "Search"`), Text: "tea"}); err != nil {
		t.Fatal(err)
	}
	res, err := c.Act(ctx, "d", tab.ID, browser.ActRequest{Action: "click", Ref: ref(t, snap.Text, `button "Go"`)})
	if err != nil || res.Tab.Title != "searched tea" {
		t.Fatalf("act = %+v, %v", res, err)
	}
	ex, err := c.Extract(ctx, "d", tab.ID, browser.ExtractRequest{Format: "fields", Selector: ".item", Fields: map[string]string{"name": "b", "price": "i"}})
	if err != nil || !strings.Contains(string(ex.Data), `"name":"Cake"`) {
		t.Fatalf("extract = %s, %v", ex.Data, err)
	}
	v, err := c.Eval(ctx, "d", tab.ID, "1 + 1")
	if err != nil || string(v) != "2" {
		t.Fatalf("eval = %s, %v", v, err)
	}
	img, err := c.Screenshot(ctx, "d", tab.ID, browser.ScreenshotRequest{Format: "jpeg"})
	if err != nil || img[0] != 0xFF {
		t.Fatalf("screenshot: %v", err)
	}
	tabs, err := c.Tabs(ctx, "d")
	if err != nil || len(tabs) < 2 {
		t.Fatalf("tabs = %+v, %v", tabs, err)
	}

	// Errors keep their meaning across the API.
	if _, err := c.Snapshot(ctx, "d", "nosuchtab", browser.SnapshotRequest{}); !errors.Is(err, browser.ErrNoTab) {
		t.Fatalf("unknown tab = %v", err)
	}
	if _, err := c.Act(ctx, "d", tab.ID, browser.ActRequest{Action: "fly"}); !errors.Is(err, browser.ErrBadInput) {
		t.Fatalf("unknown action = %v", err)
	}
	if _, err := c.Tabs(ctx, "Bad Name"); !errors.Is(err, fleet.ErrInvalidName) {
		t.Fatalf("bad desktop name = %v", err)
	}

	run, err := c.Run(ctx, browser.RunRequest{Desktops: []string{"d"}, URLs: []string{url + "/1", url + "/2", url + "/3"},
		Extract: &browser.ExtractRequest{Format: "text", Selector: "h1"}})
	if err != nil || run.OK != 3 || !strings.Contains(string(run.Items[2].Data), "Shop") {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if len(steps) < 3 {
		t.Errorf("run progress did not stream: %v", steps)
	}
	if err := c.CloseTab(ctx, "d", tab.ID); err != nil {
		t.Fatal(err)
	}
}

func TestCDPProxyForPlaywright(t *testing.T) {
	srv, c := browserDaemon(t)
	get := func(url string, header string) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res, b
	}
	if res, _ := get(srv.URL+"/v1/desktops/d/cdp/json/version", ""); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without a token: %s", res.Status)
	}
	if res, _ := get(srv.URL+"/v1/desktops/d/cdp/json/version?token=wrong", ""); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("with a wrong token: %s", res.Status)
	}

	// As Playwright does with connectOverCDP: /json/version/ under the endpoint, then the
	// WebSocket it names.
	endpoint := c.CDPURL("d")
	base, query, _ := strings.Cut(endpoint, "?")
	res, body := get(base+"/json/version/?"+query, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/json/version: %s %s", res.Status, body)
	}
	var v struct {
		WS string `json:"webSocketDebuggerUrl"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(srv.URL, "http://")
	if !strings.HasPrefix(v.WS, "ws://"+host+"/v1/desktops/d/cdp/devtools/browser/") || !strings.HasSuffix(v.WS, "?token=tok") {
		t.Fatalf("webSocketDebuggerUrl = %s", v.WS)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, v.WS, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if err := ws.Write(ctx, websocket.MessageText, []byte(`{"id":1,"method":"Browser.getVersion"}`)); err != nil {
		t.Fatal(err)
	}
	_, msg, err := ws.Read(ctx)
	if err != nil || !strings.Contains(string(msg), `"product"`) {
		t.Fatalf("Browser.getVersion through the proxy = %s, %v", msg, err)
	}

	// With the token in a header, the URLs handed out do not carry it.
	_, body = get(srv.URL+"/v1/desktops/d/cdp/json/version", "Bearer tok")
	if strings.Contains(string(body), "token=") {
		t.Fatalf("header clients got the token in URLs: %s", body)
	}
}

func TestBrowserMCPToolsOverTheClient(t *testing.T) {
	_, c := browserDaemon(t)
	url := page(t)
	server := mcpserver.New(nil, mcpserver.Options{Browser: c})
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	call := func(name string, args map[string]any) string {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		var text string
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text += tc.Text
			}
		}
		if res.IsError {
			t.Fatalf("%s: %s", name, text)
		}
		return text
	}
	out := call("browser_open", map[string]any{"desktop": "d", "url": url, "isolated": true})
	if !strings.Contains(out, `button "Go"`) {
		t.Fatalf("browser_open = %s", out)
	}
	tab := strings.Fields(strings.TrimPrefix(out, "tab "))[0]
	call("browser_act", map[string]any{"desktop": "d", "tab": tab, "action": "fill", "ref": ref(t, out, `textbox "Search"`), "text": "cake", "snapshot": false})
	out = call("browser_act", map[string]any{"desktop": "d", "tab": tab, "action": "click", "ref": ref(t, out, `button "Go"`)})
	if !strings.Contains(out, "searched cake") {
		t.Fatalf("browser_act = %s", out)
	}
	out = call("browser_extract", map[string]any{"desktop": "d", "tab": tab, "format": "markdown"})
	if !strings.Contains(out, "# Shop") {
		t.Fatalf("browser_extract = %s", out)
	}
	out = call("browser_run", map[string]any{"desktops": []string{"d"}, "urls": []string{url + "/a", url + "/b"}})
	if !strings.Contains(out, "2 ok, 0 failed") {
		t.Fatalf("browser_run = %s", out)
	}
	call("browser_close", map[string]any{"desktop": "d", "tab": tab})
}

// A page that does not finish loading in time is an error, but its tab exists (in a context
// of its own, when asked for): the caller must get the tab ID to use or close it.
func TestOpenThatTimesOutStillReturnsTheTab(t *testing.T) {
	_, c := browserDaemon(t)
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html><body>start")
		w.(http.Flusher).Flush()
		<-release // the page never completes, so it never fires load
	}))
	defer slow.Close()
	defer close(release)
	ctx := context.Background()
	tab, err := c.Open(ctx, "d", browser.OpenRequest{URL: slow.URL, Wait: "load", TimeoutMS: 1500,
		NewContext: &browser.ContextRequest{}})
	if err == nil || !strings.Contains(err.Error(), "did not reach load") {
		t.Fatalf("open = %+v, %v; want a load timeout", tab, err)
	}
	if tab.ID == "" {
		t.Fatalf("the timed-out open returned no tab, so the new tab cannot be used or closed: %v", err)
	}
	if err := c.CloseTab(ctx, "d", tab.ID); err != nil {
		t.Fatalf("closing the tab that timed out: %v", err)
	}
}

func TestBrowserHealthOverTheAPI(t *testing.T) {
	_, c := browserDaemon(t)
	if got := c.Health(context.Background(), "d"); got != browser.HealthOK {
		t.Fatalf("Health of a running browser = %q, want %q", got, browser.HealthOK)
	}
	// A desktop the daemon does not know is reported as off, not as an error.
	if got := c.Health(context.Background(), "nope"); got == browser.HealthUnresponsive {
		t.Fatalf("Health of an unknown desktop = %q", got)
	}
}
