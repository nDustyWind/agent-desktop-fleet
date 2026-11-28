package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math/bits"
	"sync"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// X11Capturer reads the root window straight from the X server with GetImage: no scrot
// process, no temp file. It keeps one connection and reconnects after an error.
type X11Capturer struct {
	Display string

	mu   sync.Mutex
	conn *xgb.Conn
}

// Capture implements Capturer.
func (c *X11Capturer) Capture(context.Context) (image.Image, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		conn, err := xgb.NewConnDisplay(c.Display)
		if err != nil {
			return nil, fmt.Errorf("connect to X display %s: %w", c.Display, err)
		}
		c.conn = conn
	}
	img, err := c.grab()
	if err != nil {
		c.conn.Close()
		c.conn = nil
	}
	return img, err
}

func (c *X11Capturer) grab() (*image.RGBA, error) {
	setup := xproto.Setup(c.conn)
	screen := setup.DefaultScreen(c.conn)
	w, h := screen.WidthInPixels, screen.HeightInPixels
	reply, err := xproto.GetImage(c.conn, xproto.ImageFormatZPixmap, xproto.Drawable(screen.Root),
		0, 0, w, h, 0xffffffff).Reply()
	if err != nil {
		return nil, fmt.Errorf("GetImage: %w", err)
	}
	var bpp, pad int
	for _, f := range setup.PixmapFormats {
		if f.Depth == reply.Depth {
			bpp, pad = int(f.BitsPerPixel), int(f.ScanlinePad)
		}
	}
	if bpp == 0 {
		return nil, fmt.Errorf("no pixmap format for depth %d", reply.Depth)
	}
	var vis *xproto.VisualInfo
	for _, d := range screen.AllowedDepths {
		for i := range d.Visuals {
			if d.Visuals[i].VisualId == reply.Visual {
				vis = &d.Visuals[i]
			}
		}
	}
	if vis == nil {
		return nil, fmt.Errorf("visual %d not found", reply.Visual)
	}
	return ConvertZPixmap(reply.Data, int(w), int(h), bpp, pad, setup.ImageByteOrder == xproto.ImageOrderLSBFirst,
		vis.RedMask, vis.GreenMask, vis.BlueMask)
}

// ConvertZPixmap turns X11 ZPixmap data of a TrueColor visual into an opaque RGBA image.
// bpp is bits per pixel (16, 24 or 32), pad the scanline padding in bits, lsb the image
// byte order, and the masks the visual's channel masks.
func ConvertZPixmap(data []byte, w, h, bpp, pad int, lsb bool, rmask, gmask, bmask uint32) (*image.RGBA, error) {
	if bpp != 16 && bpp != 24 && bpp != 32 {
		return nil, fmt.Errorf("unsupported %d bits per pixel", bpp)
	}
	if pad <= 0 {
		pad = bpp
	}
	stride := ((w*bpp + pad - 1) / pad) * pad / 8
	if len(data) < stride*h {
		return nil, fmt.Errorf("image data is %d bytes, want at least %d", len(data), stride*h)
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	// The common case (Xvfb at depth 24): little-endian 32-bit pixels laid out B, G, R, X.
	if bpp == 32 && lsb && rmask == 0xff0000 && gmask == 0xff00 && bmask == 0xff {
		for y := 0; y < h; y++ {
			src := data[y*stride : y*stride+w*4]
			dst := img.Pix[y*img.Stride : y*img.Stride+w*4]
			for x := 0; x < w*4; x += 4 {
				dst[x], dst[x+1], dst[x+2], dst[x+3] = src[x+2], src[x+1], src[x], 0xff
			}
		}
		return img, nil
	}
	rs, rw := maskShape(rmask)
	gs, gw := maskShape(gmask)
	bs, bw := maskShape(bmask)
	if rw == 0 || gw == 0 || bw == 0 {
		return nil, errors.New("visual is not TrueColor")
	}
	bytesPP := bpp / 8
	for y := 0; y < h; y++ {
		row := data[y*stride:]
		for x := 0; x < w; x++ {
			p := row[x*bytesPP : x*bytesPP+bytesPP]
			var v uint32
			for i := 0; i < bytesPP; i++ {
				if lsb {
					v |= uint32(p[i]) << (8 * i)
				} else {
					v = v<<8 | uint32(p[i])
				}
			}
			o := y*img.Stride + x*4
			img.Pix[o] = scale(v&rmask>>rs, rw)
			img.Pix[o+1] = scale(v&gmask>>gs, gw)
			img.Pix[o+2] = scale(v&bmask>>bs, bw)
			img.Pix[o+3] = 0xff
		}
	}
	return img, nil
}

// maskShape returns the shift and width of a contiguous bit mask.
func maskShape(m uint32) (shift, width int) {
	if m == 0 {
		return 0, 0
	}
	shift = bits.TrailingZeros32(m)
	return shift, bits.OnesCount32(m)
}

// scale stretches a width-bit channel value to 8 bits.
func scale(v uint32, width int) byte {
	switch {
	case width == 8:
		return byte(v)
	case width > 8:
		return byte(v >> (width - 8))
	}
	max := uint32(1)<<width - 1
	return byte(v * 255 / max)
}

// scrotCapturer captures through scrot, as adf did before the agent existed.
type scrotCapturer struct {
	display string
	exec    ExecFunc
}

const scrotScript = `f=$(mktemp /tmp/adf-shot-XXXXXX) || exit 1
scrot -o -z "$f.png" && cat "$f.png"
rc=$?
rm -f "$f" "$f.png"
exit $rc`

func (c *scrotCapturer) Capture(ctx context.Context) (image.Image, error) {
	out, stderr, code, err := c.exec(ctx, []string{"sh", "-c", scrotScript}, []string{"DISPLAY=" + c.display}, nil)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("scrot exited %d: %s", code, bytes.TrimSpace(stderr))
	}
	return png.Decode(bytes.NewReader(out))
}

// fallbackCapturer uses first and, when it fails, second.
type fallbackCapturer struct {
	first, second Capturer
}

func (c *fallbackCapturer) Capture(ctx context.Context) (image.Image, error) {
	img, err := c.first.Capture(ctx)
	if err == nil {
		return img, nil
	}
	img, err2 := c.second.Capture(ctx)
	if err2 != nil {
		return nil, fmt.Errorf("%v; fallback: %w", err, err2)
	}
	return img, nil
}
