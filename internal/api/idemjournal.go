package api

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/fsprivate"
)

const (
	// idemJournalName is the journal's file name in the daemon's state directory.
	idemJournalName = "idempotency.log"
	// idemStartedTTL is how long a request that was started but has no stored response is
	// remembered. It is longer than idemTTL because it can only be answered with "may have run".
	idemStartedTTL = 10 * time.Minute
	// idemJournalBody is the largest response body kept in the journal.
	idemJournalBody = 64 << 10
)

// idemJournalMax is the size at which the journal is rewritten from the live entries (and the
// file must also have doubled since the last rewrite, so a large live set is not rewritten per request).
var idemJournalMax int64 = 8 << 20

// idemRename replaces the journal with its rewrite; a variable so tests can make it fail.
var idemRename = os.Rename

// jrec is one journal line. The key is never written, only a hash of method, path and key.
type jrec struct {
	ID     string      `json:"id"`
	State  string      `json:"s"` // started, done or gone
	Exp    int64       `json:"exp"`
	Status int         `json:"st,omitempty"`
	Header http.Header `json:"h,omitempty"`
	Body   []byte      `json:"b,omitempty"` // base64 in JSON
}

// idemID is the store and journal identity of a request.
func idemID(method, path, key string) string {
	sum := sha256.Sum256([]byte(method + " " + path + " " + key))
	return hex.EncodeToString(sum[:])
}

// idemJournal remembers which keys were started, and small finished responses, in a file, so
// that a daemon that replaces a dead one still knows what the old one had begun. It is
// append-only, one JSON line per event, written with a single write call and no fsync: that
// survives a crashed or killed daemon process (the case it exists for), not a power cut. A nil
// journal, or one whose file cannot be written, does nothing and the store works in memory.
type idemJournal struct {
	mu            sync.Mutex
	path          string
	size          int64
	liveSize      int64 // size after the last rewrite
	retryAt       int64 // after a failed rewrite: the size to reach before trying again
	rewriteWarned bool
	failed        bool
}

func (j *idemJournal) logOnce(err error) {
	if !j.failed {
		j.failed = true
		log.Printf("adf: idempotency journal %s unusable (%v); remembering requests in memory only", j.path, err)
	}
}

// openIdemJournal loads the journal in dir, drops what expired and rewrites the file with the
// rest. It returns the entries to seed the store with. An empty dir, or a directory that cannot
// be used, gives a nil journal.
func openIdemJournal(dir string, now time.Time) (*idemJournal, map[string]*idemEntry) {
	if dir == "" {
		return nil, nil
	}
	j := &idemJournal{path: filepath.Join(dir, idemJournalName)}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		j.logOnce(err)
		return nil, nil
	}
	entries := loadIdemJournal(j.path, now)
	if err := j.rewriteLocked(recordsOf(entries)); err != nil {
		// Could not replace the file (it may be held open elsewhere on Windows). Appending to
		// it still works as long as it can be opened for writing.
		if fi, serr := os.Stat(j.path); serr == nil {
			j.size = fi.Size()
		}
		if err := j.appendLocked(nil); err != nil {
			j.logOnce(err)
			return nil, entries
		}
	}
	return j, entries
}

// loadIdemJournal parses the file, skipping lines that do not parse (a torn last line after a
// crash, or corruption), and keeps what has not expired. A done line replaces a started one.
func loadIdemJournal(path string, now time.Time) map[string]*idemEntry {
	out := map[string]*idemEntry{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	rd := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := rd.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var r jrec
			if json.Unmarshal(line, &r) == nil && len(r.ID) == 64 {
				applyJrec(out, r, now)
			}
		}
		if err != nil { // io.EOF or a read error: either way, that is all there is
			break
		}
	}
	return out
}

func applyJrec(m map[string]*idemEntry, r jrec, now time.Time) {
	exp := time.Unix(r.Exp, 0)
	if !exp.After(now) {
		return
	}
	closed := make(chan struct{})
	close(closed)
	switch r.State {
	case "started":
		if _, ok := m[r.ID]; ok { // a done record already won
			return
		}
		m[r.ID] = &idemEntry{done: closed, unknown: true, expires: exp, startedExp: exp}
	case "done":
		if r.Status < 100 || r.Status > 599 {
			return
		}
		m[r.ID] = &idemEntry{done: closed, ok: true, status: r.Status, header: r.Header, body: r.Body, expires: exp, startedExp: exp}
	case "gone":
		delete(m, r.ID)
	}
}

func marshalJrec(r jrec) []byte {
	b, err := json.Marshal(r)
	if err != nil {
		return nil
	}
	return append(b, '\n')
}

// recordOf returns the journal line that describes a finished or running entry.
func recordOf(id string, e *idemEntry) jrec {
	if e.ok && len(e.body) <= idemJournalBody {
		return jrec{ID: id, State: "done", Exp: e.expires.Unix(), Status: e.status, Header: e.header, Body: e.body}
	}
	exp := e.startedExp
	if exp.IsZero() {
		exp = e.expires
	}
	return jrec{ID: id, State: "started", Exp: exp.Unix()}
}

// recordsOf describes the entries as journal lines. The caller holds the store's lock when the
// entries are shared, so that the copies are consistent.
func recordsOf(entries map[string]*idemEntry) []jrec {
	out := make([]jrec, 0, len(entries))
	for id, e := range entries {
		if !e.memoryOnly {
			out = append(out, recordOf(id, e))
		}
	}
	return out
}

// rewriteLocked replaces the file with one line per entry. j.mu must be held (or j not shared yet).
func (j *idemJournal) rewriteLocked(recs []jrec) error {
	var buf bytes.Buffer
	for _, r := range recs {
		buf.Write(marshalJrec(r))
	}
	tmp := j.path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return err
	}
	_ = fsprivate.Make(tmp) // before the rename, so the file is never readable by others
	if err := idemRename(tmp, j.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	j.size, j.liveSize = int64(buf.Len()), int64(buf.Len())
	return nil
}

func (j *idemJournal) appendLocked(b []byte) error {
	_, statErr := os.Stat(j.path)
	f, err := os.OpenFile(j.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if errors.Is(statErr, os.ErrNotExist) {
		_ = fsprivate.Make(j.path)
	}
	if len(b) == 0 {
		return nil
	}
	n, err := f.Write(b)
	j.size += int64(n)
	return err
}

// append writes one record. snapshot returns the live entries as records and is called only when the
// file has outgrown idemJournalMax, to rewrite it.
func (j *idemJournal) append(r jrec, snapshot func() []jrec) {
	if j == nil {
		return
	}
	b := marshalJrec(r)
	if b == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed {
		return
	}
	if err := j.appendLocked(b); err != nil {
		j.logOnce(err)
		return
	}
	if j.size > idemJournalMax && j.size > 2*j.liveSize && j.size > j.retryAt && snapshot != nil {
		if err := j.rewriteLocked(snapshot()); err != nil {
			// The long file stays. Try again only after it has doubled, and say so once.
			j.retryAt = 2 * j.size
			if !j.rewriteWarned {
				j.rewriteWarned = true
				log.Printf("adf: idempotency journal %s could not be compacted (%v); will retry when it has doubled", j.path, err)
			}
		} else {
			j.retryAt = 0
		}
	}
}

// replayUnknown answers a request that an earlier daemon started and left no response for.
func replayUnknown(w http.ResponseWriter) {
	w.Header().Set("Idempotent-Replay", "unknown")
	writeJSON(w, http.StatusConflict, WireError{
		Message: "this request was started by a previous adf daemon and may have run; check its effect instead of repeating it",
		Kind:    KindReplayUnknown,
	})
}
