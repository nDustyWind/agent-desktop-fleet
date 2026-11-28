package demo

import (
	"context"
	"fmt"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
)

// actions is computer.Actions on a demo desktop.
type actions struct {
	f    *Fleet
	name string
}

// with runs fn on the desktop's screen. Like real desktops, a paused or stopped one wakes
// for the action.
func (a *actions) with(fn func(s *screenState)) error {
	a.f.mu.Lock()
	defer a.f.mu.Unlock()
	d, err := a.f.get(a.name)
	if err != nil {
		return err
	}
	d.state = "running"
	fn(&d.screen)
	return nil
}

func inScreen(x, y int) error {
	if x < 0 || y < 0 || x >= Width || y >= Height {
		return fmt.Errorf("%w: point (%d, %d) is outside the %dx%d screen", computer.ErrInvalid, x, y, Width, Height)
	}
	return nil
}

func who(ctx context.Context) string {
	if byAgent(ctx) {
		return "AGENT"
	}
	return "YOU"
}

func (a *actions) act(ctx context.Context, what string, fn func(s *screenState)) error {
	return a.with(func(s *screenState) {
		fn(s)
		s.actions++
		s.lastBy, s.lastWhat = who(ctx), what
	})
}

func (a *actions) Screenshot(context.Context) ([]byte, error) {
	var b []byte
	var err error
	if werr := a.with(func(s *screenState) { b, err = encodePNG(s.render(a.f.now())) }); werr != nil {
		return nil, werr
	}
	return b, err
}

func (a *actions) ScreenshotJPEG(_ context.Context, quality int) ([]byte, error) {
	if quality < 1 || quality > 100 {
		return nil, fmt.Errorf("%w: jpeg quality %d out of range 1 to 100", computer.ErrInvalid, quality)
	}
	var b []byte
	var err error
	if werr := a.with(func(s *screenState) { b, err = encodeJPEG(s.render(a.f.now()), quality) }); werr != nil {
		return nil, werr
	}
	return b, err
}

func (a *actions) CursorPosition(context.Context) (int, int, error) {
	var x, y int
	err := a.with(func(s *screenState) { x, y = s.cursorX, s.cursorY })
	return x, y, err
}

func (a *actions) Move(ctx context.Context, x, y int) error {
	if err := inScreen(x, y); err != nil {
		return err
	}
	return a.with(func(s *screenState) { s.cursorX, s.cursorY = x, y })
}

func (a *actions) click(ctx context.Context, x, y int, what string) error {
	if err := inScreen(x, y); err != nil {
		return err
	}
	return a.act(ctx, fmt.Sprintf("%s (%d, %d)", what, x, y), func(s *screenState) {
		s.cursorX, s.cursorY = x, y
		s.marks = append(s.marks, mark{x: x, y: y, at: a.f.now(), byUser: !byAgent(ctx)})
		if len(s.marks) > 12 {
			s.marks = s.marks[len(s.marks)-12:]
		}
	})
}

func (a *actions) Click(ctx context.Context, x, y int, _ computer.Button) error {
	return a.click(ctx, x, y, "CLICK")
}

func (a *actions) DoubleClick(ctx context.Context, x, y int, _ computer.Button) error {
	return a.click(ctx, x, y, "DOUBLE CLICK")
}

func (a *actions) ClickAt(ctx context.Context, at *computer.Point, b computer.Button, times int) error {
	x, y, err := a.CursorPosition(ctx)
	if err != nil {
		return err
	}
	if at != nil {
		x, y = at.X, at.Y
	}
	if times >= 2 {
		return a.DoubleClick(ctx, x, y, b)
	}
	return a.Click(ctx, x, y, b)
}

func (a *actions) MouseDown(ctx context.Context, at *computer.Point, _ computer.Button) error {
	if at != nil {
		return a.Move(ctx, at.X, at.Y)
	}
	return nil
}

func (a *actions) MouseUp(ctx context.Context, at *computer.Point, b computer.Button) error {
	return a.ClickAt(ctx, at, b, 1)
}

func (a *actions) Drag(ctx context.Context, x1, y1, x2, y2 int) error {
	if err := inScreen(x1, y1); err != nil {
		return err
	}
	if err := inScreen(x2, y2); err != nil {
		return err
	}
	return a.act(ctx, fmt.Sprintf("DRAG TO (%d, %d)", x2, y2), func(s *screenState) { s.cursorX, s.cursorY = x2, y2 })
}

func (a *actions) DragPath(ctx context.Context, path []computer.Point, _ computer.Button) error {
	if len(path) < 2 {
		return fmt.Errorf("%w: a drag needs at least two points", computer.ErrInvalid)
	}
	first, last := path[0], path[len(path)-1]
	return a.Drag(ctx, first.X, first.Y, last.X, last.Y)
}

func (a *actions) DragTo(ctx context.Context, x, y int, _ computer.Button) error {
	cx, cy, err := a.CursorPosition(ctx)
	if err != nil {
		return err
	}
	return a.Drag(ctx, cx, cy, x, y)
}

func (a *actions) Scroll(ctx context.Context, x, y int, dir computer.Direction, amount int) error {
	if err := inScreen(x, y); err != nil {
		return err
	}
	return a.act(ctx, fmt.Sprintf("SCROLL %s %d", dir, amount), func(s *screenState) {
		s.cursorX, s.cursorY = x, y
		switch dir {
		case computer.ScrollUp, computer.ScrollLeft:
			s.scroll -= amount
		default:
			s.scroll += amount
		}
	})
}

func (a *actions) ScrollAt(ctx context.Context, at *computer.Point, dir computer.Direction, amount int) error {
	x, y, err := a.CursorPosition(ctx)
	if err != nil {
		return err
	}
	if at != nil {
		x, y = at.X, at.Y
	}
	return a.Scroll(ctx, x, y, dir, amount)
}

func (a *actions) Type(ctx context.Context, text string) error {
	return a.act(ctx, fmt.Sprintf("TYPED %d CHARACTERS", len([]rune(text))), func(s *screenState) {
		s.typed = append(s.typed, []rune(text)...)
		if len(s.typed) > 400 {
			s.typed = s.typed[len(s.typed)-400:]
		}
	})
}

func (a *actions) Key(ctx context.Context, combo string) error {
	return a.act(ctx, "KEY "+combo, func(s *screenState) {
		s.lastKey = combo
		if combo == "BackSpace" && len(s.typed) > 0 {
			s.typed = s.typed[:len(s.typed)-1]
		}
		if combo == "Return" {
			s.typed = append(s.typed, ' ', '/', ' ')
		}
	})
}

func (a *actions) KeyDown(ctx context.Context, key string) error {
	return a.with(func(s *screenState) { s.lastKey = key + " (DOWN)" })
}

func (a *actions) KeyUp(ctx context.Context, key string) error {
	return a.with(func(s *screenState) { s.lastKey = key })
}
