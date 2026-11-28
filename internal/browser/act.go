package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/cdp"
)

// Act performs one action in a tab. Clicks and key presses are real input events (the page
// sees them as trusted), aimed at the element a snapshot ref names.
func (m *Manager) Act(ctx context.Context, desktop, tab string, req ActRequest) (ActResult, error) {
	s, p, err := m.page(ctx, desktop, tab)
	if err != nil {
		return ActResult{}, err
	}
	p.act.Lock()
	defer p.act.Unlock()
	timeout := timeoutOr(req.TimeoutMS, 15*time.Second)
	ctx, cancel := context.WithTimeout(ctx, timeout+5*time.Second)
	defer cancel()

	before := s.pageIDs()
	nav := s.watchNavigation(s.sessionOf(p), p.targetID)
	defer nav.stop()

	settle := true
	switch req.Action {
	case ActClick, ActDoubleClick, ActHover:
		err = s.click(ctx, p, req)
		settle = req.Action != ActHover
	case ActCheck, ActUncheck:
		err = s.check(ctx, p, req)
	case ActFill:
		err = s.fill(ctx, p, req)
		settle = false
	case ActType:
		err = s.typeText(ctx, p, req)
		settle = strings.Contains(req.Text, "\n")
	case ActPress:
		err = s.press(ctx, p, req)
	case ActSelect:
		if len(req.Values) == 0 && req.Text != "" {
			req.Values = []string{req.Text}
		}
		if req.Ref == "" || len(req.Values) == 0 {
			err = fmt.Errorf("%w: select needs ref and values", ErrBadInput)
		} else {
			err = s.run(ctx, p, jsSelect, map[string]any{"ref": req.Ref, "values": req.Values}, nil)
		}
	case ActScroll:
		err = s.scroll(ctx, p, req)
		settle = false
	case ActBack, ActForward:
		err = s.history(ctx, p, req.Action == ActBack, timeout)
		settle = false
	case ActReload:
		err = s.reload(ctx, p, timeout)
		settle = false
	case ActWait:
		err = s.waitFor(ctx, p, req, timeout)
		settle = false
	default:
		err = fmt.Errorf("%w: unknown action %q (want click, double_click, hover, fill, type, press, select, check, uncheck, scroll, back, forward, reload or wait)", ErrBadInput, req.Action)
	}
	if err != nil {
		return ActResult{Tab: s.refresh(ctx, p)}, err
	}
	res := ActResult{}
	if settle {
		res.Navigated = nav.settle(ctx, timeout)
	}
	res.Opened = s.openedSince(before)
	res.Tab = s.refresh(ctx, p)
	if req.Snapshot {
		snap, err := s.snapshot(ctx, p, SnapshotRequest{})
		if err != nil {
			return res, err
		}
		res.Snapshot = &snap
	}
	return res, nil
}

type point struct {
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	Width   float64 `json:"width"`
	Height  float64 `json:"height"`
	Tag     string  `json:"tag"`
	Type    string  `json:"type"`
	Checked *bool   `json:"checked"`
	Covered string  `json:"covered"`
}

func (s *session) locate(ctx context.Context, p *page, ref string) (point, error) {
	if ref == "" {
		return point{}, fmt.Errorf("%w: this action needs a ref from a snapshot", ErrBadInput)
	}
	var pt point
	err := s.run(ctx, p, jsPoint, map[string]any{"ref": ref}, &pt)
	return pt, err
}

func (s *session) mouse(ctx context.Context, p *page, typ string, x, y float64, extra map[string]any) error {
	params := map[string]any{"type": typ, "x": x, "y": y}
	for k, v := range extra {
		params[k] = v
	}
	return s.conn.Call(ctx, s.sessionOf(p), "Input.dispatchMouseEvent", params, nil)
}

func (s *session) click(ctx context.Context, p *page, req ActRequest) error {
	pt, err := s.locate(ctx, p, req.Ref)
	if err != nil {
		return err
	}
	toggle := pt.Type == "checkbox" || pt.Type == "radio"
	if pt.Width == 0 && pt.Height == 0 || pt.Covered != "" && toggle {
		// No box to aim at (such as a hidden input behind a styled label), or a styled
		// control drawn over its own input: click it from script.
		if req.Action == ActHover {
			return fmt.Errorf("%w: ref %s has no size on screen to hover", ErrBadInput, req.Ref)
		}
		return s.run(ctx, p, jsValue, map[string]any{"ref": req.Ref, "mode": "click"}, nil)
	}
	if pt.Covered != "" {
		return fmt.Errorf("%w: ref %s is covered by %s at that point; close or scroll past it first (take a new snapshot to find it)",
			ErrBadInput, req.Ref, pt.Covered)
	}
	if err := s.mouse(ctx, p, "mouseMoved", pt.X, pt.Y, nil); err != nil {
		return err
	}
	if req.Action == ActHover {
		return nil
	}
	clicks := 1
	if req.Action == ActDoubleClick {
		clicks = 2
	}
	for n := 1; n <= clicks; n++ {
		btn := map[string]any{"button": "left", "buttons": 1, "clickCount": n}
		if err := s.mouse(ctx, p, "mousePressed", pt.X, pt.Y, btn); err != nil {
			return err
		}
		btn["buttons"] = 0
		if err := s.mouse(ctx, p, "mouseReleased", pt.X, pt.Y, btn); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) check(ctx context.Context, p *page, req ActRequest) error {
	want := req.Action == ActCheck
	pt, err := s.locate(ctx, p, req.Ref)
	if err != nil {
		return err
	}
	if pt.Checked == nil {
		return fmt.Errorf("%w: ref %s is a %s, not a checkbox or radio button", ErrBadInput, req.Ref, pt.Tag)
	}
	if *pt.Checked == want {
		return nil
	}
	if err := s.click(ctx, p, ActRequest{Action: ActClick, Ref: req.Ref}); err != nil {
		return err
	}
	pt, err = s.locate(ctx, p, req.Ref)
	if err == nil && pt.Checked != nil && *pt.Checked != want {
		return fmt.Errorf("ref %s did not change when clicked", req.Ref)
	}
	return err
}

func (s *session) fill(ctx context.Context, p *page, req ActRequest) error {
	var f struct {
		Focused  bool `json:"focused"`
		Editable bool `json:"editable"`
	}
	if req.Ref == "" {
		return fmt.Errorf("%w: fill needs a ref", ErrBadInput)
	}
	if err := s.run(ctx, p, jsFocus, map[string]any{"ref": req.Ref, "select": true}, &f); err != nil {
		return err
	}
	if !f.Editable {
		return fmt.Errorf("%w: ref %s is not a text field", ErrBadInput, req.Ref)
	}
	sid := s.sessionOf(p)
	if req.Text == "" {
		if err := s.key(ctx, sid, keyCombo{key: keys["Delete"]}); err != nil {
			return err
		}
	} else if err := s.conn.Call(ctx, sid, "Input.insertText", map[string]any{"text": req.Text}, nil); err != nil {
		return err
	}
	var v struct {
		Value string `json:"value"`
	}
	if err := s.run(ctx, p, jsValue, map[string]any{"ref": req.Ref, "mode": "check"}, &v); err != nil {
		return err
	}
	if strings.TrimSpace(v.Value) != strings.TrimSpace(req.Text) {
		// Some fields swallow synthetic text input; set the value as a framework would see it.
		return s.run(ctx, p, jsValue, map[string]any{"ref": req.Ref, "mode": "set", "value": req.Text}, nil)
	}
	return nil
}

func (s *session) typeText(ctx context.Context, p *page, req ActRequest) error {
	if req.Ref != "" {
		if err := s.run(ctx, p, jsFocus, map[string]any{"ref": req.Ref}, nil); err != nil {
			return err
		}
	}
	sid := s.sessionOf(p)
	for _, r := range req.Text {
		var err error
		switch r {
		case '\n':
			err = s.key(ctx, sid, keyCombo{key: keys["Enter"]})
		case '\t':
			err = s.key(ctx, sid, keyCombo{key: keys["Tab"]})
		default:
			ch := string(r)
			err = s.conn.Call(ctx, sid, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": ch, "text": ch, "unmodifiedText": ch}, nil)
			if err == nil {
				err = s.conn.Call(ctx, sid, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": ch}, nil)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *session) press(ctx context.Context, p *page, req ActRequest) error {
	if req.Ref != "" {
		if err := s.run(ctx, p, jsFocus, map[string]any{"ref": req.Ref}, nil); err != nil {
			return err
		}
	}
	combos, err := parseKeys(req.Keys)
	if err != nil {
		return err
	}
	sid := s.sessionOf(p)
	for _, c := range combos {
		if err := s.key(ctx, sid, c); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) scroll(ctx context.Context, p *page, req ActRequest) error {
	if req.Ref != "" {
		_, err := s.locate(ctx, p, req.Ref) // scrolls it into view
		return err
	}
	dy := req.DY
	if dy == 0 {
		dy = 600
	}
	var vp struct {
		W float64 `json:"w"`
		H float64 `json:"h"`
	}
	if err := s.eval(ctx, p, "({w: innerWidth, h: innerHeight})", &vp); err != nil {
		return err
	}
	// A wheel event, as a person scrolls, so pages that load more on scroll do so.
	if err := s.mouse(ctx, p, "mouseWheel", vp.W/2, vp.H/2, map[string]any{"deltaX": 0, "deltaY": dy}); err != nil {
		return err
	}
	time.Sleep(150 * time.Millisecond) // let smooth scrolling and scroll handlers run
	return nil
}

func (s *session) history(ctx context.Context, p *page, back bool, timeout time.Duration) error {
	sid := s.sessionOf(p)
	var h struct {
		CurrentIndex int `json:"currentIndex"`
		Entries      []struct {
			ID int `json:"id"`
		} `json:"entries"`
	}
	if err := s.conn.Call(ctx, sid, "Page.getNavigationHistory", nil, &h); err != nil {
		return err
	}
	i := h.CurrentIndex + 1
	if back {
		i = h.CurrentIndex - 1
	}
	if i < 0 || i >= len(h.Entries) {
		where := "forward"
		if back {
			where = "back"
		}
		return fmt.Errorf("%w: there is no page to go %s to", ErrBadInput, where)
	}
	events := s.lifecycle(sid, p.targetID)
	defer events.stop()
	if err := s.conn.Call(ctx, sid, "Page.navigateToHistoryEntry", map[string]any{"entryId": h.Entries[i].ID}, nil); err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// A history entry in the same document (a hash or pushState change) fires no load.
	if err := events.wait(wctx, "", "load"); err != nil && wctx.Err() == nil {
		return err
	}
	return nil
}

func (s *session) reload(ctx context.Context, p *page, timeout time.Duration) error {
	sid := s.sessionOf(p)
	events := s.lifecycle(sid, p.targetID)
	defer events.stop()
	if err := s.conn.Call(ctx, sid, "Page.reload", nil, nil); err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return events.wait(wctx, "", "load")
}

func (s *session) waitFor(ctx context.Context, p *page, req ActRequest, timeout time.Duration) error {
	if req.Text == "" && req.Selector == "" {
		if req.MS <= 0 {
			return fmt.Errorf("%w: wait needs text, selector or ms", ErrBadInput)
		}
		select {
		case <-time.After(time.Duration(min(req.MS, 60000)) * time.Millisecond):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	args, _ := json.Marshal(map[string]string{"text": req.Text, "selector": req.Selector})
	expr := `(function(a){
		if (a.selector) { const e = document.querySelector(a.selector); if (!e) return false;
			const r = e.getBoundingClientRect(); if (r.width === 0 && r.height === 0) return false; }
		if (a.text && !(document.body && document.body.innerText.includes(a.text))) return false;
		return true; })(` + string(args) + `)`
	deadline := time.Now().Add(timeout)
	for {
		var ok bool
		if err := s.eval(ctx, p, expr, &ok); err == nil && ok {
			return nil
		}
		if time.Now().After(deadline) {
			what := req.Selector
			if req.Text != "" {
				what = fmt.Sprintf("text %q", req.Text)
			}
			return fmt.Errorf("%s did not appear within %s", what, timeout)
		}
		select {
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// pageIDs returns the IDs of the pages open now.
func (s *session) pageIDs() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make(map[string]bool, len(s.pages))
	for id := range s.pages {
		ids[id] = true
	}
	return ids
}

func (s *session) openedSince(before map[string]bool) []Tab {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Tab
	for id, p := range s.pages {
		if !before[id] {
			out = append(out, s.tabLocked(p))
		}
	}
	return out
}

// navWatch notices a main-frame navigation that an action started.
type navWatch struct {
	started chan struct{}
	stopped chan struct{}
	stop    func()
}

func (s *session) watchNavigation(sessionID, frameID string) *navWatch {
	w := &navWatch{started: make(chan struct{}, 1), stopped: make(chan struct{}, 1)}
	w.stop = s.conn.Subscribe(func(ev cdp.Event) {
		if ev.SessionID != sessionID {
			return
		}
		var e struct {
			FrameID string `json:"frameId"`
		}
		switch ev.Method {
		case "Page.frameStartedLoading":
			if json.Unmarshal(ev.Params, &e) == nil && e.FrameID == frameID {
				select {
				case w.started <- struct{}{}:
				default:
				}
			}
		case "Page.frameStoppedLoading":
			if json.Unmarshal(ev.Params, &e) == nil && e.FrameID == frameID {
				select {
				case w.stopped <- struct{}{}:
				default:
				}
			}
		}
	})
	return w
}

// settle waits briefly for a navigation to start and, if one did, for it to finish. It
// reports whether the page navigated.
func (w *navWatch) settle(ctx context.Context, timeout time.Duration) bool {
	select {
	case <-w.started:
	case <-time.After(250 * time.Millisecond):
		return false
	case <-ctx.Done():
		return false
	}
	select {
	case <-w.stopped:
	case <-time.After(timeout):
	case <-ctx.Done():
	}
	return true
}

// Keys.

type keyDef struct {
	key, code string
	keyCode   int
	text      string
}

type keyCombo struct {
	mods int // Alt 1, Control 2, Meta 4, Shift 8
	key  keyDef
}

var keys = map[string]keyDef{
	"Enter":      {"Enter", "Enter", 13, "\r"},
	"Tab":        {"Tab", "Tab", 9, ""},
	"Escape":     {"Escape", "Escape", 27, ""},
	"Backspace":  {"Backspace", "Backspace", 8, ""},
	"Delete":     {"Delete", "Delete", 46, ""},
	"Space":      {" ", "Space", 32, " "},
	"ArrowUp":    {"ArrowUp", "ArrowUp", 38, ""},
	"ArrowDown":  {"ArrowDown", "ArrowDown", 40, ""},
	"ArrowLeft":  {"ArrowLeft", "ArrowLeft", 37, ""},
	"ArrowRight": {"ArrowRight", "ArrowRight", 39, ""},
	"Home":       {"Home", "Home", 36, ""},
	"End":        {"End", "End", 35, ""},
	"PageUp":     {"PageUp", "PageUp", 33, ""},
	"PageDown":   {"PageDown", "PageDown", 34, ""},
	"Insert":     {"Insert", "Insert", 45, ""},
}

var keyAliases = map[string]string{
	"return": "Enter", "enter": "Enter", "tab": "Tab", "esc": "Escape", "escape": "Escape",
	"backspace": "Backspace", "delete": "Delete", "del": "Delete", "space": "Space",
	"up": "ArrowUp", "down": "ArrowDown", "left": "ArrowLeft", "right": "ArrowRight",
	"arrowup": "ArrowUp", "arrowdown": "ArrowDown", "arrowleft": "ArrowLeft", "arrowright": "ArrowRight",
	"home": "Home", "end": "End", "pageup": "PageUp", "pagedown": "PageDown", "insert": "Insert",
}

var modifiers = map[string]int{
	"alt": 1, "option": 1, "control": 2, "ctrl": 2, "meta": 4, "cmd": 4, "command": 4, "super": 4, "shift": 8,
}

// parseKeys reads presses such as "Enter", "Control+A" or "Tab Tab Enter" (one press per
// space-separated combo).
func parseKeys(s string) ([]keyCombo, error) {
	var out []keyCombo
	for _, combo := range strings.Fields(s) {
		parts := strings.Split(combo, "+")
		var c keyCombo
		for i, part := range parts {
			last := i == len(parts)-1
			if m, ok := modifiers[strings.ToLower(part)]; ok && !last {
				c.mods |= m
				continue
			}
			if !last {
				return nil, fmt.Errorf("%w: %q in %q is not a modifier (Control, Shift, Alt, Meta)", ErrBadInput, part, combo)
			}
			k, err := keyByName(part)
			if err != nil {
				return nil, err
			}
			c.key = k
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: press needs keys, such as Enter or Control+A", ErrBadInput)
	}
	return out, nil
}

func keyByName(name string) (keyDef, error) {
	if k, ok := keys[name]; ok {
		return k, nil
	}
	if alias, ok := keyAliases[strings.ToLower(name)]; ok {
		return keys[alias], nil
	}
	if len(name) >= 2 && (name[0] == 'F' || name[0] == 'f') {
		var n int
		if _, err := fmt.Sscanf(name[1:], "%d", &n); err == nil && n >= 1 && n <= 12 {
			return keyDef{key: "F" + fmt.Sprint(n), code: "F" + fmt.Sprint(n), keyCode: 111 + n}, nil
		}
	}
	if utf8.RuneCountInString(name) == 1 {
		r, _ := utf8.DecodeRuneInString(name)
		up := strings.ToUpper(name)
		k := keyDef{key: name, text: name}
		switch {
		case r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z':
			k.code, k.keyCode = "Key"+up, int(up[0])
		case r >= '0' && r <= '9':
			k.code, k.keyCode = "Digit"+name, int(r)
		}
		return k, nil
	}
	return keyDef{}, fmt.Errorf("%w: unknown key %q", ErrBadInput, name)
}

func (s *session) key(ctx context.Context, sid string, c keyCombo) error {
	modKeys := []struct {
		bit       int
		key, code string
		keyCode   int
	}{{2, "Control", "ControlLeft", 17}, {8, "Shift", "ShiftLeft", 16}, {1, "Alt", "AltLeft", 18}, {4, "Meta", "MetaLeft", 91}}
	held := 0
	for _, m := range modKeys {
		if c.mods&m.bit != 0 {
			held |= m.bit
			if err := s.conn.Call(ctx, sid, "Input.dispatchKeyEvent", map[string]any{"type": "rawKeyDown", "modifiers": held,
				"key": m.key, "code": m.code, "windowsVirtualKeyCode": m.keyCode}, nil); err != nil {
				return err
			}
		}
	}
	down := map[string]any{"type": "keyDown", "modifiers": c.mods, "key": c.key.key, "code": c.key.code,
		"windowsVirtualKeyCode": c.key.keyCode}
	// Text is only typed without Control, Alt or Meta held (Shift still types).
	if c.key.text != "" && c.mods&^8 == 0 {
		text := c.key.text
		if c.mods&8 != 0 {
			text = strings.ToUpper(text)
		}
		down["text"], down["unmodifiedText"] = text, c.key.text
	} else {
		down["type"] = "rawKeyDown"
	}
	if err := s.conn.Call(ctx, sid, "Input.dispatchKeyEvent", down, nil); err != nil {
		return err
	}
	if err := s.conn.Call(ctx, sid, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "modifiers": c.mods,
		"key": c.key.key, "code": c.key.code, "windowsVirtualKeyCode": c.key.keyCode}, nil); err != nil {
		return err
	}
	for i := len(modKeys) - 1; i >= 0; i-- {
		m := modKeys[i]
		if c.mods&m.bit != 0 {
			held &^= m.bit
			if err := s.conn.Call(ctx, sid, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "modifiers": held,
				"key": m.key, "code": m.code, "windowsVirtualKeyCode": m.keyCode}, nil); err != nil {
				return err
			}
		}
	}
	return nil
}
