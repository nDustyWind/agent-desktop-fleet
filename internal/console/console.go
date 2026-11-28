// Package console serves the web console: a live wall of desktops, a focused view with
// takeover, metrics and the activity feed.
package console

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/activity"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/httpauth"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/recording"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

//go:embed web
var webFS embed.FS

// Options configures the console.
type Options struct {
	Token        string            // required on every /api/ request
	ActivityPath string            // activity log to show; empty disables the feed
	Recorder     activity.Recorder // records console actions; nil disables recording
	FrameMaxAge  time.Duration     // reuse a captured frame for this long (default 100 ms)
	JPEGQuality  int               // default 60
	StatsEvery   time.Duration     // metrics refresh period (default 3 s)
	IdlePause    time.Duration     // shown to people: idle desktops pause after this (0 means off)
	AdfPath      string            // shown in the empty state, for the MCP setup command
	// WebDir, when set, serves the page from this folder instead of the copy built into adf, so
	// changes to it show on reload. For working on the console.
	WebDir string
}

// Server is the console backend.
type Server struct {
	fleet  service.Fleet
	opts   Options
	frames frameCache

	statsMu sync.Mutex
	stats   map[string]desktopStats

	lastView atomic.Int64  // when the page last listed desktops (unix ns): someone has the console open
	wake     chan struct{} // tells the collector that someone just opened the console
}

// viewerGone is how long after the page's last desktop list the console counts as closed. The page
// lists desktops every 2 s while its tab is visible.
const viewerGone = 15 * time.Second

type desktopStats struct {
	CPUPercent    float64 `json:"cpu_percent"`
	MemUsedBytes  int64   `json:"mem_used_bytes"`
	MemTotalBytes int64   `json:"mem_total_bytes"`
}

type desktopJSON struct {
	Name  string        `json:"name"`
	State string        `json:"state"`
	Stats *desktopStats `json:"stats,omitempty"`
}

// New returns a console for f.
func New(f service.Fleet, opts Options) *Server {
	if opts.FrameMaxAge == 0 {
		opts.FrameMaxAge = 100 * time.Millisecond
	}
	if opts.JPEGQuality == 0 {
		opts.JPEGQuality = 60
	}
	if opts.StatsEvery == 0 {
		opts.StatsEvery = 3 * time.Second
	}
	return &Server{fleet: f, opts: opts, frames: frameCache{entries: map[string]*frameEntry{}}, stats: map[string]desktopStats{},
		wake: make(chan struct{}, 1)}
}

// Handler serves the static page without a token and the API with one.
func (s *Server) Handler() http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("GET /api/status", s.handleStatus)
	api.HandleFunc("GET /api/desktops", s.handleList)
	api.HandleFunc("POST /api/desktops", s.handleCreate)
	api.HandleFunc("DELETE /api/desktops/{name}", s.handleDelete)
	api.HandleFunc("POST /api/desktops/{name}/start", s.handleStart)
	api.HandleFunc("POST /api/desktops/{name}/stop", s.handleStop)
	api.HandleFunc("POST /api/desktops/{name}/pause", s.handlePause)
	api.HandleFunc("GET /api/desktops/{name}/screen", s.handleScreen)
	api.HandleFunc("POST /api/desktops/{name}/input", s.handleInput)
	api.HandleFunc("GET /api/activity", s.handleActivity)

	var files http.Handler
	if s.opts.WebDir != "" {
		disk := http.FileServerFS(os.DirFS(s.opts.WebDir))
		files = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store") // edits show on the next reload
			disk.ServeHTTP(w, r)
		})
	} else {
		web, err := fs.Sub(webFS, "web")
		if err != nil {
			panic(err) // the embedded directory always exists
		}
		files = http.FileServerFS(web)
	}
	root := http.NewServeMux()
	root.Handle("/api/", httpauth.RequireToken(s.opts.Token, api))
	root.Handle("/", files)
	return root
}

// RunCollector refreshes desktop metrics until ctx is done. Each sample runs two commands in every
// running desktop, so it samples only while someone has the console open, and less often in big fleets.
func (s *Server) RunCollector(ctx context.Context) {
	ticker := time.NewTicker(s.opts.StatsEvery)
	defer ticker.Stop()
	var last time.Time
	running := 0
	for {
		if s.watched() && time.Since(last) >= statsPeriod(s.opts.StatsEvery, running) {
			running = s.refreshStats(ctx)
			last = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
			last = time.Time{} // the console was just opened: sample now
		}
	}
}

// watched reports whether the page has listed desktops recently.
func (s *Server) watched() bool {
	return time.Since(time.Unix(0, s.lastView.Load())) < viewerGone
}

// statsPeriod is how often to sample: base for up to 10 running desktops, and base once more for
// every further 10, so the commands run per second stay about the same as the fleet grows.
func statsPeriod(base time.Duration, running int) time.Duration {
	if running <= 10 {
		return base
	}
	return base * time.Duration((running+9)/10)
}

// refreshStats samples every running desktop in parallel (each sample takes about 0.5 s) and
// returns how many desktops are running.
func (s *Server) refreshStats(ctx context.Context) int {
	ds, err := s.fleet.List(ctx)
	if err != nil {
		return 0
	}
	running := 0
	fresh := map[string]desktopStats{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, d := range ds {
		if d.State != "running" {
			continue
		}
		running++
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			// One call to the desktop's guest agent, or the runtime's stats plus the guest's
			// meminfo when no agent is connected.
			u, err := s.fleet.Usage(ctx, name)
			if err != nil {
				return
			}
			ds := desktopStats{CPUPercent: u.CPUPercent, MemUsedBytes: u.MemUsedBytes, MemTotalBytes: u.MemTotalBytes}
			mu.Lock()
			fresh[name] = ds
			mu.Unlock()
		}(d.Name)
	}
	wg.Wait()
	s.statsMu.Lock()
	s.stats = fresh
	s.statsMu.Unlock()
	return running
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeMessage(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeErr maps errors to status codes the page can act on.
func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, computer.ErrInvalid), errors.Is(err, fleet.ErrInvalidName):
		status = http.StatusBadRequest
	case errors.Is(err, fleet.ErrNotFound), smolvm.IsNotFound(err):
		status = http.StatusNotFound
	case errors.Is(err, fleet.ErrExists):
		status = http.StatusConflict
	}
	writeMessage(w, status, err.Error())
}

func (s *Server) record(desktop, action, detail string, start time.Time, err error) {
	if s.opts.Recorder == nil {
		return
	}
	e := activity.Event{Time: start, Desktop: desktop, Source: activity.SourceConsole, Action: action, Detail: detail,
		OK: err == nil, DurationMS: time.Since(start).Milliseconds()}
	if err != nil {
		e.Error = err.Error()
	}
	s.opts.Recorder.Record(e)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	state, err := s.fleet.TemplateState(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	capacity, err := s.fleet.Capacity(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"template":           state,
		"capacity":           capacity,
		"idle_pause_seconds": int(s.opts.IdlePause.Seconds()),
		"adf_path":           s.opts.AdfPath,
		"pause_unsupported":  s.fleet.PauseUnsupported(),
	})
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	if prev := s.lastView.Swap(time.Now().UnixNano()); time.Since(time.Unix(0, prev)) >= viewerGone {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	ds, err := s.fleet.List(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	out := []desktopJSON{}
	s.statsMu.Lock()
	for _, d := range ds {
		j := desktopJSON{Name: d.Name, State: d.State}
		if st, ok := s.stats[d.Name]; ok && d.State == "running" {
			j.Stats = &st
		}
		out = append(out, j)
	}
	s.statsMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"desktops": out})
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		writeMessage(w, http.StatusBadRequest, `send JSON like {"name": "agent-1"}`)
		return
	}
	if err := fleet.ValidateName(body.Name); err != nil {
		writeErr(w, err)
		return
	}
	start := time.Now()
	err := s.fleet.EnsureTemplate(r.Context())
	if err == nil {
		_, err = s.fleet.CreateDesktop(r.Context(), body.Name)
	}
	s.record(body.Name, "create_desktop", "", start, err)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"name": body.Name})
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	start := time.Now()
	err := s.fleet.Delete(r.Context(), name)
	s.frames.forget(name)
	s.record(name, "delete_desktop", "", start, err)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleScreen(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := fleet.ValidateName(name); err != nil {
		writeErr(w, err)
		return
	}
	c := s.fleet.Computer(name)
	frame, err := s.frames.get(r.Context(), name, s.opts.FrameMaxAge, func(ctx context.Context) ([]byte, error) {
		return c.ScreenshotJPEG(ctx, s.opts.JPEGQuality)
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(frame)
}

func (s *Server) handleInput(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := fleet.ValidateName(name); err != nil {
		writeErr(w, err)
		return
	}
	var in inputReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		writeMessage(w, http.StatusBadRequest, "send one JSON input event")
		return
	}
	start := time.Now()
	detail, err := applyInput(recording.WithSource(r.Context(), activity.SourceConsole), s.fleet.Computer(name), in)
	s.record(name, in.Kind, detail, start, err)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	if s.opts.ActivityPath == "" {
		writeJSON(w, http.StatusOK, map[string]any{"events": []activity.Event{}, "cursor": 0})
		return
	}
	var (
		events []activity.Event
		cursor int64
		err    error
	)
	if c := r.URL.Query().Get("cursor"); c != "" {
		n, perr := strconv.ParseInt(c, 10, 64)
		if perr != nil || n < 0 {
			writeMessage(w, http.StatusBadRequest, "cursor must be a non-negative integer")
			return
		}
		events, cursor, err = activity.ReadFrom(s.opts.ActivityPath, n)
	} else {
		events, cursor, err = activity.Recent(s.opts.ActivityPath, 200)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	if events == nil {
		events = []activity.Event{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "cursor": cursor})
}

// frameCache keeps the latest frame per desktop so several viewers share one capture.
type frameCache struct {
	mu      sync.Mutex
	entries map[string]*frameEntry
}

type frameEntry struct {
	mu   sync.Mutex // held during a capture, so concurrent requests wait for it
	data []byte
	at   time.Time
}

func (c *frameCache) get(ctx context.Context, name string, maxAge time.Duration, capture func(context.Context) ([]byte, error)) ([]byte, error) {
	c.mu.Lock()
	e := c.entries[name]
	if e == nil {
		e = &frameEntry{}
		c.entries[name] = e
	}
	c.mu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.data != nil && time.Since(e.at) < maxAge {
		return e.data, nil
	}
	data, err := capture(ctx)
	if err != nil {
		return nil, err
	}
	e.data, e.at = data, time.Now()
	return data, nil
}

func (c *frameCache) forget(name string) {
	c.mu.Lock()
	delete(c.entries, name)
	c.mu.Unlock()
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	start := time.Now()
	err := s.fleet.Start(r.Context(), name)
	s.record(name, "start_desktop", "", start, err)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	start := time.Now()
	err := s.fleet.Stop(r.Context(), name)
	s.frames.forget(name)
	s.record(name, "stop_desktop", "", start, err)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	start := time.Now()
	how, err := s.fleet.Sleep(r.Context(), name)
	s.frames.forget(name)
	action := "pause_desktop"
	if how == "stopped" {
		action = "stop_desktop"
	}
	s.record(name, action, "", start, err)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"result": how, "reason": s.fleet.PauseUnsupported()})
}
