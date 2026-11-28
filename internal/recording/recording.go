// Package recording keeps trajectories: every action on a desktop while it is recorded, with
// a frame of the screen before and after it.
//
// A recording is a folder:
//
//	recording.json   the Recording: desktop, times, counts, options
//	steps.jsonl      one Step per line, in order
//	frames/N.jpg     screen frames that steps refer to by path
//
// A step's before frame is taken just before its action. Its after frame is the next step's
// before frame when that step starts within Settle, and otherwise a frame taken Settle after
// the action ended, so a quick sequence of actions costs one frame each. A screenshot an
// agent takes is itself a step, and its image is the frame.
package recording

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Errors callers can test with errors.Is.
var (
	ErrRecording    = errors.New("already recording")
	ErrNotRecording = errors.New("not recording")
	ErrNoRecording  = errors.New("no recording")
)

// Kinds of steps.
const (
	KindComputer = "computer" // mouse, keyboard and screenshots
	KindExec     = "exec"     // a command run in the desktop
	KindBrowser  = "browser"  // a browser tool
)

// Recording describes one recording.
type Recording struct {
	ID      string    `json:"id"`
	Desktop string    `json:"desktop"`
	Note    string    `json:"note,omitempty"`
	Started time.Time `json:"started"`
	Stopped time.Time `json:"stopped,omitzero"`
	Active  bool      `json:"active"`
	// Interrupted means the daemon stopped while recording, so the end is approximate.
	Interrupted bool  `json:"interrupted,omitempty"`
	Steps       int   `json:"steps"`
	Frames      int   `json:"frames"`
	Bytes       int64 `json:"bytes"`
	// RedactText leaves typed text out of steps (its length is kept).
	RedactText bool `json:"redact_text,omitempty"`
}

// Step is one action in a recording.
type Step struct {
	N          int             `json:"n"`
	Time       time.Time       `json:"time"`
	Source     string          `json:"source,omitempty"` // who acted: agent, console, cua, api
	Kind       string          `json:"kind"`
	Action     string          `json:"action"`
	Params     json.RawMessage `json:"params,omitempty"`
	OK         bool            `json:"ok"`
	Error      string          `json:"error,omitempty"`
	DurationMS int64           `json:"duration_ms"`
	Before     string          `json:"before,omitempty"` // frame paths, relative to the recording
	After      string          `json:"after,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
}

// StartOptions tune a new recording.
type StartOptions struct {
	Note       string `json:"note,omitempty"`
	RedactText bool   `json:"redact_text,omitempty"`
}

// CaptureFunc returns a JPEG of a desktop's screen.
type CaptureFunc func(ctx context.Context, desktop string) ([]byte, error)

// Recorder records desktops into folders under Dir.
type Recorder struct {
	Dir     string
	Capture CaptureFunc
	// Settle is how long after an action its after frame is taken, unless another action
	// starts first. Zero means 500 ms.
	Settle time.Duration
	// MaxResult caps the bytes of a step's result that are kept. Zero means 16 KiB.
	MaxResult int
	Now       func() time.Time

	mu       sync.Mutex
	sessions map[string]*session // by desktop
}

// Load marks recordings left active by a daemon that stopped as interrupted. Call it once
// before recording.
func (r *Recorder) Load() error {
	recs, err := r.List()
	if err != nil {
		return err
	}
	for _, rec := range recs {
		if !rec.Active {
			continue
		}
		rec.Active, rec.Interrupted = false, true
		if rec.Stopped.IsZero() {
			rec.Stopped = rec.Started
			if fi, err := os.Stat(filepath.Join(r.Dir, rec.ID, "steps.jsonl")); err == nil {
				rec.Stopped = fi.ModTime()
			}
		}
		if err := writeMeta(filepath.Join(r.Dir, rec.ID), rec); err != nil {
			return err
		}
	}
	return nil
}

func (r *Recorder) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Recorder) settle() time.Duration {
	if r.Settle > 0 {
		return r.Settle
	}
	return 500 * time.Millisecond
}

// Active returns the desktop's recording, if one is running.
func (r *Recorder) Active(desktop string) (Recording, bool) {
	r.mu.Lock()
	s := r.sessions[desktop]
	r.mu.Unlock()
	if s == nil {
		return Recording{}, false
	}
	return s.snapshot(), true
}

var idUnsafe = regexp.MustCompile(`[^a-z0-9-]`)

// Start begins recording a desktop.
func (r *Recorder) Start(desktop string, o StartOptions) (Recording, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[desktop]; s != nil {
		return s.snapshot(), fmt.Errorf("%w: %s (recording %s)", ErrRecording, desktop, s.rec.ID)
	}
	now := r.now()
	base := idUnsafe.ReplaceAllString(strings.ToLower(desktop), "-") + "-" + now.UTC().Format("20060102-150405")
	id := base
	for i := 2; ; i++ {
		if _, err := os.Stat(filepath.Join(r.Dir, id)); errors.Is(err, fs.ErrNotExist) {
			break
		}
		id = fmt.Sprintf("%s-%d", base, i)
	}
	dir := filepath.Join(r.Dir, id)
	if err := os.MkdirAll(filepath.Join(dir, "frames"), 0o700); err != nil {
		return Recording{}, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "steps.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return Recording{}, err
	}
	rec := Recording{ID: id, Desktop: desktop, Note: o.Note, Started: now, Active: true, RedactText: o.RedactText}
	if err := writeMeta(dir, rec); err != nil {
		f.Close()
		return Recording{}, err
	}
	if r.sessions == nil {
		r.sessions = map[string]*session{}
	}
	s := &session{r: r, dir: dir, steps: f, rec: rec}
	r.sessions[desktop] = s
	return rec, nil
}

// Stop ends a desktop's recording, taking a last frame for the final step.
func (r *Recorder) Stop(ctx context.Context, desktop string) (Recording, error) {
	r.mu.Lock()
	s := r.sessions[desktop]
	delete(r.sessions, desktop)
	r.mu.Unlock()
	if s == nil {
		return Recording{}, fmt.Errorf("%w: %s", ErrNotRecording, desktop)
	}
	return s.close(ctx, r.now())
}

// StopAll ends every recording, as the daemon shuts down.
func (r *Recorder) StopAll(ctx context.Context) {
	r.mu.Lock()
	var names []string
	for d := range r.sessions {
		names = append(names, d)
	}
	r.mu.Unlock()
	for _, d := range names {
		_, _ = r.Stop(ctx, d)
	}
}

// Begin starts a step on desktop if it is being recorded: it takes the before frame and
// returns a function to call with the action's outcome. It returns nil, quickly, when the
// desktop is not recorded, or for calls no one is named for (the daemon's own work).
func (r *Recorder) Begin(ctx context.Context, desktop, kind, action string, params any) func(result any, err error) {
	r.mu.Lock()
	s := r.sessions[desktop]
	r.mu.Unlock()
	if s == nil {
		return nil
	}
	if SourceFrom(ctx) == "" {
		return nil
	}
	st := &Step{Time: r.now(), Source: SourceFrom(ctx), Kind: kind, Action: action, Params: s.params(action, params)}
	if frame := s.frame(ctx, desktop, nil); frame != "" {
		st.Before = frame
	}
	return func(result any, err error) {
		st.DurationMS = r.now().Sub(st.Time).Milliseconds()
		st.OK = err == nil
		if err != nil {
			st.Error = err.Error()
		}
		st.Result = s.result(result)
		s.finish(st, desktop)
	}
}

// Observe records a screenshot an actor took. img is PNG or JPEG. Screenshots without a
// known source (such as the console's own previews) are not steps.
func (r *Recorder) Observe(ctx context.Context, desktop, action string, img []byte) {
	if SourceFrom(ctx) == "" {
		return
	}
	r.mu.Lock()
	s := r.sessions[desktop]
	r.mu.Unlock()
	if s == nil {
		return
	}
	st := &Step{Time: r.now(), Source: SourceFrom(ctx), Kind: KindComputer, Action: action, OK: true}
	st.Before = s.frame(ctx, desktop, img) // also the after frame of the steps before it
	// Looking changes nothing, so the screenshot needs no after frame of its own.
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.writeLocked(st)
	}
}

// session is one active recording.
type session struct {
	r   *Recorder
	dir string

	mu      sync.Mutex
	steps   *os.File
	rec     Recording
	nframe  int
	nstep   int
	pending []*Step     // finished steps waiting for their after frame
	timer   *time.Timer // takes the after frame for pending
	closed  bool
}

func (s *session) snapshot() Recording {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec
}

func (s *session) params(action string, params any) json.RawMessage {
	if params == nil {
		return nil
	}
	b, err := json.Marshal(params)
	if err != nil {
		return nil
	}
	if s.rec.RedactText {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			if t, ok := m["text"].(string); ok {
				m["text"] = fmt.Sprintf("[%d characters]", len([]rune(t)))
				b, _ = json.Marshal(m)
			}
		}
	}
	return b
}

func (s *session) result(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return nil
	}
	max := s.r.MaxResult
	if max <= 0 {
		max = 16 << 10
	}
	if len(b) > max {
		b, _ = json.Marshal(map[string]any{"truncated": true, "bytes": len(b), "head": string(b[:max])})
	}
	return b
}

// frame stores img, or a new capture when img is nil, resolves the after frame of steps
// waiting for one, and returns the frame's path ("" when no frame could be taken).
func (s *session) frame(ctx context.Context, desktop string, img []byte) string {
	if img == nil && s.r.Capture != nil {
		var err error
		if img, err = s.r.Capture(ctx, desktop); err != nil {
			img = nil
		}
	} else if bytes.HasPrefix(img, []byte("\x89PNG")) {
		img = toJPEG(img)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || img == nil {
		return ""
	}
	s.nframe++
	rel := fmt.Sprintf("frames/%06d.jpg", s.nframe)
	if err := os.WriteFile(filepath.Join(s.dir, filepath.FromSlash(rel)), img, 0o600); err != nil {
		return ""
	}
	s.rec.Frames++
	s.rec.Bytes += int64(len(img))
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.resolveLocked(rel)
	return rel
}

// finish queues a done step for its after frame.
func (s *session) finish(st *Step, desktop string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.pending = append(s.pending, st)
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timer = time.AfterFunc(s.r.settle(), func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.frame(ctx, desktop, nil)
	})
}

// resolveLocked gives every pending step the after frame rel and writes them, in order.
func (s *session) resolveLocked(rel string) {
	sort.SliceStable(s.pending, func(i, j int) bool { return s.pending[i].Time.Before(s.pending[j].Time) })
	for _, st := range s.pending {
		if st.Before != rel {
			st.After = rel
		}
		s.writeLocked(st)
	}
	s.pending = nil
}

func (s *session) writeLocked(st *Step) {
	s.nstep++
	st.N = s.nstep
	b, err := json.Marshal(st)
	if err != nil {
		return
	}
	if _, err := s.steps.Write(append(b, '\n')); err == nil {
		s.rec.Steps++
		s.rec.Bytes += int64(len(b) + 1)
	}
}

func (s *session) close(ctx context.Context, now time.Time) (Recording, error) {
	s.mu.Lock()
	waiting := len(s.pending) > 0
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	desktop := s.rec.Desktop
	s.mu.Unlock()
	if waiting {
		s.frame(ctx, desktop, nil) // the last step's after frame
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range s.pending { // no frame could be taken
		s.writeLocked(st)
	}
	s.pending = nil
	s.closed = true
	s.rec.Active, s.rec.Stopped = false, now
	err := s.steps.Close()
	if werr := writeMeta(s.dir, s.rec); err == nil {
		err = werr
	}
	return s.rec, err
}

func writeMeta(dir string, rec Recording) error {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "recording.json.tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "recording.json"))
}

func toJPEG(img []byte) []byte {
	im, err := png.Decode(bytes.NewReader(img))
	if err != nil {
		return nil
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, im, &jpeg.Options{Quality: 75}); err != nil {
		return nil
	}
	return buf.Bytes()
}

// List returns every recording, newest first.
func (r *Recorder) List() ([]Recording, error) {
	entries, err := os.ReadDir(r.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Recording
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		rec, err := r.meta(e.Name())
		if err != nil {
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.After(out[j].Started) })
	return out, nil
}

// meta reads a recording's description, with live counts while it is active.
func (r *Recorder) meta(id string) (Recording, error) {
	if !validID(id) {
		return Recording{}, fmt.Errorf("%w %q", ErrNoRecording, id)
	}
	b, err := os.ReadFile(filepath.Join(r.Dir, id, "recording.json"))
	if err != nil {
		return Recording{}, fmt.Errorf("%w %q", ErrNoRecording, id)
	}
	var rec Recording
	if err := json.Unmarshal(b, &rec); err != nil {
		return Recording{}, err
	}
	if live, ok := r.Active(rec.Desktop); ok && live.ID == rec.ID {
		return live, nil
	}
	return rec, nil
}

func validID(id string) bool {
	return id != "" && !strings.ContainsAny(id, `/\.`) && !idUnsafe.MatchString(id)
}

// Get returns a recording and its steps.
func (r *Recorder) Get(id string) (Recording, []Step, error) {
	rec, err := r.meta(id)
	if err != nil {
		return Recording{}, nil, err
	}
	f, err := os.Open(filepath.Join(r.Dir, id, "steps.jsonl"))
	if err != nil {
		return rec, nil, nil
	}
	defer f.Close()
	var steps []Step
	dec := json.NewDecoder(f)
	for {
		var st Step
		if err := dec.Decode(&st); err != nil {
			break // the end, or a line cut short by a crash
		}
		steps = append(steps, st)
	}
	return rec, steps, nil
}

// Frame returns a frame's bytes by its path in the recording, such as frames/000001.jpg.
func (r *Recorder) Frame(id, rel string) ([]byte, error) {
	if _, err := r.meta(id); err != nil {
		return nil, err
	}
	name := strings.TrimPrefix(rel, "frames/")
	if name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") || !strings.HasSuffix(name, ".jpg") {
		return nil, fmt.Errorf("%w: frame %q", ErrNoRecording, rel)
	}
	b, err := os.ReadFile(filepath.Join(r.Dir, id, "frames", name))
	if err != nil {
		return nil, fmt.Errorf("%w: frame %q", ErrNoRecording, rel)
	}
	return b, nil
}

// Delete removes a recording that is not active.
func (r *Recorder) Delete(id string) error {
	rec, err := r.meta(id)
	if err != nil {
		return err
	}
	if rec.Active {
		return fmt.Errorf("%w: %s is still recording; stop it first", ErrRecording, rec.Desktop)
	}
	return os.RemoveAll(filepath.Join(r.Dir, id))
}

// Export writes a recording as a zip: recording.json, steps.jsonl and frames/.
func (r *Recorder) Export(id string, w io.Writer) error {
	if _, err := r.meta(id); err != nil {
		return err
	}
	root := filepath.Join(r.Dir, id)
	zw := zip.NewWriter(w)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(path, ".tmp") {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		method := zip.Deflate
		if strings.HasSuffix(path, ".jpg") {
			method = zip.Store // already compressed
		}
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: id + "/" + filepath.ToSlash(rel), Method: method})
		if err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(fw, f)
		return err
	})
	if err != nil {
		return err
	}
	return zw.Close()
}

type sourceKey struct{}

// WithSource returns ctx naming who acts through it (agent, console, cua, api), for steps.
func WithSource(ctx context.Context, source string) context.Context {
	return context.WithValue(ctx, sourceKey{}, source)
}

// SourceFrom returns the source WithSource put in ctx, or "".
func SourceFrom(ctx context.Context) string {
	s, _ := ctx.Value(sourceKey{}).(string)
	return s
}
