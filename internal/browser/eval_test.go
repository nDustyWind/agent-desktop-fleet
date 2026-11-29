package browser

import (
	"context"
	"strings"
	"testing"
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
}
