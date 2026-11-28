// Package agent is adf-agent, the program that runs inside each desktop and serves the
// agentproto protocol over one byte stream. It replaces a runtime exec per action (a new
// host process, a new guest process and a temp file per screenshot) with one long-lived
// connection: commands start as local processes in the guest, screenshots are read straight
// from the X server, and screen frames can be pushed to the host as they change.
//
// It deliberately imports nothing from the host side of adf, so the guest binary stays small.
package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
)

// ExecFunc runs argv with extra environment and stdin, and returns its output and exit code.
// err is for failures to run at all; a non-zero exit is not an error.
type ExecFunc func(ctx context.Context, argv, env []string, stdin []byte) (stdout, stderr []byte, code int, err error)

// Capturer reads the screen.
type Capturer interface {
	Capture(ctx context.Context) (image.Image, error)
}

// Options configures the agent.
type Options struct {
	Display string   // X display, such as ":1"
	Exec    ExecFunc // nil runs real processes
	// Capture reads the screen; nil reads it from the X server and falls back to scrot.
	Capture Capturer
	ProcDir string    // where /proc is; "" means /proc
	Log     io.Writer // diagnostics; nil discards them. Never stdout: that is the protocol.
	// MaxConcurrent caps requests handled at once; 0 means 64.
	MaxConcurrent int
	// Egress is the local proxy, shared by every connection this process serves. Nil gives
	// each Serve call its own, stopped when it returns.
	Egress *EgressHub
}

// Serve speaks the protocol on r and w until r ends or ctx is done. It sends the hello
// frame first.
func Serve(ctx context.Context, r io.Reader, w io.Writer, o Options) error {
	if o.Display == "" {
		o.Display = ":1"
	}
	if o.ProcDir == "" {
		o.ProcDir = "/proc"
	}
	if o.Log == nil {
		o.Log = io.Discard
	}
	if o.MaxConcurrent <= 0 {
		o.MaxConcurrent = 64
	}
	captureName := "custom"
	if o.Exec == nil {
		o.Exec = runProcess
	}
	if o.Capture == nil {
		o.Capture = &fallbackCapturer{
			first:  &X11Capturer{Display: o.Display},
			second: &scrotCapturer{display: o.Display, exec: o.Exec},
		}
		captureName = "x11"
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := &server{opts: o, w: w, streams: map[uint64]context.CancelFunc{}, sem: make(chan struct{}, o.MaxConcurrent)}
	s.hub = o.Egress
	if s.hub == nil {
		s.hub = &EgressHub{Log: o.Log}
		defer s.hub.Close()
	}
	defer s.hub.detach(s)
	defer s.failOpens()

	hello := agentproto.Hello{Proto: agentproto.Proto, Version: agentproto.AgentVersion, Arch: runtime.GOARCH,
		Display: o.Display, Capture: captureName}
	if img, err := o.Capture.Capture(ctx); err == nil {
		hello.Width, hello.Height = img.Bounds().Dx(), img.Bounds().Dy()
	}
	if err := s.send(agentproto.Header{Type: agentproto.TypeHello, Result: mustJSON(hello)}, nil); err != nil {
		return err
	}

	br := bufio.NewReaderSize(r, 64<<10)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel() // stop streams and running commands before waiting for them
	defer s.chans.FailAll(agentproto.ErrChannelClosed)
	for {
		h, body, err := agentproto.ReadFrame(br)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || ctx.Err() != nil {
				return nil
			}
			return err
		}
		if s.chans.Dispatch(h, body, s.send) {
			continue
		}
		if h.Type == agentproto.TypeResponse && h.ID&agentproto.GuestIDBit != 0 {
			s.answered(h)
			continue
		}
		if h.Type != agentproto.TypeRequest {
			continue
		}
		select {
		case s.sem <- struct{}{}:
		case <-ctx.Done():
			return nil
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-s.sem }()
			s.handle(ctx, h, body)
		}()
	}
}

type server struct {
	opts Options
	wmu  sync.Mutex
	w    io.Writer

	smu        sync.Mutex
	streams    map[uint64]context.CancelFunc
	nextStream uint64

	sem chan struct{}

	cpuMu   sync.Mutex
	cpuPrev *cpuSample

	chans agentproto.Channels

	hub   *EgressHub
	opens openState
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only fixed protocol types are marshalled
	}
	return b
}

func (s *server) send(h agentproto.Header, body []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return agentproto.WriteFrame(s.w, h, body)
}

func (s *server) reply(id uint64, result any, body []byte) {
	if err := s.send(agentproto.Header{Type: agentproto.TypeResponse, ID: id, Result: mustJSON(result)}, body); err != nil {
		fmt.Fprintf(s.opts.Log, "adf-agent: write response: %v\n", err)
	}
}

func (s *server) fail(id uint64, code, format string, args ...any) {
	e := &agentproto.Error{Code: code, Message: fmt.Sprintf(format, args...)}
	if err := s.send(agentproto.Header{Type: agentproto.TypeResponse, ID: id, Error: e}, nil); err != nil {
		fmt.Fprintf(s.opts.Log, "adf-agent: write error response: %v\n", err)
	}
}

func (s *server) handle(ctx context.Context, h agentproto.Header, body []byte) {
	decode := func(v any) bool {
		if len(h.Params) == 0 {
			return true
		}
		if err := json.Unmarshal(h.Params, v); err != nil {
			s.fail(h.ID, agentproto.CodeBadRequest, "params for %s: %v", h.Method, err)
			return false
		}
		return true
	}
	switch h.Method {
	case agentproto.MethodPing:
		s.reply(h.ID, struct{}{}, nil)
	case agentproto.MethodExec:
		var p agentproto.ExecParams
		if decode(&p) {
			s.exec(ctx, h.ID, p, body)
		}
	case agentproto.MethodCapture:
		var p agentproto.CaptureParams
		if decode(&p) {
			s.capture(ctx, h.ID, p)
		}
	case agentproto.MethodStats:
		st, err := s.stats(ctx)
		if err != nil {
			s.fail(h.ID, agentproto.CodeFailed, "%v", err)
			return
		}
		s.reply(h.ID, st, nil)
	case agentproto.MethodStreamStart:
		var p agentproto.StreamParams
		if decode(&p) {
			s.streamStart(ctx, h.ID, p)
		}
	case agentproto.MethodStreamStop:
		var p agentproto.StreamStopParams
		if decode(&p) {
			s.smu.Lock()
			if stop, ok := s.streams[p.StreamID]; ok {
				stop()
				delete(s.streams, p.StreamID)
			}
			s.smu.Unlock()
			s.reply(h.ID, struct{}{}, nil)
		}
	case agentproto.MethodReadFile:
		var p agentproto.FileParams
		if decode(&p) {
			data, err := os.ReadFile(p.Path)
			if err != nil {
				s.fail(h.ID, agentproto.CodeFailed, "%v", err)
				return
			}
			s.reply(h.ID, struct{}{}, data)
		}
	case agentproto.MethodWriteFile:
		var p agentproto.FileParams
		if decode(&p) {
			if err := writeFileAtomic(p.Path, body, p.Mode); err != nil {
				s.fail(h.ID, agentproto.CodeFailed, "%v", err)
				return
			}
			s.reply(h.ID, struct{}{}, nil)
		}
	case agentproto.MethodDial:
		var p agentproto.DialParams
		if decode(&p) {
			s.dial(ctx, h.ID, p)
		}
	case agentproto.MethodEgress:
		s.egress(h.ID, h.Params)
	default:
		s.fail(h.ID, agentproto.CodeUnknownMethod, "unknown method %q", h.Method)
	}
}

func (s *server) exec(ctx context.Context, id uint64, p agentproto.ExecParams, stdin []byte) {
	if len(p.Argv) == 0 {
		s.fail(id, agentproto.CodeBadRequest, "exec needs argv")
		return
	}
	if p.TimeoutMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(p.TimeoutMS)*time.Millisecond)
		defer cancel()
	}
	env := p.Env
	if addr := s.hub.Addr(); addr != "" {
		env = append(ProxyEnv(addr), env...) // the caller's own settings come last and win
	}
	stdout, stderr, code, err := s.opts.Exec(ctx, p.Argv, env, stdin)
	if err != nil {
		s.fail(id, agentproto.CodeFailed, "run %s: %v", p.Argv[0], err)
		return
	}
	s.reply(id, agentproto.ExecResult{ExitCode: code, Stderr: stderr}, stdout)
}

// execWaitDelay is how long an exec waits for its output to close after the program exits.
const execWaitDelay = 2 * time.Second

// runProcess runs a real process. A program that cannot be found exits 127, as in a shell.
func runProcess(ctx context.Context, argv, env []string, stdin []byte) ([]byte, []byte, int, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// A program that leaves a background child holding its output open (`cmd &`) would
	// otherwise keep the request waiting until that child exits.
	cmd.WaitDelay = execWaitDelay
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil {
		if code := cmd.ProcessState.ExitCode(); code != 0 {
			return stdout.Bytes(), stderr.Bytes(), code, nil
		}
		err = nil
	}
	var ee *exec.ExitError
	switch {
	case err == nil:
		return stdout.Bytes(), stderr.Bytes(), 0, nil
	case errors.As(err, &ee):
		code := ee.ExitCode()
		if code < 0 { // killed by a signal, for example on timeout
			code = 137
		}
		return stdout.Bytes(), stderr.Bytes(), code, nil
	case errors.Is(err, exec.ErrNotFound):
		return nil, []byte(err.Error()), 127, nil
	default:
		return nil, nil, 0, err
	}
}

func (s *server) capture(ctx context.Context, id uint64, p agentproto.CaptureParams) {
	img, err := s.opts.Capture.Capture(ctx)
	if err != nil {
		s.fail(id, agentproto.CodeFailed, "capture: %v", err)
		return
	}
	data, format, err := encode(img, p.Format, p.Quality)
	if err != nil {
		s.fail(id, agentproto.CodeBadRequest, "%v", err)
		return
	}
	b := img.Bounds()
	s.reply(id, agentproto.CaptureResult{Format: format, Width: b.Dx(), Height: b.Dy()}, data)
}

// encode encodes img. PNG uses the fastest compression: screenshots go to a model or a
// screen right away, and BestSpeed is several times faster at a modest size cost.
func encode(img image.Image, format string, quality int) ([]byte, string, error) {
	var buf bytes.Buffer
	switch format {
	case "", agentproto.FormatPNG:
		enc := png.Encoder{CompressionLevel: png.BestSpeed}
		if err := enc.Encode(&buf, img); err != nil {
			return nil, "", err
		}
		return buf.Bytes(), agentproto.FormatPNG, nil
	case agentproto.FormatJPEG, "jpg":
		if quality == 0 {
			quality = 70
		}
		if quality < 1 || quality > 100 {
			return nil, "", fmt.Errorf("jpeg quality %d out of range 1 to 100", quality)
		}
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
			return nil, "", err
		}
		return buf.Bytes(), agentproto.FormatJPEG, nil
	}
	return nil, "", fmt.Errorf("unknown image format %q (want png or jpeg)", format)
}

// pixelHash fingerprints a frame so unchanged frames are not sent again.
func pixelHash(img image.Image) uint64 {
	h := fnv.New64a()
	if rgba, ok := img.(*image.RGBA); ok {
		_, _ = h.Write(rgba.Pix)
		return h.Sum64()
	}
	b := img.Bounds()
	var px [4]byte
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			px[0], px[1], px[2] = byte(r>>8), byte(g>>8), byte(bl>>8)
			_, _ = h.Write(px[:3])
		}
	}
	return h.Sum64()
}

func (s *server) streamStart(ctx context.Context, id uint64, p agentproto.StreamParams) {
	if p.FPS < 1 || p.FPS > 30 {
		s.fail(id, agentproto.CodeBadRequest, "fps %d out of range 1 to 30", p.FPS)
		return
	}
	if p.Format == "" {
		p.Format = agentproto.FormatJPEG
	}
	if _, _, err := encode(image.NewRGBA(image.Rect(0, 0, 1, 1)), p.Format, p.Quality); err != nil {
		s.fail(id, agentproto.CodeBadRequest, "%v", err)
		return
	}
	keepalive := time.Duration(p.KeepaliveMS) * time.Millisecond
	if keepalive <= 0 {
		keepalive = 5 * time.Second
	}
	sctx, stop := context.WithCancel(ctx)
	s.smu.Lock()
	s.nextStream++
	sid := s.nextStream
	s.streams[sid] = stop
	s.smu.Unlock()
	s.reply(id, agentproto.StreamResult{StreamID: sid}, nil)

	go func() {
		defer stop()
		ticker := time.NewTicker(time.Second / time.Duration(p.FPS))
		defer ticker.Stop()
		var last uint64
		var lastSent time.Time
		for {
			img, err := s.opts.Capture.Capture(sctx)
			if err == nil {
				if h := pixelHash(img); h != last || time.Since(lastSent) >= keepalive {
					data, format, err := encode(img, p.Format, p.Quality)
					if err == nil {
						b := img.Bounds()
						hdr := agentproto.Header{Type: agentproto.TypeEvent, ID: sid, Method: agentproto.EventFrame,
							Result: mustJSON(agentproto.CaptureResult{Format: format, Width: b.Dx(), Height: b.Dy()})}
						if s.send(hdr, data) != nil {
							return
						}
						last, lastSent = h, time.Now()
					}
				}
			}
			select {
			case <-sctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func writeFileAtomic(path string, data []byte, mode uint32) error {
	if path == "" || !filepath.IsAbs(path) {
		return fmt.Errorf("path %q must be absolute", path)
	}
	if mode == 0 {
		mode = 0o644
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".adf-write-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp.Name(), os.FileMode(mode))
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), path)
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
	}
	return werr
}

// dial opens a TCP connection inside the desktop and joins it to a channel with the
// request's ID. The reply goes out before any data, so the host has the channel first.
func (s *server) dial(ctx context.Context, id uint64, p agentproto.DialParams) {
	if p.Address == "" {
		s.fail(id, agentproto.CodeBadRequest, "dial needs an address")
		return
	}
	timeout := time.Duration(p.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", p.Address)
	if err != nil {
		s.fail(id, agentproto.CodeFailed, "dial %s: %v", p.Address, err)
		return
	}
	ch := agentproto.NewChannel(id, s.send, func() { s.chans.Remove(id) })
	s.chans.Add(ch)
	s.reply(id, struct{}{}, nil)
	go func() {
		_, _ = io.Copy(ch, conn)
		_ = ch.Close()
	}()
	go func() {
		_, _ = io.Copy(conn, ch)
		_ = conn.Close()
	}()
}
