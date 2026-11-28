package demo

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"time"
)

// Screen size, as adf desktops have.
const (
	Width  = 1280
	Height = 800
)

// mark is a click shown on the screen for a while.
type mark struct {
	x, y   int
	at     time.Time
	byUser bool
}

// screenState is what a demo desktop shows.
type screenState struct {
	name     string
	hue      float64
	cursorX  int
	cursorY  int
	typed    []rune
	lastKey  string
	marks    []mark
	scroll   int
	actions  int
	lastBy   string
	lastWhat string
}

func hsv(h, s, v float64) color.RGBA {
	h = math.Mod(h, 360) / 60
	c := v * s
	x := c * (1 - math.Abs(math.Mod(h, 2)-1))
	var r, g, b float64
	switch int(h) {
	case 0:
		r, g = c, x
	case 1:
		r, g = x, c
	case 2:
		g, b = c, x
	case 3:
		g, b = x, c
	case 4:
		r, b = x, c
	default:
		r, b = c, x
	}
	m := v - c
	return color.RGBA{uint8((r + m) * 255), uint8((g + m) * 255), uint8((b + m) * 255), 255}
}

func fill(img draw.Image, r image.Rectangle, c color.Color) {
	draw.Draw(img, r, image.NewUniform(c), image.Point{}, draw.Src)
}

// render draws the desktop's screen at time now.
func (s *screenState) render(now time.Time) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, Width, Height))
	// Background: a vertical gradient in the desktop's own hue.
	for y := 0; y < Height; y++ {
		c := hsv(s.hue, 0.45, 0.22+0.25*float64(y)/Height)
		fill(img, image.Rect(0, y, Width, y+1), c)
	}
	// Top bar with the name and a clock, so every second gives a new frame.
	fill(img, image.Rect(0, 0, Width, 36), color.RGBA{18, 20, 24, 255})
	white := color.RGBA{235, 238, 242, 255}
	dim := color.RGBA{150, 156, 166, 255}
	drawText(img, 14, 11, 2, white, "ADF DEMO  "+s.name)
	clock := now.Format("15:04:05")
	drawText(img, Width-14-len(clock)*12, 11, 2, white, clock)

	// A window with what has happened on this desktop.
	win := image.Rect(120, 90, 1160, 640)
	fill(img, win.Add(image.Pt(6, 8)), color.RGBA{0, 0, 0, 90})
	fill(img, win, color.RGBA{246, 247, 249, 255})
	fill(img, image.Rect(win.Min.X, win.Min.Y, win.Max.X, win.Min.Y+40), hsv(s.hue, 0.55, 0.62))
	drawText(img, win.Min.X+16, win.Min.Y+12, 2, white, "NOTES - "+s.name)
	ink := color.RGBA{30, 34, 40, 255}
	y := win.Min.Y + 70
	typed := string(s.typed)
	if len(s.typed) > 56 {
		typed = "..." + string(s.typed[len(s.typed)-53:])
	}
	drawText(img, win.Min.X+24, y, 3, ink, "TYPED: "+typed)
	y += 50
	drawText(img, win.Min.X+24, y, 3, ink, "LAST KEY: "+s.lastKey)
	y += 50
	drawText(img, win.Min.X+24, y, 3, ink, fmt.Sprintf("ACTIONS: %d   SCROLL: %d", s.actions, s.scroll))
	y += 50
	if s.lastBy != "" {
		drawText(img, win.Min.X+24, y, 3, ink, "LAST: "+s.lastBy+" "+s.lastWhat)
	}
	// Striped rows that move with scrolling.
	rows := image.Rect(win.Min.X+24, win.Min.Y+300, win.Max.X-24, win.Max.Y-24)
	for i := 0; i < 12; i++ {
		ry := rows.Min.Y + ((i*20-s.scroll*10)%224+224)%224
		if ry+16 > rows.Max.Y {
			continue
		}
		fill(img, image.Rect(rows.Min.X, ry, rows.Min.X+200+((i*137)%600), ry+14), color.RGBA{214, 218, 226, 255})
	}

	// A bar that moves smoothly, to show the frame rate of a live view.
	t := float64(now.UnixMilli()%4000) / 4000
	bx := 120 + int(t*float64(1040-160))
	fill(img, image.Rect(120, 680, 1160, 692), color.RGBA{0, 0, 0, 70})
	fill(img, image.Rect(bx, 680, bx+160, 692), hsv(s.hue+40, 0.7, 0.95))
	drawText(img, 120, 712, 2, dim, "THIS SCREEN IS DRAWN BY ADF CONSOLE --DEMO. NO VM IS RUNNING.")

	// Recent clicks: agents' in the desktop's colour, people's in white.
	for _, m := range s.marks {
		age := now.Sub(m.at).Seconds()
		if age > 3 {
			continue
		}
		c := hsv(s.hue+180, 0.8, 1)
		if m.byUser {
			c = white
		}
		r := 10 + int(age*12)
		ring(img, m.x, m.y, r, 3, c)
	}
	// The pointer.
	pointer(img, s.cursorX, s.cursorY)
	return img
}

func ring(img *image.RGBA, cx, cy, r, w int, c color.Color) {
	for y := cy - r - w; y <= cy+r+w; y++ {
		for x := cx - r - w; x <= cx+r+w; x++ {
			d := math.Hypot(float64(x-cx), float64(y-cy))
			if d >= float64(r) && d <= float64(r+w) && image.Pt(x, y).In(img.Bounds()) {
				img.Set(x, y, c)
			}
		}
	}
}

func pointer(img *image.RGBA, x, y int) {
	for row := 0; row < 18; row++ {
		for col := 0; col <= row*2/3; col++ {
			c := color.RGBA{255, 255, 255, 255}
			if col == 0 || col == row*2/3 || row == 17 {
				c = color.RGBA{0, 0, 0, 255}
			}
			if p := image.Pt(x+col, y+row); p.In(img.Bounds()) {
				img.Set(p.X, p.Y, c)
			}
		}
	}
}

func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	if quality < 1 || quality > 100 {
		quality = 60
	}
	var buf bytes.Buffer
	err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality})
	return buf.Bytes(), err
}

func encodePNG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	err := png.Encode(&buf, img)
	return buf.Bytes(), err
}
