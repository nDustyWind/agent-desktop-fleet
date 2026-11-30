package browser

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestEvalParamsUseReplMode(t *testing.T) {
	p := evalParams("1", true)
	if p["replMode"] != true || p["awaitPromise"] != true {
		t.Fatalf("params = %v", p)
	}
	if _, ok := evalParams("1", false)["replMode"]; ok {
		t.Fatal("plain evaluation must not send replMode")
	}
}

func TestEvalStatementsAndAwait(t *testing.T) {
	m := directManager(t)
	srv := site(t)
	ctx := context.Background()
	tab, err := m.Open(ctx, "d", OpenRequest{URL: srv.URL + "/"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ js, want string }{
		{"1+1", "2"},
		{"await new Promise(r=>setTimeout(()=>r('ok'),100))", `"ok"`},
		{"var a=1; await 0; a", "1"},
		{"let x = 1; x + 1", "2"},
		{"let x = 5; x", "5"}, // the same let again in a second call
		{"const y = 2; y * 4", "8"},
		{"var o = {a: [1, 2]}; await 0; o", `{"a":[1,2]}`},
		{"({k: 'v'})", `{"k":"v"}`},
		{"Promise.resolve(6 * 7)", "42"},
		{"let q = 1; Promise.resolve(q + 1)", "2"},
		{"void 0", "null"},
		{"[1, \"a\", null]", `[1,"a",null]`},
		// Values JSON cannot hold say what they are instead of {} or null.
		{"NaN", `"NaN"`},
		{"1/0", `"Infinity"`},
		{"10n", `"10n"`},
		{"(() => 1)", `"() => 1"`},
		{"Symbol('s')", `"Symbol(s)"`},
		{"document.body", `"<body>"`},
	} {
		v, err := m.Eval(ctx, "d", tab.ID, c.js)
		if err != nil || string(v) != c.want {
			t.Errorf("eval %q = %s, %v; want %s", c.js, v, err, c.want)
		}
	}
	_, err = m.Eval(ctx, "d", tab.ID, "await 0; throw new Error('boom')")
	if err == nil || !strings.Contains(err.Error(), "Error: boom") {
		t.Errorf("async throw = %v", err)
	}
	if _, err = m.Eval(ctx, "d", tab.ID, "throw 'plain string'"); err == nil || !strings.Contains(err.Error(), "plain string") {
		t.Errorf("a thrown string = %v, want its text in the error", err)
	}
	// A script that never finishes gives up on its own, saying so, and frees the tab.
	old := evalTimeout
	evalTimeout = 500 * time.Millisecond
	defer func() { evalTimeout = old }()
	if _, err = m.Eval(ctx, "d", tab.ID, "new Promise(() => {})"); err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Errorf("a promise that never settles = %v, want a 'did not finish' error", err)
	}
	if v, err := m.Eval(ctx, "d", tab.ID, "1+2"); err != nil || string(v) != "3" {
		t.Errorf("the tab is unusable after a hung script: %s, %v", v, err)
	}
}

func TestReplRejectedOnlyForTheBrowserRefusingTheFlag(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("Runtime.evaluate: Invalid parameters: replMode: unknown"), true},
		{errors.New("Runtime.evaluate: Invalid parameters"), true},
		{errors.New("script error: SyntaxError: Invalid parameters in this script"), false}, // the script's own
		{errors.New("script error: Error: replMode is not defined"), false},
		{errors.New("the browser did not answer"), false},
	} {
		if got := replRejected(tc.err); got != tc.want {
			t.Errorf("replRejected(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestEvalErrorShowsThrownValues(t *testing.T) {
	for _, tc := range []struct{ js, want string }{
		{`{"exceptionDetails":{"text":"Uncaught","exception":{"type":"string","value":"plain string"}}}`, "script error: Uncaught: plain string"},
		{`{"exceptionDetails":{"text":"Uncaught","exception":{"type":"object","value":42}}}`, "script error: Uncaught: 42"},
		{`{"exceptionDetails":{"text":"Uncaught","exception":{"description":"Error: boom\n    at <anonymous>:1:7"}}}`, "script error: Error: boom"},
	} {
		var r evalResult
		if err := json.Unmarshal([]byte(tc.js), &r); err != nil {
			t.Fatal(err)
		}
		if got := r.err(); got == nil || got.Error() != tc.want {
			t.Errorf("err() = %v, want %q", got, tc.want)
		}
	}
}
