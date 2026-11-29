package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func tokenServer(token string, hits *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		b, _ := io.ReadAll(r.Body)
		io.WriteString(w, "ok:"+string(b))
	}))
}

func get(t *testing.T, c *Client, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, c.BaseURL+"/x", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestClientFollowsARestartedDaemon(t *testing.T) {
	var hits atomic.Int32
	old := tokenServer("old", &hits)
	c := NewClient(old.URL, "old")
	var asked atomic.Int32
	var fresh *httptest.Server
	c.SetReauth(func(context.Context) (string, string, error) {
		asked.Add(1)
		return fresh.URL, "new", nil
	})
	if code, body := get(t, c, "a"); code != 200 || body != "ok:a" {
		t.Fatalf("before restart: %d %q", code, body)
	}
	old.Close() // the daemon restarts on another port with another token
	fresh = tokenServer("new", &hits)
	defer fresh.Close()
	if code, body := get(t, c, "b"); code != 200 || body != "ok:b" {
		t.Fatalf("after restart: %d %q (the request body must survive the retry)", code, body)
	}
	if code, _ := get(t, c, "c"); code != 200 || asked.Load() != 1 {
		t.Fatalf("later calls reuse the new address: code %d, asked %d times", code, asked.Load())
	}
}

func TestClientRetriesOnlyWhenTheDaemonChanged(t *testing.T) {
	var hits atomic.Int32
	srv := tokenServer("right", &hits)
	defer srv.Close()
	c := NewClient(srv.URL, "wrong")
	c.SetReauth(func(context.Context) (string, string, error) { return srv.URL, "wrong", nil })
	if code, _ := get(t, c, "a"); code != http.StatusUnauthorized {
		t.Fatalf("code = %d, want 401", code)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1: an unchanged daemon must not be retried", hits.Load())
	}
}
