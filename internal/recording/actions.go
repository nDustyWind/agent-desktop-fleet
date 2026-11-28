package recording

import (
	"context"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
)

// Actions returns inner with every action recorded while desktop is being recorded.
func (r *Recorder) Actions(desktop string, inner computer.Actions) computer.Actions {
	return &actions{r: r, desktop: desktop, inner: inner}
}

type actions struct {
	r       *Recorder
	desktop string
	inner   computer.Actions
}

type point struct {
	X int `json:"x"`
	Y int `json:"y"`
}

func pt(p *computer.Point) *point {
	if p == nil {
		return nil
	}
	return &point{p.X, p.Y}
}

// do records one action around fn.
func (a *actions) do(ctx context.Context, action string, params any, fn func() error) error {
	done := a.r.Begin(ctx, a.desktop, KindComputer, action, params)
	err := fn()
	if done != nil {
		done(nil, err)
	}
	return err
}

func (a *actions) Screenshot(ctx context.Context) ([]byte, error) {
	img, err := a.inner.Screenshot(ctx)
	if err == nil {
		a.r.Observe(ctx, a.desktop, "screenshot", img)
	}
	return img, err
}

func (a *actions) ScreenshotJPEG(ctx context.Context, quality int) ([]byte, error) {
	img, err := a.inner.ScreenshotJPEG(ctx, quality)
	if err == nil {
		a.r.Observe(ctx, a.desktop, "screenshot", img)
	}
	return img, err
}

func (a *actions) CursorPosition(ctx context.Context) (int, int, error) {
	return a.inner.CursorPosition(ctx)
}

func (a *actions) Move(ctx context.Context, x, y int) error {
	return a.do(ctx, "move", point{x, y}, func() error { return a.inner.Move(ctx, x, y) })
}

type clickParams struct {
	X      int    `json:"x"`
	Y      int    `json:"y"`
	Button string `json:"button,omitempty"`
	Times  int    `json:"times,omitempty"`
}

func (a *actions) Click(ctx context.Context, x, y int, b computer.Button) error {
	return a.do(ctx, "click", clickParams{X: x, Y: y, Button: string(b)}, func() error { return a.inner.Click(ctx, x, y, b) })
}

func (a *actions) DoubleClick(ctx context.Context, x, y int, b computer.Button) error {
	return a.do(ctx, "double_click", clickParams{X: x, Y: y, Button: string(b)}, func() error { return a.inner.DoubleClick(ctx, x, y, b) })
}

type atParams struct {
	At     *point `json:"at,omitempty"`
	Button string `json:"button,omitempty"`
	Times  int    `json:"times,omitempty"`
}

func (a *actions) ClickAt(ctx context.Context, at *computer.Point, b computer.Button, times int) error {
	return a.do(ctx, "click", atParams{At: pt(at), Button: string(b), Times: times}, func() error { return a.inner.ClickAt(ctx, at, b, times) })
}

func (a *actions) MouseDown(ctx context.Context, at *computer.Point, b computer.Button) error {
	return a.do(ctx, "mouse_down", atParams{At: pt(at), Button: string(b)}, func() error { return a.inner.MouseDown(ctx, at, b) })
}

func (a *actions) MouseUp(ctx context.Context, at *computer.Point, b computer.Button) error {
	return a.do(ctx, "mouse_up", atParams{At: pt(at), Button: string(b)}, func() error { return a.inner.MouseUp(ctx, at, b) })
}

type dragParams struct {
	Path   []point `json:"path"`
	Button string  `json:"button,omitempty"`
}

func (a *actions) Drag(ctx context.Context, x1, y1, x2, y2 int) error {
	return a.do(ctx, "drag", dragParams{Path: []point{{x1, y1}, {x2, y2}}}, func() error { return a.inner.Drag(ctx, x1, y1, x2, y2) })
}

func (a *actions) DragPath(ctx context.Context, path []computer.Point, b computer.Button) error {
	ps := make([]point, len(path))
	for i, p := range path {
		ps[i] = point{p.X, p.Y}
	}
	return a.do(ctx, "drag", dragParams{Path: ps, Button: string(b)}, func() error { return a.inner.DragPath(ctx, path, b) })
}

func (a *actions) DragTo(ctx context.Context, x, y int, b computer.Button) error {
	return a.do(ctx, "drag_to", clickParams{X: x, Y: y, Button: string(b)}, func() error { return a.inner.DragTo(ctx, x, y, b) })
}

type scrollParams struct {
	At        *point `json:"at,omitempty"`
	Direction string `json:"direction"`
	Amount    int    `json:"amount"`
}

func (a *actions) Scroll(ctx context.Context, x, y int, dir computer.Direction, amount int) error {
	return a.do(ctx, "scroll", scrollParams{At: &point{x, y}, Direction: string(dir), Amount: amount}, func() error {
		return a.inner.Scroll(ctx, x, y, dir, amount)
	})
}

func (a *actions) ScrollAt(ctx context.Context, at *computer.Point, dir computer.Direction, amount int) error {
	return a.do(ctx, "scroll", scrollParams{At: pt(at), Direction: string(dir), Amount: amount}, func() error {
		return a.inner.ScrollAt(ctx, at, dir, amount)
	})
}

type textParams struct {
	Text string `json:"text"`
}

type keyParams struct {
	Keys string `json:"keys"`
}

func (a *actions) Type(ctx context.Context, text string) error {
	return a.do(ctx, "type", textParams{text}, func() error { return a.inner.Type(ctx, text) })
}

func (a *actions) Key(ctx context.Context, combo string) error {
	return a.do(ctx, "key", keyParams{combo}, func() error { return a.inner.Key(ctx, combo) })
}

func (a *actions) KeyDown(ctx context.Context, key string) error {
	return a.do(ctx, "key_down", keyParams{key}, func() error { return a.inner.KeyDown(ctx, key) })
}

func (a *actions) KeyUp(ctx context.Context, key string) error {
	return a.do(ctx, "key_up", keyParams{key}, func() error { return a.inner.KeyUp(ctx, key) })
}
