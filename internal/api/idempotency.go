package api

import (
	"bytes"
	"net/http"
	"sync"
	"time"
)

// IdempotencyHeader names the request header that makes a POST safe to send twice. The client
// gives every POST a fresh random key and keeps it when it retries; the daemon answers a
// repeated key with the first response instead of running the request again. Without it, a
// connection cut after the daemon had started a command (exec, create, fork) would make the
// retry run it a second time.
//
// The daemon keeps a journal of the keys it started (idempotency.log in its state directory,
// see idemjournal.go; only a hash of method, path and key, and responses up to 64 KB), so a
// daemon that replaces a dead or restarted one still knows. A repeat of a request the old
// daemon finished within two minutes gets that response; a repeat of one it had started but
// not answered is refused with 409 and "Idempotent-Replay: unknown", because the request may
// have run and running it again could do it twice.
const IdempotencyHeader = "Idempotency-Key"

const (
	idemTTL       = 2 * time.Minute // a retry follows its first attempt within seconds
	idemMaxBody   = 8 << 20         // a larger response is not kept (a replay then runs again)
	idemMaxTotal  = 64 << 20
	idemMaxKeyLen = 128
)

type idemEntry struct {
	done    chan struct{}
	ok      bool // the response was recorded in full
	status  int
	header  http.Header
	body    []byte
	expires time.Time
	// unknown: an earlier daemon started this request and left no response to replay.
	unknown bool
	// startedExp is when the journal forgets that the request was started.
	startedExp time.Time
}

// idemStore remembers recent responses of POST requests by key, route and method.
type idemStore struct {
	mu      sync.Mutex
	entries map[string]*idemEntry
	bytes   int
}

func (st *idemStore) sweepLocked(now time.Time) {
	for k, e := range st.entries {
		select {
		case <-e.done:
			if now.After(e.expires) {
				st.bytes -= len(e.body)
				delete(st.entries, k)
			}
		default: // still running
		}
	}
}

// recorder passes a response through and keeps a copy.
type recorder struct {
	http.ResponseWriter
	status int
	buf    bytes.Buffer
	over   bool
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if !r.over {
		if r.buf.Len()+len(p) > idemMaxBody {
			r.over = true
			r.buf.Reset()
		} else {
			r.buf.Write(p)
		}
	}
	return r.ResponseWriter.Write(p)
}

func (r *recorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// idempotent wraps h so that a POST carrying an Idempotency-Key runs once per key: a repeat
// (while the first is still running, or within idemTTL after it finished) gets the first
// response. A first attempt that failed to produce a complete response (panic, cut off,
// too large to keep) is forgotten, and the repeat runs normally.
func idempotent(h http.Handler) http.Handler { return idempotentIn(h, "") }

// idempotentIn is idempotent with its memory backed by a journal in dir ("" keeps it in memory).
func idempotentIn(h http.Handler, dir string) http.Handler {
	st := &idemStore{entries: map[string]*idemEntry{}}
	jr, seeded := openIdemJournal(dir, time.Now())
	for id, e := range seeded {
		st.entries[id] = e
		st.bytes += len(e.body)
	}
	snapshot := func() []jrec {
		st.mu.Lock()
		defer st.mu.Unlock()
		return recordsOf(st.entries)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get(IdempotencyHeader)
		if r.Method != http.MethodPost || key == "" || len(key) > idemMaxKeyLen {
			h.ServeHTTP(w, r)
			return
		}
		id := idemID(r.Method, r.URL.Path, key)
		for {
			st.mu.Lock()
			now := time.Now()
			st.sweepLocked(now)
			e, found := st.entries[id]
			if !found {
				e = &idemEntry{done: make(chan struct{}), startedExp: now.Add(idemStartedTTL)}
				st.entries[id] = e
				st.mu.Unlock()
				// Before the handler runs, so a daemon that dies mid-request has left the mark.
				jr.append(jrec{ID: id, State: "started", Exp: now.Add(idemStartedTTL).Unix()}, snapshot)
				break
			}
			st.mu.Unlock()
			select {
			case <-e.done:
			case <-r.Context().Done():
				return
			}
			if e.unknown {
				replayUnknown(w)
				return
			}
			if e.ok {
				for k, v := range e.header {
					w.Header()[k] = v
				}
				w.Header().Set("Idempotent-Replay", "true")
				w.WriteHeader(e.status)
				_, _ = w.Write(e.body)
				return
			}
			// The first attempt left nothing to replay: it removed itself, so try again.
		}
		st.mu.Lock()
		e := st.entries[id]
		st.mu.Unlock()
		rec := &recorder{ResponseWriter: w}
		completed, finished := false, false
		defer func() {
			var out *jrec
			st.mu.Lock()
			if completed && !rec.over && st.bytes+rec.buf.Len() <= idemMaxTotal {
				e.ok, e.status, e.body = true, rec.status, append([]byte(nil), rec.buf.Bytes()...)
				e.header = w.Header().Clone()
				e.expires = time.Now().Add(idemTTL)
				st.bytes += len(e.body)
				if len(e.body) <= idemJournalBody { // a larger one stays "started" in the journal
					r := recordOf(id, e)
					out = &r
				}
			} else {
				delete(st.entries, id)
				if finished && !completed { // the handler returned a failure or nothing: a retry may run again
					out = &jrec{ID: id, State: "gone", Exp: time.Now().Add(idemStartedTTL).Unix()}
				}
				// Otherwise (cancelled, daemon stopping, panic) the journal keeps "started": the
				// request may have run, and a daemon that replaces this one must not run it again.
			}
			st.mu.Unlock()
			if out != nil {
				jr.append(*out, snapshot)
			}
			close(e.done)
		}()
		h.ServeHTTP(rec, r)
		// A server error or an empty response is not kept: a retry should try again, not replay
		// a transient failure for two minutes.
		completed = r.Context().Err() == nil && rec.status != 0 && rec.status < 500
		finished = r.Context().Err() == nil // a cancelled request may have been cut short mid-run
	})
}
