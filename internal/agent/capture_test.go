package agent

import (
	"image/color"
	"testing"
)

func TestConvertZPixmapCommonLayout(t *testing.T) {
	// Two pixels per row plus 4 bytes of padding, little-endian B, G, R, X.
	data := []byte{
		0x30, 0x20, 0x10, 0x00, 0xff, 0x00, 0x00, 0x00, 0, 0, 0, 0,
		0x00, 0xff, 0x00, 0x00, 0x00, 0x00, 0xff, 0x00, 0, 0, 0, 0,
	}
	img, err := ConvertZPixmap(data, 2, 2, 32, 96, true, 0xff0000, 0xff00, 0xff)
	if err != nil {
		t.Fatal(err)
	}
	want := []color.RGBA{{0x10, 0x20, 0x30, 0xff}, {0, 0, 0xff, 0xff}, {0, 0xff, 0, 0xff}, {0xff, 0, 0, 0xff}}
	for i, w := range want {
		if got := img.RGBAAt(i%2, i/2); got != w {
			t.Fatalf("pixel %d = %v, want %v", i, got, w)
		}
	}
}

func TestConvertZPixmapGenericLayouts(t *testing.T) {
	// 16-bit 5:6:5, big-endian: pure red, then pure green.
	img, err := ConvertZPixmap([]byte{0xf8, 0x00, 0x07, 0xe0}, 2, 1, 16, 16, false, 0xf800, 0x07e0, 0x001f)
	if err != nil {
		t.Fatal(err)
	}
	if got := img.RGBAAt(0, 0); got != (color.RGBA{0xff, 0, 0, 0xff}) {
		t.Fatalf("red = %v", got)
	}
	if got := img.RGBAAt(1, 0); got != (color.RGBA{0, 0xff, 0, 0xff}) {
		t.Fatalf("green = %v", got)
	}
	// 32-bit with red in the low byte (an RGBX visual).
	img, err = ConvertZPixmap([]byte{0x11, 0x22, 0x33, 0x00}, 1, 1, 32, 32, true, 0xff, 0xff00, 0xff0000)
	if err != nil {
		t.Fatal(err)
	}
	if got := img.RGBAAt(0, 0); got != (color.RGBA{0x11, 0x22, 0x33, 0xff}) {
		t.Fatalf("rgbx = %v", got)
	}
}

func TestConvertZPixmapRejectsShortData(t *testing.T) {
	if _, err := ConvertZPixmap(make([]byte, 10), 4, 4, 32, 32, true, 0xff0000, 0xff00, 0xff); err == nil {
		t.Fatal("short data must be refused")
	}
	if _, err := ConvertZPixmap(make([]byte, 64), 4, 4, 8, 8, true, 0, 0, 0); err == nil {
		t.Fatal("8 bits per pixel must be refused")
	}
}
