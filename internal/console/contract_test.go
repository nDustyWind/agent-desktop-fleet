package console

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/activity"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/console/demo"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

// These tests pin the JSON the page (web/app.js) reads, field by field, so a change on the
// server that would break the page fails here first. They run against the real fleet code
// (on a fake smolvm) and against the demo fleet, which must look the same to the page.

// field is a JSON path the page reads and the type it expects. "a[].b" means field b of
// every element of array a. Optional fields may be missing but, when present, have the type.
type field struct {
	path     string
	kind     string // string, number, bool, object or array
	optional bool
}

var (
	statusContract = []field{
		{path: "template", kind: "string"},
		{path: "idle_pause_seconds", kind: "number"},
		{path: "adf_path", kind: "string"},
		{path: "pause_unsupported", kind: "string"},
		{path: "capacity.host_known", kind: "bool"},
		{path: "capacity.host.total_mem_bytes", kind: "number"},
		{path: "capacity.host.available_mem_bytes", kind: "number"},
		{path: "capacity.limits.reserve_bytes", kind: "number"},
		{path: "capacity.more_that_fit", kind: "number"},
		{path: "capacity.running", kind: "number"},
		{path: "capacity.paused", kind: "number"},
		{path: "capacity.stopped", kind: "number"},
	}
	desktopsContract = []field{
		{path: "desktops", kind: "array"},
		{path: "desktops[].name", kind: "string"},
		{path: "desktops[].state", kind: "string"},
		{path: "desktops[].stats", kind: "object", optional: true},
		{path: "desktops[].stats.cpu_percent", kind: "number", optional: true},
		{path: "desktops[].stats.mem_used_bytes", kind: "number", optional: true},
		{path: "desktops[].stats.mem_total_bytes", kind: "number", optional: true},
	}
	activityContract = []field{
		{path: "cursor", kind: "number"},
		{path: "events", kind: "array"},
		{path: "events[].time", kind: "string"},
		{path: "events[].desktop", kind: "string"},
		{path: "events[].source", kind: "string"},
		{path: "events[].action", kind: "string"},
		{path: "events[].ok", kind: "bool"},
		{path: "events[].duration_ms", kind: "number"},
		{path: "events[].detail", kind: "string", optional: true},
		{path: "events[].error", kind: "string", optional: true},
	}
	pauseContract = []field{{path: "result", kind: "string"}, {path: "reason", kind: "string"}}
	errorContract = []field{{path: "error", kind: "string"}}
)

func kindOf(v any) string {
	switch v.(type) {
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "bool"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case nil:
		return "null"
	}
	return "unknown"
}

// lookup returns the values at path in v; missing reports whether any was absent.
func lookup(v any, path []string) (vals []any, missing bool) {
	if len(path) == 0 {
		return []any{v}, false
	}
	key, each := strings.CutSuffix(path[0], "[]")
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, true
	}
	next, ok := obj[key]
	if !ok {
		return nil, true
	}
	if !each {
		return lookup(next, path[1:])
	}
	arr, ok := next.([]any)
	if !ok {
		return nil, true
	}
	for _, item := range arr {
		got, miss := lookup(item, path[1:])
		vals = append(vals, got...)
		missing = missing || miss
	}
	return vals, missing
}

func checkContract(t *testing.T, what string, body []byte, contract []field) {
	t.Helper()
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("%s: not JSON: %v: %s", what, err, body)
	}
	for _, f := range contract {
		vals, missing := lookup(v, strings.Split(f.path, "."))
		if missing && !f.optional {
			t.Errorf("%s: %s is missing: %s", what, f.path, body)
		}
		for _, val := range vals {
			if k := kindOf(val); k != f.kind {
				t.Errorf("%s: %s is %s (%v), want %s", what, f.path, k, val, f.kind)
			}
		}
	}
}

func read(t *testing.T, res *http.Response, wantStatus int) []byte {
	t.Helper()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != wantStatus {
		t.Fatalf("%s %s: status %d, want %d: %s", res.Request.Method, res.Request.URL.Path, res.StatusCode, wantStatus, b)
	}
	return b
}

// pageInputs are the input requests the page sends, one of each kind.
var pageInputs = []string{
	`{"kind":"click","x":100,"y":200,"button":"left"}`,
	`{"kind":"click","x":100,"y":200,"button":"right"}`,
	`{"kind":"drag","x":10,"y":20,"to_x":300,"to_y":400}`,
	`{"kind":"scroll","x":640,"y":400,"dir":"down","amount":3}`,
	`{"kind":"scroll","x":640,"y":400,"dir":"up","amount":1}`,
	`{"kind":"type","text":"hello world"}`,
	`{"kind":"key","key":"Enter","ctrl":false,"alt":false,"shift":false,"meta":false}`,
	`{"kind":"key","key":"l","ctrl":true,"alt":false,"shift":false,"meta":false}`,
	`{"kind":"key","key":"Escape"}`,
}

// runContract exercises every route the page uses on a server with a running desktop
// named running and an activity log at logPath.
func runContract(t *testing.T, ts *httptest.Server, running string, log *activity.Log) {
	checkContract(t, "status", read(t, do(t, ts, "GET", "/api/status", "", true), 200), statusContract)
	checkContract(t, "desktops", read(t, do(t, ts, "GET", "/api/desktops", "", true), 200), desktopsContract)

	res := do(t, ts, "GET", "/api/desktops/"+running+"/screen", "", true)
	if b := read(t, res, 200); res.Header.Get("Content-Type") != "image/jpeg" || len(b) < 3 || b[0] != 0xFF || b[1] != 0xD8 {
		t.Errorf("screen: content type %q, starts %x", res.Header.Get("Content-Type"), b[:min(len(b), 4)])
	}
	for _, in := range pageInputs {
		read(t, do(t, ts, "POST", "/api/desktops/"+running+"/input", in, true), http.StatusNoContent)
	}

	log.Record(activity.Event{Time: time.Now(), Desktop: running, Source: activity.SourceAgent, Action: "click", Detail: "(1, 2)", OK: true, DurationMS: 5})
	log.Record(activity.Event{Time: time.Now(), Desktop: running, Source: activity.SourceAgent, Action: "key", OK: false, Error: "boom"})
	act := read(t, do(t, ts, "GET", "/api/activity", "", true), 200)
	checkContract(t, "activity", act, activityContract)
	var first struct{ Cursor int64 }
	_ = json.Unmarshal(act, &first)
	checkContract(t, "activity after cursor", read(t, do(t, ts, "GET", "/api/activity?cursor="+itoa(first.Cursor), "", true), 200), activityContract)

	checkContract(t, "create", read(t, do(t, ts, "POST", "/api/desktops", `{"name":"contract-new"}`, true), http.StatusCreated),
		[]field{{path: "name", kind: "string"}})
	checkContract(t, "create twice", read(t, do(t, ts, "POST", "/api/desktops", `{"name":"contract-new"}`, true), http.StatusConflict), errorContract)
	checkContract(t, "pause", read(t, do(t, ts, "POST", "/api/desktops/contract-new/pause", "", true), 200), pauseContract)
	read(t, do(t, ts, "POST", "/api/desktops/contract-new/start", "", true), http.StatusNoContent)
	read(t, do(t, ts, "DELETE", "/api/desktops/contract-new", "", true), http.StatusNoContent)
	checkContract(t, "bad input", read(t, do(t, ts, "POST", "/api/desktops/"+running+"/input", `{"kind":"click","x":-5,"y":1}`, true), http.StatusBadRequest), errorContract)
	// The page reads only the status of a 401; its body is plain text.
	read(t, do(t, ts, "GET", "/api/desktops", "", false), http.StatusUnauthorized)
}

func TestContractRealFleet(t *testing.T) {
	rt := newRuntime()
	rt.StatsFunc = func(string) (smolvm.Stats, error) {
		return smolvm.Stats{CPUPercent: 12.5, Memory: smolvm.MemoryStats{UsedBytes: 100, TotalBytes: 400}}, nil
	}
	log := &activity.Log{Path: filepath.Join(t.TempDir(), "activity.jsonl")}
	s, ts := newServer(t, rt, Options{ActivityPath: log.Path, Recorder: log})
	s.refreshStats(context.Background())
	runContract(t, ts, "a", log)
}

func newDemoServer(t *testing.T, f *demo.Fleet) (*Server, *httptest.Server, *activity.Log) {
	t.Helper()
	log := &activity.Log{Path: filepath.Join(t.TempDir(), "activity.jsonl")}
	s := New(f, Options{Token: token, ActivityPath: log.Path, Recorder: log, IdlePause: time.Minute, AdfPath: "adf"})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts, log
}

func TestContractDemoFleet(t *testing.T) {
	f := demo.New(demo.Options{})
	f.Seed(demo.Sample)
	s, ts, log := newDemoServer(t, f)
	s.refreshStats(context.Background())
	runContract(t, ts, "research", log)
	// The fake smolvm under the real fleet answers screens for any name, so only here.
	checkContract(t, "missing desktop", read(t, do(t, ts, "GET", "/api/desktops/nope/screen", "", true), http.StatusNotFound), errorContract)
}
