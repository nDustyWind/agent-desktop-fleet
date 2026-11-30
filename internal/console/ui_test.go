package console

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/activity"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/browser"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/browser/browsertest"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/console/demo"
)

// Browser tests: the real page in a headless local Chrome, Edge or Chromium, driven through
// adf's own browser driver, against the demo fleet. They skip when no browser is installed
// (set ADF_TEST_CHROME to point at one) and with -short.

var (
	uiOnce    sync.Once
	uiBrowser *browsertest.Browser
	uiErr     error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if uiBrowser != nil {
		uiBrowser.Stop()
	}
	os.Exit(code)
}

// errorHook goes first in the page's head and collects script errors for the tests to check.
const errorHook = `<script>window.__errs=[];` +
	`addEventListener("error",e=>__errs.push(String(e.message)));` +
	`addEventListener("unhandledrejection",e=>__errs.push(String(e.reason)));` +
	`const __ce=console.error;console.error=(...a)=>{__errs.push(a.map(String).join(" "));__ce(...a)};</script>`

func withErrorHook(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			h.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		for k, v := range rec.Header() {
			if k != "Content-Length" {
				w.Header()[k] = v
			}
		}
		w.WriteHeader(rec.Code)
		io.WriteString(w, strings.Replace(rec.Body.String(), "<head>", "<head>"+errorHook, 1))
	})
}

// teeRecorder sends console actions to the activity log, for the page's feed, and keeps
// them for the test.
type teeRecorder struct {
	log *activity.Log
	mem memRecorder
}

func (t *teeRecorder) Record(e activity.Event) {
	t.log.Record(e)
	t.mem.Record(e)
}

type ui struct {
	t     *testing.T
	fleet *demo.Fleet
	log   *activity.Log
	rec   *teeRecorder
	url   string // the page, with its token
	m     *browser.Manager
	tab   string
}

const uiDesktop = "ui" // any name: the test dials the browser directly

// newUI serves the console on f and opens it in a new tab at w x h CSS pixels.
func newUI(t *testing.T, f *demo.Fleet, w, h int) *ui {
	t.Helper()
	if testing.Short() {
		t.Skip("browser tests are skipped with -short")
	}
	bin := browsertest.Find()
	if bin == "" {
		t.Skip("no Chrome, Edge or Chromium found; set ADF_TEST_CHROME to run the browser tests")
	}
	uiOnce.Do(func() { uiBrowser, uiErr = browsertest.Start(bin) })
	if uiErr != nil {
		t.Fatal(uiErr)
	}

	log := &activity.Log{Path: filepath.Join(t.TempDir(), "activity.jsonl")}
	rec := &teeRecorder{log: log}
	s := New(f, Options{Token: token, ActivityPath: log.Path, Recorder: rec, IdlePause: time.Minute, AdfPath: "adf"})
	ts := httptest.NewServer(withErrorHook(s.Handler()))
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go s.RunCollector(ctx)

	m := browser.New(browser.Options{Port: uiBrowser.Port, Log: t.Logf, Dial: func(ctx context.Context, _, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", address)
	}})
	t.Cleanup(m.Close)
	u := &ui{t: t, fleet: f, log: log, rec: rec, url: ts.URL + "/?t=" + token, m: m}
	tab, err := m.Open(u.ctx(), uiDesktop, browser.OpenRequest{})
	if err != nil {
		t.Fatal(err)
	}
	u.tab = tab.ID
	t.Cleanup(func() { _ = m.CloseTab(context.Background(), uiDesktop, u.tab) })
	u.emulate(browser.EmulateRequest{Width: w, Height: h})
	u.open(u.url)
	return u
}

func (u *ui) ctx() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	u.t.Cleanup(cancel)
	return ctx
}

func (u *ui) emulate(req browser.EmulateRequest) {
	u.t.Helper()
	if err := u.m.Emulate(u.ctx(), uiDesktop, u.tab, req); err != nil {
		u.t.Fatal(err)
	}
}

func (u *ui) open(url string) {
	u.t.Helper()
	if _, err := u.m.Navigate(u.ctx(), uiDesktop, u.tab, browser.NavigateRequest{URL: url}); err != nil {
		u.t.Fatal(err)
	}
}

// eval runs a JavaScript expression in the page and decodes its value into out (if not nil).
func (u *ui) eval(expr string, out any) {
	u.t.Helper()
	raw, err := u.m.Eval(u.ctx(), uiDesktop, u.tab, expr)
	if err != nil {
		u.t.Fatalf("eval %s: %v", expr, err)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			u.t.Fatalf("eval %s: %v: %s", expr, err, raw)
		}
	}
}

func (u *ui) str(expr string) string {
	u.t.Helper()
	var s string
	u.eval("String("+expr+")", &s)
	return s
}

// waitFor polls until expr is truthy.
func (u *ui) waitFor(expr string) {
	u.t.Helper()
	began := time.Now()
	deadline := began.Add(45 * time.Second)
	for {
		var ok bool
		u.eval("Boolean("+expr+")", &ok)
		if ok {
			return
		}
		if time.Now().After(deadline) {
			u.t.Fatalf("%s: timed out after %v waiting for %s; page text: %.3000s", u.t.Name(), time.Since(began).Round(time.Millisecond), expr, u.str("document.body.innerText"))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (u *ui) click(selector string) {
	u.t.Helper()
	var ok bool
	u.eval(fmt.Sprintf(`(() => { const e = document.querySelector(%q); if (!e) return false; e.click(); return true })()`, selector), &ok)
	if !ok {
		u.t.Fatalf("no element %s", selector)
	}
}

// noErrors fails the test if the page reported script errors.
func (u *ui) noErrors() {
	u.t.Helper()
	var errs []string
	u.eval("window.__errs", &errs)
	if len(errs) > 0 {
		u.t.Fatalf("the page reported errors: %q", errs)
	}
}

func tile(name string) string { return fmt.Sprintf(`.tile[data-name=%q]`, name) }

func sampleFleet(delay time.Duration) *demo.Fleet {
	f := demo.New(demo.Options{Delay: delay})
	f.Seed(demo.Sample)
	return f
}

func TestUILoadsTheWall(t *testing.T) {
	u := newUI(t, sampleFleet(0), 1440, 900)
	u.waitFor(`document.querySelectorAll("#wall .tile").length === 6`)
	// Running desktops show their screens; paused and stopped ones show why they do not.
	u.waitFor(`[...document.querySelectorAll('#wall .tile[data-state="running"] img')].every(i => i.naturalWidth === 1280)`)
	if got := u.str(`document.querySelector('` + tile("inbox") + ` .overlay').innerText`); !strings.Contains(got, "Paused") {
		t.Errorf("paused overlay = %q", got)
	}
	if got := u.str(`document.querySelector('` + tile("billing-report") + ` [data-act="sleep"]').textContent`); got != "Start" {
		t.Errorf("stopped desktop's button = %q", got)
	}
	u.waitFor(`document.getElementById("room-free").textContent.includes("free of 16.0 GB")`)
	if got := u.str(`[...document.querySelectorAll("#counts li")].map(l => l.textContent.trim()).join(", ")`); got != "4 running, 1 paused, 1 stopped" {
		t.Errorf("counts = %q", got)
	}
	if got := u.str(`document.getElementById("template-note").textContent`); got != "Template ready" {
		t.Errorf("template note = %q", got)
	}
	if got := u.str(`document.getElementById("idle-note").textContent`); got != "Idle desktops pause after 1 min" {
		t.Errorf("idle note = %q", got)
	}
	// Filters.
	u.click(`[data-filter="asleep"]`)
	u.waitFor(`[...document.querySelectorAll("#wall .tile")].filter(t => !t.hidden).length === 2`)
	u.click(`[data-filter="attention"]`)
	u.waitFor(`!document.getElementById("no-match").hidden`)
	u.click(`[data-filter="all"]`)
	u.waitFor(`[...document.querySelectorAll("#wall .tile")].filter(t => !t.hidden).length === 6`)
	u.noErrors()
}

func TestUIEmptyState(t *testing.T) {
	u := newUI(t, demo.New(demo.Options{}), 1280, 800)
	u.waitFor(`!document.getElementById("empty").hidden`)
	u.waitFor(`document.getElementById("mcp-cmd").textContent === "claude mcp add adf -- adf mcp"`)
	if got := u.str(`document.getElementById("template-note").textContent`); !strings.Contains(got, "builds the template") {
		t.Errorf("template note = %q", got)
	}
	u.noErrors()
}

func TestUIWithoutTokenSaysHowToConnect(t *testing.T) {
	u := newUI(t, sampleFleet(0), 1280, 800)
	u.eval(`sessionStorage.clear()`, nil)
	u.open(strings.Split(u.url, "?")[0])
	u.waitFor(`document.getElementById("toasts").innerText.includes("needs the link")`)
	u.noErrors()
}

func TestUICreatePauseResumeDelete(t *testing.T) {
	f := sampleFleet(400 * time.Millisecond)
	u := newUI(t, f, 1440, 900)
	u.waitFor(`document.querySelectorAll("#wall .tile").length === 6`)

	u.eval(`document.getElementById("create-name").value = "ui-new"`, nil)
	u.click("#create-btn")
	u.waitFor(`document.querySelector('` + tile("ui-new") + `')?.dataset.state === "creating"`)
	u.waitFor(`document.querySelector('` + tile("ui-new") + `')?.dataset.state === "running"`)
	u.waitFor(`document.querySelector('` + tile("ui-new") + ` img').naturalWidth === 1280`)

	u.click(tile("ui-new") + ` [data-act="sleep"]`)
	u.waitFor(`document.querySelector('` + tile("ui-new") + ` [data-act="sleep"]').textContent === "Pausing"`)
	u.waitFor(`document.querySelector('` + tile("ui-new") + `').dataset.state === "paused"`)
	u.waitFor(`document.getElementById("toasts").innerText.includes("Paused ui-new")`)
	u.click(tile("ui-new") + ` [data-act="sleep"]`)
	u.waitFor(`document.querySelector('` + tile("ui-new") + `').dataset.state === "running"`)

	// A blank name picks the next free desk-N; a taken name is refused in the page.
	u.click("#create-btn")
	u.waitFor(`document.querySelector('` + tile("desk-1") + `')?.dataset.state === "running"`)
	u.eval(`document.getElementById("create-name").value = "research"`, nil)
	u.click("#create-btn")
	u.waitFor(`document.getElementById("toasts").innerText.includes("research already exists")`)

	// Delete takes a second click.
	del := tile("ui-new") + ` [data-act="delete"]`
	// The first click arms the button for 4 seconds in the page. Both clicks and the check
	// run in one synchronous script so a slow machine (each browser round trip can take
	// seconds under load) cannot let the armed state expire between them.
	var armed string
	u.eval(`(() => { const b = document.querySelector(`+"`"+del+"`"+`); b.click(); const s = b.textContent; b.click(); return s })()`, &armed)
	if armed != "Confirm delete" {
		t.Fatalf("after one click: %q", armed)
	}
	u.waitFor(`!document.querySelector('` + tile("ui-new") + `')`)
	ds, _ := f.List(context.Background())
	for _, d := range ds {
		if d.Name == "ui-new" {
			t.Fatal("ui-new is still in the fleet")
		}
	}
	u.noErrors()
}

// pointer dispatches mouse events on the focused screen at desktop coordinates.
const pointerJS = `(() => {
  const img = document.getElementById("focus-screen");
  const at = (x, y) => {
    // Measured each time: the screen resizes when the control bar opens.
    const r = img.getBoundingClientRect();
    const scale = Math.min(r.width / 1280, r.height / 800);
    const left = r.left + (r.width - 1280 * scale) / 2, top = r.top + (r.height - 800 * scale) / 2;
    return { clientX: left + (x + 0.5) * scale, clientY: top + (y + 0.5) * scale, bubbles: true, cancelable: true };
  };
  window.__mouse = (type, x, y, extra) => img.dispatchEvent(new MouseEvent(type, { ...at(x, y), button: 0, ...extra }));
  window.__wheel = (x, y, dy) => img.dispatchEvent(new WheelEvent("wheel", { ...at(x, y), deltaY: dy }));
  window.__key = (key, mods) => document.getElementById("focus-monitor").dispatchEvent(new KeyboardEvent("keydown", { key, bubbles: true, cancelable: true, ...mods }));
  return true;
})()`

var numberRE = regexp.MustCompile(`\d+`)

// sameDetail compares activity details, allowing points to be one pixel off: a browser
// mouse position is a whole CSS pixel, which is more than one desktop pixel when the screen
// is shown smaller than 1280 wide.
func sameDetail(got, want string) bool {
	if numberRE.ReplaceAllString(got, "#") != numberRE.ReplaceAllString(want, "#") {
		return false
	}
	g, w := numberRE.FindAllString(got, -1), numberRE.FindAllString(want, -1)
	for i := range g {
		a, _ := strconv.Atoi(g[i])
		b, _ := strconv.Atoi(w[i])
		if a-b > 1 || b-a > 1 {
			return false
		}
	}
	return true
}

func (u *ui) consoleEvents() []activity.Event {
	var out []activity.Event
	for _, e := range u.rec.mem.all() {
		if e.Source == activity.SourceConsole {
			out = append(out, e)
		}
	}
	return out
}

func (u *ui) waitEvents(n int) []activity.Event {
	u.t.Helper()
	began := time.Now()
	deadline := began.Add(45 * time.Second)
	for {
		ev := u.consoleEvents()
		if len(ev) >= n {
			return ev
		}
		if time.Now().After(deadline) {
			u.t.Fatalf("%s: after %v got %d console events, want %d: %+v", u.t.Name(), time.Since(began).Round(time.Millisecond), len(ev), n, ev)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestUITakeoverSendsTheRightInput(t *testing.T) {
	u := newUI(t, sampleFleet(0), 1440, 900)
	u.open(u.url + "#/d/research")
	u.waitFor(`document.getElementById("focus-screen").naturalWidth === 1280`)
	u.waitFor(`document.getElementById("stage-meta").textContent.startsWith("Live, ")`)
	u.eval(pointerJS, nil)

	// Without control, the mouse does nothing.
	u.eval(`__mouse("mousedown", 50, 50); __mouse("mouseup", 50, 50)`, nil)
	time.Sleep(300 * time.Millisecond)
	if ev := u.consoleEvents(); len(ev) != 0 {
		t.Fatalf("input sent without control: %+v", ev)
	}

	u.click("#control-btn")
	u.waitFor(`document.getElementById("control-btn").getAttribute("aria-pressed") === "true"`)
	u.waitFor(`!document.getElementById("control-bar").hidden`)
	if got := u.str(`document.getElementById("focus-state-text").textContent`); got != "You have control" {
		t.Errorf("state text = %q", got)
	}

	u.eval(`__mouse("mousedown", 640, 400); __mouse("mouseup", 640, 400)`, nil)
	u.eval(`__mouse("mousedown", 100, 100); __mouse("mouseup", 400, 300)`, nil)
	u.eval(`__mouse("mousedown", 700, 500, {button: 2}); __mouse("mouseup", 700, 500, {button: 2})`, nil)
	u.eval(`__key("h"); __key("i"); __key("Enter")`, nil)
	u.click(`.quick-keys [data-key*='"l"']`)
	u.eval(`document.getElementById("send-text").value = "typed text"; document.getElementById("send-form").requestSubmit()`, nil)
	u.eval(`__wheel(640, 400, 300)`, nil)

	want := []struct{ action, detail string }{
		{"click", "(640, 400)"},
		{"drag", "(100, 100) to (400, 300)"},
		{"click", "(700, 500)"},
		{"type", "2 characters"},
		{"key", "Return"},
		{"key", "ctrl+l"},
		{"type", "10 characters"},
		{"scroll", "down 3 at (640, 400)"},
	}
	ev := u.waitEvents(len(want))
	for i, w := range want {
		if ev[i].Desktop != "research" || ev[i].Action != w.action || !sameDetail(ev[i].Detail, w.detail) || !ev[i].OK {
			t.Errorf("event %d = %s %q (ok %v, %s), want %s %q", i, ev[i].Action, ev[i].Detail, ev[i].OK, ev[i].Desktop, w.action, w.detail)
		}
	}
	// Escape releases control while keys go to the desktop only through the screen.
	u.click("#control-btn")
	u.waitFor(`document.getElementById("control-btn").textContent === "Take control"`)
	u.eval(`document.dispatchEvent(new KeyboardEvent("keydown", {key: "Escape", bubbles: true}))`, nil)
	u.waitFor(`!document.getElementById("wall-view").hidden`)
	u.noErrors()
}

func TestUIActivityFeedUpdatesLive(t *testing.T) {
	u := newUI(t, sampleFleet(0), 1440, 900)
	u.waitFor(`document.querySelectorAll("#wall .tile").length === 6`)

	u.log.Record(activity.Event{Time: time.Now(), Desktop: "research", Source: activity.SourceAgent, Action: "navigate",
		Detail: "ui-marker-wall", OK: true, DurationMS: 42})
	u.waitFor(`document.querySelector('` + tile("research") + ` .last').innerText.includes("ui-marker-wall")`)
	u.waitFor(`document.querySelector('` + tile("research") + `').dataset.cond === "agent"`)

	u.log.Record(activity.Event{Time: time.Now(), Desktop: "scraper-1", Source: activity.SourceAgent, Action: "click",
		Detail: "(1, 2)", OK: false, Error: "element not found"})
	u.waitFor(`document.querySelector('` + tile("scraper-1") + `').dataset.cond === "error"`)
	u.waitFor(`document.querySelector('[data-count="attention"]').textContent === "1"`)

	u.open(u.url + "#/d/research")
	u.waitFor(`document.getElementById("feed").innerText.includes("ui-marker-wall")`)
	u.log.Record(activity.Event{Time: time.Now(), Desktop: "research", Source: activity.SourceAgent, Action: "type_text",
		Detail: "ui-marker-focus", OK: true, DurationMS: 7})
	u.waitFor(`document.querySelector("#feed li").innerText.includes("ui-marker-focus")`)
	// Events of other desktops stay out of this feed; the "You" filter shows only the console.
	if got := u.str(`document.getElementById("feed").innerText`); strings.Contains(got, "element not found") {
		t.Errorf("feed shows another desktop's event: %q", got)
	}
	u.click(`[data-feed="console"]`)
	u.waitFor(`document.querySelector("#feed li.none")`)
	u.noErrors()
}

// longName is as long as a desktop name can be.
const longName = "checkout-flow-regression-test-eu-west-01"

// TestUITileLabelsFit checks that no tile's name, figures or latest action runs past the
// tile's edge, and that the page never scrolls sideways, at every width and wall size.
func TestUITileLabelsFit(t *testing.T) {
	if len(longName) != 40 {
		t.Fatalf("longName has %d characters", len(longName))
	}
	f := sampleFleet(0)
	f.Seed(map[string]string{longName: "running"})
	u := newUI(t, f, 1440, 900)
	u.log.Record(activity.Event{Time: time.Now(), Desktop: longName, Source: activity.SourceAgent, Action: "navigate",
		Detail: "https://example.com/a/very/long/path/that/does/not/fit/on/one/line", OK: true, DurationMS: 812})
	u.log.Record(activity.Event{Time: time.Now(), Desktop: "scraper-2", Source: activity.SourceAgent, Action: "click",
		Detail: "(88, 120)", OK: false, Error: "element not found"})

	// Every element of every label must end inside its tile, and the figures must not be
	// cut: visible means wholly visible.
	const check = `(() => {
	  const bad = [];
	  if (document.documentElement.scrollWidth > innerWidth) bad.push("page scrolls sideways: " + document.documentElement.scrollWidth + " > " + innerWidth);
	  for (const tile of document.querySelectorAll("#wall .tile")) {
	    if (tile.hidden) continue;
	    const edge = tile.getBoundingClientRect().right + 0.5;
	    for (const e of tile.querySelectorAll(".umd > *, .last > *, .metrics *")) {
	      const r = e.getBoundingClientRect();
	      if (r.width > 0 && r.right > edge) bad.push(tile.dataset.name + ": " + e.className + " ends at " + Math.round(r.right) + ", past " + Math.round(edge));
	    }
	    const m = tile.querySelector(".umd .metrics");
	    if (m.offsetWidth > 0 && m.scrollWidth > m.clientWidth) bad.push(tile.dataset.name + ": figures are cut");
	  }
	  return bad;
	})()`
	for _, s := range []struct{ w, h int }{{390, 844}, {600, 900}, {820, 1180}, {1100, 800}, {1440, 900}, {1920, 1080}} {
		for _, size := range []string{"s", "m", "l"} {
			u.emulate(browser.EmulateRequest{Width: s.w, Height: s.h})
			u.click(fmt.Sprintf(`[data-size=%q]`, size))
			u.waitFor(`document.querySelector('` + tile(longName) + ` .metrics b') && document.querySelector('` + tile(longName) + ` .last .what')`)
			var bad []string
			u.eval(check, &bad)
			if len(bad) > 0 {
				t.Errorf("at %dx%d, size %s:\n  %s", s.w, s.h, size, strings.Join(bad, "\n  "))
			}
		}
	}
	// The full name is a hover away.
	if got := u.str(`document.querySelector('` + tile(longName) + ` .name').title`); got != longName {
		t.Errorf("name title = %q", got)
	}
	u.noErrors()
}

// TestUIScreenshots saves pictures of the console at phone, tablet and desktop widths:
// ADF_UI_SHOTS=DIR go test -run UIScreenshots, with DIR an absolute path.
func TestUIScreenshots(t *testing.T) {
	dir := os.Getenv("ADF_UI_SHOTS")
	if dir == "" {
		t.Skip("set ADF_UI_SHOTS to a folder to save screenshots")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 11, 28, 9, 41, 0, 0, time.Local)
	sizes := []struct {
		name   string
		w, h   int
		mobile bool
	}{{"phone", 390, 844, true}, {"tablet", 820, 1180, true}, {"desktop", 1440, 900, false}}

	for _, empty := range []bool{false, true} {
		f := demo.New(demo.Options{Now: func() time.Time { return clock }})
		if !empty {
			f.Seed(demo.Sample)
			for i, w := range []string{"search flights to lisbon", "add to cart"} {
				_ = f.Computer([]string{"research", "checkout-flow-regression-test"}[i]).Type(demo.AsAgent(context.Background()), w)
			}
		}
		u := newUI(t, f, 1440, 900)
		if !empty {
			now := time.Now()
			// The agents' latest actions are dated a little ahead, so their desktops stay "Agent
			// acting" through every shot; the page shows them as "just now".
			soon := now.Add(2 * time.Minute)
			u.log.Record(activity.Event{Time: now.Add(-40 * time.Second), Desktop: "research", Source: activity.SourceAgent, Action: "navigate", Detail: "https://example.com/flights", OK: true, DurationMS: 812})
			u.log.Record(activity.Event{Time: soon, Desktop: "research", Source: activity.SourceAgent, Action: "type_text", Detail: "24 characters", OK: true, DurationMS: 140})
			u.log.Record(activity.Event{Time: soon, Desktop: "checkout-flow-regression-test", Source: activity.SourceAgent, Action: "click", Detail: "(912, 604)", OK: true, DurationMS: 35})
			u.log.Record(activity.Event{Time: now.Add(-20 * time.Second), Desktop: "scraper-2", Source: activity.SourceAgent, Action: "click", Detail: "(88, 120)", OK: false, Error: "element not found: #next", DurationMS: 5003})
		}
		// then runs after the view is ready, such as to take control or show a note.
		type view struct {
			name, hash, ready, then, ready2 string
			window                          bool // the window only, not the full page: notes are fixed to it
		}
		wallReady := `document.querySelectorAll("#wall .tile").length === 6 && [...document.querySelectorAll('#wall .tile[data-state="running"] img')].every(i => i.naturalWidth > 0) && document.querySelector('#wall .tile[data-state="running"] .metrics b')`
		focusReady := `document.getElementById("focus-screen").naturalWidth > 0 && document.querySelectorAll("#feed li").length >= 2`
		views := []view{
			{name: "wall", ready: wallReady},
			{name: "notes", ready: wallReady, window: true, then: `toast("Paused inbox. It uses no memory until the next action."); ` +
				`toast("Not enough room on this computer: pause or delete a desktop first", "error")`},
			{name: "focus", hash: "#/d/research", ready: focusReady},
			{name: "control", hash: "#/d/research", ready: focusReady, then: `document.getElementById("control-btn").click()`,
				ready2: `!document.getElementById("control-bar").hidden`},
			{name: "wall-small", ready: wallReady, then: `document.querySelector('[data-size="s"]').click()`},
		}
		if empty {
			views = []view{{name: "empty", ready: `!document.getElementById("empty").hidden && document.getElementById("room-free").textContent.includes("free")`}}
		}
		for _, v := range views {
			for _, s := range sizes {
				// The page loads screens only for tiles in view, so load them all in a tall
				// window first; the full-page shot then shows every one.
				u.emulate(browser.EmulateRequest{Width: s.w, Height: 6000, Mobile: s.mobile, ColorScheme: "dark"})
				u.open(u.url + v.hash)
				u.waitFor(v.ready)
				if v.then != "" {
					u.eval(v.then, nil)
				}
				if v.ready2 != "" {
					u.waitFor(v.ready2)
				}
				u.emulate(browser.EmulateRequest{Width: s.w, Height: s.h, Mobile: s.mobile, ColorScheme: "dark"})
				time.Sleep(1200 * time.Millisecond) // let images paint and the frame rate settle
				shot, err := u.m.Screenshot(u.ctx(), uiDesktop, u.tab, browser.ScreenshotRequest{Format: "jpeg", Quality: 82, FullPage: !v.window})
				if err != nil {
					t.Fatal(err)
				}
				name := fmt.Sprintf("%s-%s.jpg", v.name, s.name)
				if err := os.WriteFile(filepath.Join(dir, name), shot, 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		u.noErrors()
	}
}
