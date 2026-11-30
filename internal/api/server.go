package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/activity"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/httpauth"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
)

// ServerOptions configures the API server. Only Fleet and Token are required.
type ServerOptions struct {
	Fleet service.Fleet
	Token string
	Info  func() Info
	// Recorder receives events posted by front ends, and actions of API clients that name
	// themselves with the X-Adf-Source header (SDKs).
	Recorder activity.Recorder
	// Touch marks a desktop as used, so API calls keep it from being paused as idle.
	Touch func(desktop string)
	// Subscribe streams new events for GET /v1/events/stream.
	Subscribe func(buffer int) (<-chan activity.Event, func())
	// ActivityPath serves past events for GET /v1/events.
	ActivityPath string
	// IdempotencyDir is where the journal of started POST keys is kept (the daemon's state
	// directory); empty keeps them in memory only.
	IdempotencyDir string
	// Stream pushes JPEG frames of a desktop to fn until ctx ends; nil makes the stream
	// endpoint poll screenshots instead.
	Stream func(ctx context.Context, desktop string, fps, quality int, fn func(jpeg []byte) error) error
	// Agents reports guest agent connections for GET /v1/agents.
	Agents func() any
	// Shutdown stops the daemon, for POST /v1/shutdown.
	Shutdown func()
	// Browser serves the browser routes and the DevTools proxy; nil leaves them out.
	Browser BrowserBackend
	// Egress serves the egress routes; nil leaves them out.
	Egress service.Egress
	// Recordings serves the recording routes; nil leaves them out.
	Recordings service.Recordings
}

// Server serves the v1 API.
type Server struct {
	opts ServerOptions
}

// NewServer returns an API server.
func NewServer(o ServerOptions) *Server { return &Server{opts: o} }

// Handler returns the API's routes, all behind the bearer token.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/info", s.info)
	mux.HandleFunc("GET /v1/template", s.templateState)
	mux.HandleFunc("POST /v1/template/ensure", s.progress(func(ctx context.Context, _ *http.Request) (any, error) {
		return struct{}{}, s.opts.Fleet.EnsureTemplate(ctx)
	}))
	mux.HandleFunc("POST /v1/template/warm", s.progress(func(ctx context.Context, _ *http.Request) (any, error) {
		return struct{}{}, s.opts.Fleet.WarmTemplate(ctx)
	}))
	mux.HandleFunc("GET /v1/capacity", s.capacity)
	mux.HandleFunc("GET /v1/desktops", s.list)
	mux.HandleFunc("POST /v1/desktops", s.progress(s.create))
	s.forkRoutes(mux)
	mux.HandleFunc("DELETE /v1/desktops/{name}", s.simple(func(ctx context.Context, name string) error {
		return s.opts.Fleet.Delete(ctx, name)
	}))
	mux.HandleFunc("POST /v1/desktops/{name}/start", s.progress(func(ctx context.Context, r *http.Request) (any, error) {
		return struct{}{}, s.opts.Fleet.Start(ctx, r.PathValue("name"))
	}))
	mux.HandleFunc("POST /v1/desktops/{name}/stop", s.simple(func(ctx context.Context, name string) error {
		return s.opts.Fleet.Stop(ctx, name)
	}))
	mux.HandleFunc("POST /v1/desktops/{name}/sleep", s.sleep)
	mux.HandleFunc("GET /v1/desktops/{name}/usage", s.usage)
	mux.HandleFunc("GET /v1/desktops/{name}/screenshot", s.screenshot)
	mux.HandleFunc("GET /v1/desktops/{name}/stream", s.stream)
	mux.HandleFunc("POST /v1/desktops/{name}/act", s.act)
	mux.HandleFunc("POST /v1/desktops/{name}/exec", s.exec)
	mux.HandleFunc("POST /v1/events", s.postEvent)
	mux.HandleFunc("GET /v1/events", s.events)
	mux.HandleFunc("GET /v1/events/stream", s.eventStream)
	mux.HandleFunc("GET /v1/agents", s.agents)
	mux.HandleFunc("POST /v1/shutdown", s.shutdown)
	s.browserRoutes(mux)
	s.egressRoutes(mux)
	s.recordingRoutes(mux)
	authed := httpauth.RequireToken(s.opts.Token, idempotentIn(withSource(mux), s.opts.IdempotencyDir))
	outer := http.NewServeMux()
	outer.Handle("/", authed)
	// The DevTools proxy checks the token itself: it also takes it from the URL.
	outer.Handle("/v1/desktops/{name}/cdp", s.CDPHandler())
	outer.Handle("/v1/desktops/{name}/cdp/{rest...}", s.CDPHandler())
	return outer
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	status, we := toWire(err)
	writeJSON(w, status, we)
}

func decode(w http.ResponseWriter, r *http.Request, max int64, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, max)).Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, WireError{Message: "bad request body: " + err.Error(), Kind: KindInvalidInput})
		return false
	}
	return true
}

func (s *Server) touch(name string) {
	if s.opts.Touch != nil && fleet.ValidateName(name) == nil {
		s.opts.Touch(name)
	}
}

// sdkRecord records an action by an API client that named itself, such as an SDK. Front
// ends built on the Go client record their own, higher-level events instead.
func (s *Server) sdkRecord(r *http.Request, desktop, action, detail string, start time.Time, err error) {
	src := r.Header.Get("X-Adf-Source")
	if src == "" || s.opts.Recorder == nil {
		return
	}
	e := activity.Event{Time: start, Desktop: desktop, Source: src, Action: action, Detail: detail,
		OK: err == nil, DurationMS: time.Since(start).Milliseconds()}
	if err != nil {
		e.Error = err.Error()
	}
	s.opts.Recorder.Record(e)
}

func (s *Server) info(w http.ResponseWriter, _ *http.Request) {
	info := Info{PauseUnsupported: s.opts.Fleet.PauseUnsupported()}
	if s.opts.Info != nil {
		info = s.opts.Info()
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) templateState(w http.ResponseWriter, r *http.Request) {
	st, err := s.opts.Fleet.TemplateState(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"state": st})
}

func (s *Server) capacity(w http.ResponseWriter, r *http.Request) {
	c, err := s.opts.Fleet.Capacity(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	ds, err := s.opts.Fleet.List(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	if ds == nil {
		ds = []fleet.Desktop{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"desktops": ds})
}

func (s *Server) create(ctx context.Context, r *http.Request) (any, error) {
	var body struct {
		Name    string `json:"name"`
		Profile string `json:"profile"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		return nil, fmt.Errorf("%w: send JSON like {\"name\": \"agent-1\"}", computer.ErrInvalid)
	}
	return s.opts.Fleet.Create(ctx, body.Name, fleet.CreateOptions{Profile: body.Profile})
}

// simple serves a call on one desktop that returns nothing.
func (s *Server) simple(fn func(ctx context.Context, name string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(r.Context(), r.PathValue("name")); err != nil {
			writeErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) sleep(w http.ResponseWriter, r *http.Request) {
	how, err := s.opts.Fleet.Sleep(r.Context(), r.PathValue("name"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"result": how})
}

// progress serves a long call. A client that accepts application/x-ndjson gets one
// {"progress": "..."} line per step as it happens, then {"result": ...} or {"error": ...};
// that keeps MCP clients waiting through the first template build. Other clients get the
// result as ordinary JSON.
func (s *Server) progress(fn func(ctx context.Context, r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept"), "application/x-ndjson") {
			v, err := fn(r.Context(), r)
			if err != nil {
				writeErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, v)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		var mu sync.Mutex
		enc := json.NewEncoder(w)
		line := func(v any) {
			mu.Lock()
			defer mu.Unlock()
			_ = enc.Encode(v)
			if flusher != nil {
				flusher.Flush()
			}
		}
		ctx := fleet.WithProgress(r.Context(), func(msg string) { line(map[string]string{"progress": msg}) })
		v, err := fn(ctx, r)
		if err != nil {
			_, we := toWire(err)
			line(map[string]any{"error": we})
			return
		}
		line(map[string]any{"result": v})
	}
}

func (s *Server) usage(w http.ResponseWriter, r *http.Request) {
	u, err := s.opts.Fleet.Usage(r.Context(), r.PathValue("name"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, u)
}

func (s *Server) screenshot(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := fleet.ValidateName(name); err != nil {
		writeErr(w, err)
		return
	}
	s.touch(name)
	c := s.opts.Fleet.Computer(name)
	start := time.Now()
	var img []byte
	var err error
	ctype := "image/png"
	switch q := r.URL.Query(); q.Get("format") {
	case "", "png":
		img, err = c.Screenshot(r.Context())
	case "jpeg", "jpg":
		quality := 70
		if v := q.Get("quality"); v != "" {
			if quality, err = strconv.Atoi(v); err != nil {
				err = fmt.Errorf("%w: quality %q", computer.ErrInvalid, v)
			}
		}
		if err == nil {
			img, err = c.ScreenshotJPEG(r.Context(), quality)
		}
		ctype = "image/jpeg"
	default:
		err = fmt.Errorf("%w: format must be png or jpeg", computer.ErrInvalid)
	}
	s.sdkRecord(r, name, "screenshot", "", start, err)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(img)
}

// stream serves live frames as multipart/x-mixed-replace JPEG (MJPEG), which an <img> tag
// or any MJPEG client can show directly.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := fleet.ValidateName(name); err != nil {
		writeErr(w, err)
		return
	}
	fps, quality := 5, 60
	if v, err := strconv.Atoi(r.URL.Query().Get("fps")); err == nil && v >= 1 && v <= 30 {
		fps = v
	}
	if v, err := strconv.Atoi(r.URL.Query().Get("quality")); err == nil && v >= 1 && v <= 100 {
		quality = v
	}
	mw := multipart.NewWriter(w)
	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary="+mw.Boundary())
	w.Header().Set("Cache-Control", "no-store")
	flusher, _ := w.(http.Flusher)
	send := func(jpeg []byte) error {
		part, err := mw.CreatePart(textproto.MIMEHeader{
			"Content-Type":   {"image/jpeg"},
			"Content-Length": {strconv.Itoa(len(jpeg))},
		})
		if err != nil {
			return err
		}
		if _, err := part.Write(jpeg); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		s.touch(name)
		return nil
	}
	ctx := r.Context()
	var err error
	if s.opts.Stream != nil {
		err = s.opts.Stream(ctx, name, fps, quality, send)
	}
	if s.opts.Stream == nil || (err != nil && ctx.Err() == nil) {
		err = pollStream(ctx, s.opts.Fleet.Computer(name), fps, quality, send)
	}
	_ = err // the client went away or the desktop stopped; the response just ends
}

// pollStream sends a screenshot fps times a second, skipping frames identical to the last.
func pollStream(ctx context.Context, c computer.Actions, fps, quality int, send func([]byte) error) error {
	ticker := time.NewTicker(time.Second / time.Duration(fps))
	defer ticker.Stop()
	var last []byte
	for {
		frame, err := c.ScreenshotJPEG(ctx, quality)
		if err != nil {
			return err
		}
		if !bytes.Equal(frame, last) {
			if err := send(frame); err != nil {
				return err
			}
			last = frame
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Server) act(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := fleet.ValidateName(name); err != nil {
		writeErr(w, err)
		return
	}
	var a Action
	if !decode(w, r, 1<<20, &a) {
		return
	}
	s.touch(name)
	start := time.Now()
	res, err := Apply(r.Context(), s.opts.Fleet.Computer(name), a)
	detail := ""
	if a.Action == ActType {
		detail = fmt.Sprintf("%d characters", len([]rune(a.Text))) // typed text can be a password
	}
	s.sdkRecord(r, name, a.Action, detail, start, err)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// Apply performs one Action on c.
func Apply(ctx context.Context, c computer.Actions, a Action) (ActResult, error) {
	b := computer.Button(a.Button)
	dir := computer.Direction(a.Direction)
	var err error
	switch a.Action {
	case ActMove:
		err = c.Move(ctx, a.X, a.Y)
	case ActClick:
		err = c.Click(ctx, a.X, a.Y, b)
	case ActDoubleClick:
		err = c.DoubleClick(ctx, a.X, a.Y, b)
	case ActClickAt:
		err = c.ClickAt(ctx, a.At, b, a.Times)
	case ActMouseDown:
		err = c.MouseDown(ctx, a.At, b)
	case ActMouseUp:
		err = c.MouseUp(ctx, a.At, b)
	case ActDrag:
		err = c.Drag(ctx, a.X, a.Y, a.ToX, a.ToY)
	case ActDragPath:
		err = c.DragPath(ctx, a.Path, b)
	case ActDragTo:
		err = c.DragTo(ctx, a.X, a.Y, b)
	case ActScroll:
		err = c.Scroll(ctx, a.X, a.Y, dir, a.Amount)
	case ActScrollAt:
		err = c.ScrollAt(ctx, a.At, dir, a.Amount)
	case ActType:
		err = c.Type(ctx, a.Text)
	case ActKey:
		err = c.Key(ctx, a.Keys)
	case ActKeyDown:
		err = c.KeyDown(ctx, a.Keys)
	case ActKeyUp:
		err = c.KeyUp(ctx, a.Keys)
	case ActCursorPosition:
		x, y, err := c.CursorPosition(ctx)
		return ActResult{X: x, Y: y}, err
	default:
		err = fmt.Errorf("%w: unknown action %q", computer.ErrInvalid, a.Action)
	}
	return ActResult{}, err
}

func (s *Server) exec(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := fleet.ValidateName(name); err != nil {
		writeErr(w, err)
		return
	}
	var req ExecRequest
	if !decode(w, r, 512<<20, &req) {
		return
	}
	if len(req.Argv) == 0 {
		writeJSON(w, http.StatusBadRequest, WireError{Message: "argv is empty", Kind: KindInvalidInput})
		return
	}
	s.touch(name)
	var stdin io.Reader
	if req.HasStdin || req.Stdin != nil {
		stdin = bytes.NewReader(req.Stdin)
	}
	start := time.Now()
	out, err := s.opts.Fleet.ExecStdin(r.Context(), name, stdin, req.Argv...)
	s.sdkRecord(r, name, "run_command", strings.Join(req.Argv, " "), start, err)
	var ee *runner.ExitError
	if errors.As(err, &ee) {
		_, we := toWire(err)
		we.Stdout = out
		writeJSON(w, http.StatusOK, we)
		return
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ExecResponse{Stdout: out})
}

func (s *Server) postEvent(w http.ResponseWriter, r *http.Request) {
	var e activity.Event
	if !decode(w, r, 1<<16, &e) {
		return
	}
	if s.opts.Recorder != nil {
		s.opts.Recorder.Record(e)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	if s.opts.ActivityPath == "" {
		writeJSON(w, http.StatusOK, map[string]any{"events": []activity.Event{}, "cursor": 0})
		return
	}
	var (
		evs    []activity.Event
		cursor int64
		err    error
	)
	if c := r.URL.Query().Get("cursor"); c != "" {
		n, perr := strconv.ParseInt(c, 10, 64)
		if perr != nil || n < 0 {
			writeJSON(w, http.StatusBadRequest, WireError{Message: "cursor must be a non-negative integer", Kind: KindInvalidInput})
			return
		}
		evs, cursor, err = activity.ReadFrom(s.opts.ActivityPath, n)
	} else {
		evs, cursor, err = activity.Recent(s.opts.ActivityPath, 200)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	if evs == nil {
		evs = []activity.Event{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": evs, "cursor": cursor})
}

// eventStream serves new events as server-sent events.
func (s *Server) eventStream(w http.ResponseWriter, r *http.Request) {
	if s.opts.Subscribe == nil {
		writeJSON(w, http.StatusNotImplemented, WireError{Message: "no event stream", Kind: KindInternal})
		return
	}
	ch, cancel := s.opts.Subscribe(256)
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e, ok := <-ch:
			if !ok {
				return
			}
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: activity\ndata: %s\n\n", b)
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func (s *Server) agents(w http.ResponseWriter, _ *http.Request) {
	var v any = []any{}
	if s.opts.Agents != nil {
		v = s.opts.Agents()
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": v})
}

func (s *Server) shutdown(w http.ResponseWriter, _ *http.Request) {
	if s.opts.Shutdown == nil {
		writeJSON(w, http.StatusNotImplemented, WireError{Message: "shutdown is not available", Kind: KindInternal})
		return
	}
	w.WriteHeader(http.StatusAccepted)
	go s.opts.Shutdown()
}
