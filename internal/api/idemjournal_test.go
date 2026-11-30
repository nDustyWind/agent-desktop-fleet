package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const unknownMsg = "this request was started by a previous adf daemon and may have run; check its effect instead of repeating it"

func idemPost(h http.Handler, path, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(""))
	req.Header.Set(IdempotencyHeader, key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func countingHandler(runs *atomic.Int32, body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runs.Add(1)
		io.WriteString(w, body)
	})
}

// A request the old daemon had begun, but never answered, is not run again by its replacement.
func TestJournalStartedRequestIsNotRerunAfterDaemonDeath(t *testing.T) {
	dir := t.TempDir()
	var runs atomic.Int32
	began := make(chan struct{})
	old := idempotentIn(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runs.Add(1)
		close(began)
		<-r.Context().Done() // the daemon dies while the command runs
	}), dir)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/v1/desktops/a/exec", strings.NewReader("")).WithContext(ctx)
	req.Header.Set(IdempotencyHeader, "k1")
	served := make(chan struct{})
	go func() { old.ServeHTTP(httptest.NewRecorder(), req); close(served) }()
	<-began
	cancel()
	<-served

	fresh := idempotentIn(countingHandler(&runs, "again"), dir)
	w := idemPost(fresh, "/v1/desktops/a/exec", "k1")
	if runs.Load() != 1 {
		t.Fatalf("handler ran %d times, want 1", runs.Load())
	}
	if w.Code != http.StatusConflict || w.Header().Get("Idempotent-Replay") != "unknown" ||
		!strings.Contains(w.Body.String(), unknownMsg) || !strings.Contains(w.Body.String(), KindReplayUnknown) {
		t.Fatalf("got %d %v %q", w.Code, w.Header(), w.Body.String())
	}
	// Asked again, still the same answer; another key or route is unaffected.
	if w := idemPost(fresh, "/v1/desktops/a/exec", "k1"); w.Code != http.StatusConflict {
		t.Fatalf("second replay: %d", w.Code)
	}
	if w := idemPost(fresh, "/v1/desktops/a/exec", "k2"); w.Body.String() != "again" {
		t.Fatalf("a new key must run: %q", w.Body.String())
	}
	if w := idemPost(fresh, "/v1/desktops/b/exec", "k1"); w.Body.String() != "again" {
		t.Fatalf("the key on another route must run: %q", w.Body.String())
	}
}

func TestJournalDoneResponseSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	var runs atomic.Int32
	a := idempotentIn(countingHandler(&runs, "result"), dir)
	idemPost(a, "/x", "k")
	b := idempotentIn(countingHandler(&runs, "other"), dir)
	w := idemPost(b, "/x", "k")
	if runs.Load() != 1 || w.Body.String() != "result" || w.Header().Get("Idempotent-Replay") != "true" {
		t.Fatalf("runs %d, body %q, replay %q", runs.Load(), w.Body.String(), w.Header().Get("Idempotent-Replay"))
	}
	// And across a second restart: loading rewrites the file without losing it.
	c := idempotentIn(countingHandler(&runs, "other"), dir)
	if w := idemPost(c, "/x", "k"); w.Body.String() != "result" || runs.Load() != 1 {
		t.Fatalf("lost after compaction: %q", w.Body.String())
	}
}

func journalLine(t *testing.T, r jrec) string {
	t.Helper()
	return string(marshalJrec(r))
}

func TestJournalExpiredEntriesAreIgnored(t *testing.T) {
	dir := t.TempDir()
	past := time.Now().Add(-time.Minute).Unix()
	doneID, startedID := idemID("POST", "/x", "d"), idemID("POST", "/x", "s")
	data := journalLine(t, jrec{ID: doneID, State: "done", Exp: past, Status: 200, Body: []byte("old")}) +
		journalLine(t, jrec{ID: startedID, State: "started", Exp: past})
	if err := os.WriteFile(filepath.Join(dir, idemJournalName), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	var runs atomic.Int32
	h := idempotentIn(countingHandler(&runs, "fresh"), dir)
	for _, k := range []string{"d", "s"} {
		if w := idemPost(h, "/x", k); w.Body.String() != "fresh" || w.Header().Get("Idempotent-Replay") != "" {
			t.Fatalf("%s: expired entry used: %d %q", k, w.Code, w.Body.String())
		}
	}
	if runs.Load() != 2 {
		t.Fatalf("runs = %d", runs.Load())
	}
	b, _ := os.ReadFile(filepath.Join(dir, idemJournalName))
	if strings.Contains(string(b), "old") {
		t.Fatal("expired line kept in the compacted file")
	}
}

func TestJournalSkipsCorruptLines(t *testing.T) {
	dir := t.TempDir()
	exp := time.Now().Add(time.Minute).Unix()
	good := idemID("POST", "/x", "good")
	torn := journalLine(t, jrec{ID: idemID("POST", "/x", "torn"), State: "started", Exp: exp})
	data := "not json at all\n" +
		"{\"id\":\"short\",\"s\":\"started\",\"exp\":9999999999}\n" +
		"\x00\x01\x02\n" +
		journalLine(t, jrec{ID: good, State: "done", Exp: exp, Status: 200, Body: []byte("kept")}) +
		"{\"id\":\"" + strings.Repeat("a", 64) + "\",\"s\":\"done\",\"exp\":" + "9999999999,\"st\":7}\n" + // bad status
		torn[:len(torn)/2] // a last line cut off by the crash
	if err := os.WriteFile(filepath.Join(dir, idemJournalName), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	var runs atomic.Int32
	h := idempotentIn(countingHandler(&runs, "fresh"), dir)
	if w := idemPost(h, "/x", "good"); w.Body.String() != "kept" {
		t.Fatalf("valid line lost: %q", w.Body.String())
	}
	if w := idemPost(h, "/x", "torn"); w.Body.String() != "fresh" {
		t.Fatalf("torn line acted on: %q", w.Body.String())
	}
}

func TestJournalHoldsNoRawKeyOrLargeBody(t *testing.T) {
	dir := t.TempDir()
	var runs atomic.Int32
	big := strings.Repeat("B", idemJournalBody+1)
	h := idempotentIn(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runs.Add(1)
		if r.URL.Path == "/big" {
			io.WriteString(w, big)
			return
		}
		io.WriteString(w, "small-body")
	}), dir)
	const key = "SECRET-KEY-0123456789"
	idemPost(h, "/small", key)
	idemPost(h, "/big", key)
	b, err := os.ReadFile(filepath.Join(dir, idemJournalName))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if strings.Contains(s, key) || strings.Contains(s, "/small") || strings.Contains(s, "/big") {
		t.Fatal("the journal holds the raw key or path")
	}
	if len(b) > 4096 {
		t.Fatalf("journal is %d bytes: a large body was stored", len(b))
	}
	// The large response was not stored, so after a restart it is "may have run".
	fresh := idempotentIn(countingHandler(&runs, "x"), dir)
	if w := idemPost(fresh, "/big", key); w.Code != http.StatusConflict {
		t.Fatalf("big response after restart: %d", w.Code)
	}
	if w := idemPost(fresh, "/small", key); w.Body.String() != "small-body" {
		t.Fatalf("small response after restart: %q", w.Body.String())
	}
}

func TestJournalFailedResponseIsForgottenButCancelledIsNot(t *testing.T) {
	dir := t.TempDir()
	var runs atomic.Int32
	h := idempotentIn(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runs.Add(1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}), dir)
	idemPost(h, "/x", "k")
	fresh := idempotentIn(countingHandler(&runs, "ok"), dir)
	if w := idemPost(fresh, "/x", "k"); w.Body.String() != "ok" {
		t.Fatalf("a failed (5xx) request should run again after restart: %d %q", w.Code, w.Body.String())
	}
}

func TestJournalUnusableDirFallsBackToMemory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var runs atomic.Int32
	for _, dir := range []string{filepath.Join(file, "sub"), ""} { // a directory under a file; no directory
		h := idempotentIn(countingHandler(&runs, "v"), dir)
		idemPost(h, "/x", "k")
		if w := idemPost(h, "/x", "k"); w.Header().Get("Idempotent-Replay") != "true" {
			t.Fatalf("memory fast path lost for dir %q", dir)
		}
	}
}

func TestJournalIsRewrittenWhenItGrows(t *testing.T) {
	dir := t.TempDir()
	var runs atomic.Int32
	old := idemJournalMax
	idemJournalMax = 64 << 10
	defer func() { idemJournalMax = old }()
	// Failures leave a started and a gone line each and nothing live, so the file must shrink.
	h := idempotentIn(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runs.Add(1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}), dir)
	for i := 0; i < 1500; i++ {
		idemPost(h, "/x", "k")
	}
	fi, err := os.Stat(filepath.Join(dir, idemJournalName))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > idemJournalMax+1024 {
		t.Fatalf("journal grew to %d bytes", fi.Size())
	}
}

// A retried exec through the real client, with the daemon replaced between the attempts, is
// not run twice, and the caller sees the daemon's message.
func TestClientRetriedExecAfterDaemonReplacementIsNotRerun(t *testing.T) {
	dir := t.TempDir()
	var runs atomic.Int32
	exec := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runs.Add(1)
		io.WriteString(w, `{}`)
	})
	oldDaemon := idempotentIn(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runs.Add(1)
		panic(http.ErrAbortHandler) // the daemon dies mid-command: the connection is cut, no answer
	}), dir)
	srv1 := httptest.NewServer(oldDaemon)
	defer srv1.Close()
	var srv2 *httptest.Server
	defer func() {
		if srv2 != nil {
			srv2.Close()
		}
	}()

	c := NewClient(srv1.URL, "t")
	c.SetReauth(func(context.Context) (string, string, error) {
		// The replacement starts after the old daemon died, and reads the journal then.
		if srv2 == nil {
			srv2 = httptest.NewServer(idempotentIn(exec, dir))
		}
		return srv2.URL, "t2", nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := c.ExecStdin(ctx, "desk", nil, "touch", "/tmp/once")
	if err == nil {
		t.Fatal("the retry was answered as if it had run")
	}
	if runs.Load() != 1 {
		t.Fatalf("the command ran %d times, want 1", runs.Load())
	}
	if !strings.Contains(err.Error(), unknownMsg) {
		t.Fatalf("error text lost: %v", err)
	}
	var re *RemoteError
	if !errors.As(err, &re) || re.Kind != KindReplayUnknown {
		t.Fatalf("not a replay_unknown remote error: %#v", err)
	}
}

func churn(h http.Handler, path, key string, n int) {
	for i := 0; i < n; i++ {
		idemPost(h, path, key)
	}
}

func failingHandler(runs *atomic.Int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runs.Add(1)
		http.Error(w, "boom", http.StatusInternalServerError)
	})
}

// Activity events and browser page reads are not journaled, but still replay from memory.
func TestJournalSkipsEventsAndReadOnlyBrowserRoutes(t *testing.T) {
	dir := t.TempDir()
	var runs atomic.Int32
	h := idempotentIn(countingHandler(&runs, "v"), dir)
	paths := []string{"/v1/events", "/v1/desktops/a/browser/tabs/t1/snapshot", "/v1/desktops/a/browser/tabs/t1/extract"}
	for _, p := range paths {
		idemPost(h, p, "k")
		if w := idemPost(h, p, "k"); w.Header().Get("Idempotent-Replay") != "true" || runs.Load() == 0 {
			t.Fatalf("%s: memory replay lost", p)
		}
	}
	idemPost(h, "/v1/desktops/a/exec", "k") // journaled, for contrast
	b, _ := os.ReadFile(filepath.Join(dir, idemJournalName))
	if n := strings.Count(string(b), "\n"); n != 2 { // started and done of the exec only
		t.Fatalf("journal has %d lines, want 2:\n%s", n, b)
	}
	// A compaction must not write them either.
	old := idemJournalMax
	idemJournalMax = 1
	defer func() { idemJournalMax = old }()
	idemPost(h, "/v1/events", "k2")
	idemPost(h, "/v1/desktops/a/exec", "k3")
	fresh := idempotentIn(countingHandler(&runs, "v"), dir)
	before := runs.Load()
	idemPost(fresh, "/v1/events", "k")
	if runs.Load() != before+1 {
		t.Fatal("an events key was found in the journal")
	}
}

// A compaction that cannot replace the file is not retried on every append.
func TestJournalFailedCompactionBacksOff(t *testing.T) {
	dir := t.TempDir()
	oldMax, oldRename := idemJournalMax, idemRename
	idemJournalMax = 4 << 10
	var renames int
	idemRename = func(a, b string) error { renames++; return errors.New("injected: file in use") }
	defer func() { idemJournalMax, idemRename = oldMax, oldRename }()
	var runs atomic.Int32
	h := idempotentIn(failingHandler(&runs), dir)
	renames = 0 // the one at startup
	churn(h, "/x", "k", 1500)
	fi, err := os.Stat(filepath.Join(dir, idemJournalName))
	if err != nil {
		t.Fatal(err)
	}
	if renames < 1 || renames > 12 {
		t.Fatalf("%d rewrite attempts for %d bytes of journal, want a few (doubling back-off)", renames, fi.Size())
	}
}

// A request that was cancelled keeps its "started" mark through a compaction.
func TestJournalCancelledRequestSurvivesCompaction(t *testing.T) {
	dir := t.TempDir()
	oldMax := idemJournalMax
	idemJournalMax = 4 << 10
	defer func() { idemJournalMax = oldMax }()
	var runs atomic.Int32
	began := make(chan struct{})
	h := idempotentIn(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/exec" {
			runs.Add(1)
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		runs.Add(1)
		close(began)
		<-r.Context().Done()
	}), dir)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/exec", strings.NewReader("")).WithContext(ctx)
	req.Header.Set(IdempotencyHeader, "k1")
	served := make(chan struct{})
	go func() { h.ServeHTTP(httptest.NewRecorder(), req); close(served) }()
	<-began
	cancel()
	<-served
	churn(h, "/other", "k", 800) // enough lines to compact several times
	b, _ := os.ReadFile(filepath.Join(dir, idemJournalName))
	if len(b) > 64<<10 {
		t.Fatalf("journal is %d bytes: it was never compacted", len(b))
	}
	fresh := idempotentIn(countingHandler(&runs, "again"), dir)
	before := runs.Load()
	w := idemPost(fresh, "/exec", "k1")
	if runs.Load() != before || w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), KindReplayUnknown) {
		t.Fatalf("after compaction and restart: %d %q (runs %d -> %d)", w.Code, w.Body.String(), before, runs.Load())
	}
}
