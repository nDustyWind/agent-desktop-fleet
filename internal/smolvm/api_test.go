package smolvm

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
)

// fakeAPI is a smolvm serve stand-in that records requests.
type fakeAPI struct {
	mu       sync.Mutex
	requests []string          // "METHOD PATH?QUERY body"
	machines []map[string]any  // what GET /api/v1/machines returns
	replies  map[string]string // by "METHOD PATH", a JSON reply
	status   map[string]int    // by "METHOD PATH", a status other than 200
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	key := r.Method + " " + r.URL.Path
	f.mu.Lock()
	req := key
	if r.URL.RawQuery != "" {
		req += "?" + r.URL.RawQuery
	}
	if len(b) > 0 {
		req += " " + string(b)
	}
	f.requests = append(f.requests, req)
	reply, status := f.replies[key], f.status[key]
	machines := f.machines
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if status != 0 {
		w.WriteHeader(status)
	}
	switch {
	case reply != "":
		_, _ = io.WriteString(w, reply)
	case key == "GET /api/v1/machines":
		_ = json.NewEncoder(w).Encode(map[string]any{"machines": machines})
	default:
		_, _ = io.WriteString(w, `{}`)
	}
}

func (f *fakeAPI) reqs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]string(nil), f.requests...)
	f.requests = nil
	return out
}

func withAPI(t *testing.T, f *fakeAPI, r *runner.Fake) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := New("smolvm", r)
	c.API = NewAPI(srv.URL, srv.Client())
	return c, srv
}

const cliList = `[{"name":"adf-a","state":"running","labels":{"adf.name":"a"},"created_at":7},
 {"name":"adf-template","state":"stopped","labels":{"adf.role":"template"},"branchable":true,"created_at":5}]`

func TestListTakesLabelsFromTheCLIOnlyWhenItMust(t *testing.T) {
	f := &fakeAPI{machines: []map[string]any{
		{"name": "adf-a", "state": "running", "pid": 9, "createdAt": 7, "memoryMb": 2048, "parentMachine": "adf-template"},
		{"name": "adf-template", "state": "stopped", "pid": nil, "createdAt": 5, "branchable": true, "parentMachine": nil},
	}}
	r := &runner.Fake{Results: []runner.Result{{Stdout: []byte(cliList)}, {Stdout: []byte(cliList)}}}
	c, _ := withAPI(t, f, r)

	ms, err := c.List(ctx) // labels unknown: the CLI lists
	if err != nil || len(ms) != 2 || ms[0].Labels["adf.name"] != "a" || len(r.Calls) != 1 {
		t.Fatalf("first list: %+v, %v, %d CLI calls", ms, err, len(r.Calls))
	}
	ms, err = c.List(ctx) // labels known: the API lists
	if err != nil || len(r.Calls) != 1 || ms[0].PID != 9 || ms[0].MemoryMiB != 2048 || ms[0].Labels["adf.name"] != "a" ||
		ms[0].ParentMachine != "adf-template" || !ms[1].Branchable || ms[1].Labels["adf.role"] != "template" {
		t.Fatalf("second list: %+v, %v, %d CLI calls", ms, err, len(r.Calls))
	}
	ms[0].Labels["adf.name"] = "changed" // callers' maps are their own
	if ms, _ = c.List(ctx); ms[0].Labels["adf.name"] != "a" {
		t.Fatal("the label cache was changed through a returned map")
	}

	// A machine recreated under the same name, or a label change, sends the next list to the CLI.
	f.mu.Lock()
	f.machines[0]["createdAt"] = 8
	f.mu.Unlock()
	r.Results = []runner.Result{{Stdout: []byte(strings.Replace(cliList, `"created_at":7`, `"created_at":8`, 1))}}
	if _, err := c.List(ctx); err != nil || len(r.Calls) != 2 {
		t.Fatalf("recreated machine: %v, %d CLI calls", err, len(r.Calls))
	}
	r.Results = []runner.Result{{}, {Stdout: []byte(strings.Replace(cliList, `"created_at":7`, `"created_at":8`, 1))}}
	if err := c.Label(ctx, "adf-a", map[string]string{"x": "y"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.List(ctx); err != nil || len(r.Calls) != 4 {
		t.Fatalf("after a label change: %v, %d CLI calls", err, len(r.Calls))
	}
}

func TestLifecycleAndExecGoThroughTheAPI(t *testing.T) {
	f := &fakeAPI{
		replies: map[string]string{
			"POST /api/v1/machines/adf-a/exec": `{"exitCode":3,"stdout":"","stderr":"","stdoutB64":"b3V0","stderrB64":"Ym9vbQ=="}`,
		},
	}
	r := &runner.Fake{}
	c, _ := withAPI(t, f, r)
	if err := c.Start(ctx, "adf-a", true); err != nil {
		t.Fatal(err)
	}
	if err := c.Branch(ctx, BranchOpts{From: "adf-a", Name: "adf-b", FreezeSource: true, Branchable: true,
		Labels: map[string]string{"adf.name": "b"}, Ports: []string{"40001:7000"}}); err != nil {
		t.Fatal(err)
	}
	for _, fn := range []func() error{
		func() error { return c.Pause(ctx, "adf-b") },
		func() error { return c.Resume(ctx, "adf-b") },
		func() error { return c.Stop(ctx, "adf-b") },
		func() error { return c.Delete(ctx, "adf-b", true) },
		func() error { return c.ExecDetached(ctx, "adf-c", "agent", "--listen") },
	} {
		if err := fn(); err != nil {
			t.Fatal(err)
		}
	}
	out, err := c.Exec(ctx, "adf-a", strings.NewReader("in"), "sh", "-c", "x")
	var ee *runner.ExitError
	if string(out) != "out" || !errors.As(err, &ee) || ee.Code != 3 || string(ee.Stderr) != "boom" {
		t.Fatalf("exec: %q, %v", out, err)
	}
	want := []string{
		`POST /api/v1/machines/adf-a/start {"branchable":true}`,
		`POST /api/v1/machines/adf-a/branches {"branchable":true,"freezeSource":true,"labels":{"adf.name":"b"},"name":"adf-b","ports":[{"host":40001,"guest":7000}]}`,
		`POST /api/v1/machines/adf-b/pause`,
		`POST /api/v1/machines/adf-b/resume`,
		`POST /api/v1/machines/adf-b/stop`,
		`DELETE /api/v1/machines/adf-b?cascade=true`,
		`POST /api/v1/machines/adf-c/exec {"autoStart":false,"background":true,"command":["agent","--listen"]}`,
		`POST /api/v1/machines/adf-a/exec {"autoStart":false,"command":["sh","-c","x"],"stdin":"in"}`,
	}
	got := f.reqs()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(r.Calls) != 0 {
		t.Fatalf("the CLI was used: %+v", r.Calls)
	}
}

func TestAPIErrorsAndFallbacks(t *testing.T) {
	f := &fakeAPI{
		replies: map[string]string{"POST /api/v1/machines/nope/start": `{"error":"machine 'nope' not found","code":"NOT_FOUND"}`},
		status:  map[string]int{"POST /api/v1/machines/nope/start": 404},
	}
	r := &runner.Fake{}
	c, srv := withAPI(t, f, r)
	if err := c.Start(ctx, "nope", false); !IsNotFound(err) {
		t.Fatalf("not found: %v", err)
	}
	// Binary stdin cannot go through the API, so the CLI runs it.
	if _, err := c.Exec(ctx, "adf-a", strings.NewReader("\xff\xfe"), "cat"); err != nil {
		t.Fatal(err)
	}
	if len(r.Calls) != 1 || string(r.Calls[0].Stdin) != "\xff\xfe" || r.Calls[0].Args[1] != "exec" {
		t.Fatalf("binary stdin: %+v", r.Calls)
	}
	// A server that is gone: the CLI takes over.
	srv.Close()
	if err := c.Stop(ctx, "adf-a"); err != nil {
		t.Fatal(err)
	}
	if len(r.Calls) != 2 || r.Calls[1].Args[1] != "stop" {
		t.Fatalf("fallback: %+v", r.Calls)
	}
	// An API that is down is not tried at all.
	c.API = &API{}
	if err := c.Pause(ctx, "adf-a"); err != nil || len(r.Calls) != 3 || r.Calls[2].Args[1] != "pause" {
		t.Fatalf("down API: %v, %+v", err, r.Calls)
	}
}
