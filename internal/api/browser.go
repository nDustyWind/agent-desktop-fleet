package api

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/browser"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
)

// BrowserBackend is what the browser routes need: the Browser service plus raw DevTools
// connections for the CDP proxy.
type BrowserBackend interface {
	Tabs(ctx context.Context, desktop string) ([]browser.Tab, error)
	Open(ctx context.Context, desktop string, req browser.OpenRequest) (browser.Tab, error)
	CloseTab(ctx context.Context, desktop, tab string) error
	Contexts(ctx context.Context, desktop string) ([]browser.Context, error)
	NewContext(ctx context.Context, desktop string, req browser.ContextRequest) (browser.Context, error)
	CloseContext(ctx context.Context, desktop, id string) error
	Navigate(ctx context.Context, desktop, tab string, req browser.NavigateRequest) (browser.Tab, error)
	Snapshot(ctx context.Context, desktop, tab string, req browser.SnapshotRequest) (browser.Snapshot, error)
	Act(ctx context.Context, desktop, tab string, req browser.ActRequest) (browser.ActResult, error)
	Extract(ctx context.Context, desktop, tab string, req browser.ExtractRequest) (browser.ExtractResult, error)
	Eval(ctx context.Context, desktop, tab, expression string) (json.RawMessage, error)
	Screenshot(ctx context.Context, desktop, tab string, req browser.ScreenshotRequest) ([]byte, error)
	Run(ctx context.Context, req browser.RunRequest) (browser.RunResult, error)
	DialDevTools(ctx context.Context, desktop string) (net.Conn, error)
	DevToolsAddr() string
}

func (s *Server) browserRoutes(mux *http.ServeMux) {
	if s.opts.Browser == nil {
		return
	}
	b := s.opts.Browser
	if h, ok := b.(interface {
		Health(ctx context.Context, desktop string) string
	}); ok {
		mux.HandleFunc("GET /v1/desktops/{name}/browser/health", s.onDesktop(func(ctx context.Context, name string, _ *http.Request) (any, error) {
			return map[string]string{"state": h.Health(ctx, name)}, nil
		}))
	}
	mux.HandleFunc("GET /v1/desktops/{name}/browser/tabs", s.onDesktop(func(ctx context.Context, name string, _ *http.Request) (any, error) {
		tabs, err := b.Tabs(ctx, name)
		return map[string]any{"tabs": tabs}, err
	}))
	mux.HandleFunc("POST /v1/desktops/{name}/browser/tabs", s.progress(s.desktopBody(func(ctx context.Context, name string, _ *http.Request, body []byte) (any, error) {
		var req browser.OpenRequest
		if err := unmarshal(body, &req); err != nil {
			return nil, err
		}
		tab, err := b.Open(ctx, name, req)
		if err != nil && tab.ID != "" {
			return nil, &tabError{tab: tab, err: err}
		}
		return tab, err
	})))
	mux.HandleFunc("DELETE /v1/desktops/{name}/browser/tabs/{tab}", s.onDesktop(func(ctx context.Context, name string, r *http.Request) (any, error) {
		return nil, b.CloseTab(ctx, name, r.PathValue("tab"))
	}))
	mux.HandleFunc("POST /v1/desktops/{name}/browser/tabs/{tab}/navigate", s.tabOp(func(ctx context.Context, name, tab string, body []byte) (any, error) {
		var req browser.NavigateRequest
		if err := unmarshal(body, &req); err != nil {
			return nil, err
		}
		return b.Navigate(ctx, name, tab, req)
	}))
	mux.HandleFunc("POST /v1/desktops/{name}/browser/tabs/{tab}/snapshot", s.tabOp(func(ctx context.Context, name, tab string, body []byte) (any, error) {
		var req browser.SnapshotRequest
		if err := unmarshal(body, &req); err != nil {
			return nil, err
		}
		return b.Snapshot(ctx, name, tab, req)
	}))
	mux.HandleFunc("POST /v1/desktops/{name}/browser/tabs/{tab}/act", s.tabOp(func(ctx context.Context, name, tab string, body []byte) (any, error) {
		var req browser.ActRequest
		if err := unmarshal(body, &req); err != nil {
			return nil, err
		}
		return b.Act(ctx, name, tab, req)
	}))
	mux.HandleFunc("POST /v1/desktops/{name}/browser/tabs/{tab}/extract", s.tabOp(func(ctx context.Context, name, tab string, body []byte) (any, error) {
		var req browser.ExtractRequest
		if err := unmarshal(body, &req); err != nil {
			return nil, err
		}
		return b.Extract(ctx, name, tab, req)
	}))
	mux.HandleFunc("POST /v1/desktops/{name}/browser/tabs/{tab}/eval", s.tabOp(func(ctx context.Context, name, tab string, body []byte) (any, error) {
		var req struct {
			Expression string `json:"expression"`
		}
		if err := unmarshal(body, &req); err != nil {
			return nil, err
		}
		v, err := b.Eval(ctx, name, tab, req.Expression)
		return map[string]json.RawMessage{"value": v}, err
	}))
	mux.HandleFunc("GET /v1/desktops/{name}/browser/tabs/{tab}/screenshot", s.browserScreenshot)
	mux.HandleFunc("GET /v1/desktops/{name}/browser/contexts", s.onDesktop(func(ctx context.Context, name string, _ *http.Request) (any, error) {
		cs, err := b.Contexts(ctx, name)
		return map[string]any{"contexts": cs}, err
	}))
	mux.HandleFunc("POST /v1/desktops/{name}/browser/contexts", s.desktopJSON(func(ctx context.Context, name string, _ *http.Request, body []byte) (any, error) {
		var req browser.ContextRequest
		if err := unmarshal(body, &req); err != nil {
			return nil, err
		}
		return b.NewContext(ctx, name, req)
	}))
	mux.HandleFunc("DELETE /v1/desktops/{name}/browser/contexts/{id}", s.onDesktop(func(ctx context.Context, name string, r *http.Request) (any, error) {
		return nil, b.CloseContext(ctx, name, r.PathValue("id"))
	}))
	mux.HandleFunc("POST /v1/browser/run", s.progress(func(ctx context.Context, r *http.Request) (any, error) {
		var req browser.RunRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
			return nil, fmt.Errorf("%w: bad request body: %v", browser.ErrBadInput, err)
		}
		for _, d := range req.Desktops {
			if err := fleet.ValidateName(d); err != nil {
				return nil, err
			}
			s.touch(d)
		}
		start := time.Now()
		res, err := b.Run(ctx, req)
		for _, d := range req.Desktops {
			s.sdkRecord(r, d, "browser_run", fmt.Sprintf("%d URLs", len(req.URLs)), start, err)
		}
		return res, err
	}))
}

func unmarshal(body []byte, v any) error {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("%w: bad request body: %v", browser.ErrBadInput, err)
	}
	return nil
}

// onDesktop serves a call on a validated desktop; a nil result is 204.
func (s *Server) onDesktop(fn func(ctx context.Context, name string, r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if err := fleet.ValidateName(name); err != nil {
			writeErr(w, err)
			return
		}
		s.touch(name)
		v, err := fn(r.Context(), name, r)
		if err != nil {
			writeErr(w, err)
			return
		}
		if v == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, v)
	}
}

// desktopBody adapts a call with a JSON body to the progress helper.
func (s *Server) desktopBody(fn func(ctx context.Context, name string, r *http.Request, body []byte) (any, error)) func(ctx context.Context, r *http.Request) (any, error) {
	return func(ctx context.Context, r *http.Request) (any, error) {
		name := r.PathValue("name")
		if err := fleet.ValidateName(name); err != nil {
			return nil, err
		}
		s.touch(name)
		body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			return nil, err
		}
		start := time.Now()
		v, err := fn(ctx, name, r, body)
		s.sdkRecord(r, name, "browser_"+lastSegment(r.URL.Path), "", start, err)
		return v, err
	}
}

func (s *Server) desktopJSON(fn func(ctx context.Context, name string, r *http.Request, body []byte) (any, error)) http.HandlerFunc {
	h := s.desktopBody(fn)
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := h(r.Context(), r)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, v)
	}
}

func (s *Server) tabOp(fn func(ctx context.Context, name, tab string, body []byte) (any, error)) http.HandlerFunc {
	return s.desktopJSON(func(ctx context.Context, name string, r *http.Request, body []byte) (any, error) {
		return fn(ctx, name, r.PathValue("tab"), body)
	})
}

func lastSegment(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

func (s *Server) browserScreenshot(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := fleet.ValidateName(name); err != nil {
		writeErr(w, err)
		return
	}
	s.touch(name)
	q := r.URL.Query()
	quality, _ := strconv.Atoi(q.Get("quality"))
	req := browser.ScreenshotRequest{Format: q.Get("format"), Quality: quality, FullPage: q.Get("full_page") == "true" || q.Get("full_page") == "1"}
	img, err := s.opts.Browser.Screenshot(r.Context(), name, r.PathValue("tab"), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	ct := "image/png"
	if len(img) > 2 && img[0] == 0xFF && img[1] == 0xD8 {
		ct = "image/jpeg"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(img)
}

// CDPHandler proxies the DevTools protocol of a desktop's browser, so Playwright
// (connectOverCDP), Puppeteer or Playwright MCP (--cdp-endpoint) can drive it:
//
//	http://127.0.0.1:7400/v1/desktops/NAME/cdp
//
// It accepts the token as a bearer header or, for tools that cannot send headers, as the
// token query parameter, which the WebSocket URLs it hands out carry along.
func (s *Server) CDPHandler() http.Handler {
	want := []byte(s.opts.Token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queryToken := r.URL.Query().Get("token")
		got := queryToken
		if scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
			got, queryToken = tok, ""
		}
		if subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if s.opts.Browser == nil {
			http.Error(w, "the browser is not available in this adf", http.StatusNotFound)
			return
		}
		name := r.PathValue("name")
		if err := fleet.ValidateName(name); err != nil {
			writeErr(w, err)
			return
		}
		s.touch(name)
		s.cdpProxy(name, r.Host, queryToken).ServeHTTP(w, r)
	})
}

func (s *Server) cdpProxy(name, host, queryToken string) *httputil.ReverseProxy {
	b := s.opts.Browser
	inner := b.DevToolsAddr()
	prefix := "/v1/desktops/" + name + "/cdp"
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			path := strings.TrimPrefix(pr.In.URL.Path, prefix)
			if path == "" {
				path = "/json/version"
			}
			q := pr.In.URL.Query()
			q.Del("token")
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.URL.Path, pr.Out.URL.RawPath = "http", inner, path, ""
			pr.Out.URL.RawQuery = q.Encode()
			// DevTools only answers requests for localhost or an IP address, and refuses
			// WebSockets with an Origin it was not told to allow. The token stays here.
			pr.Out.Host = inner
			pr.Out.Header.Del("Origin")
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-Adf-Source")
		},
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return b.DialDevTools(ctx, name)
			},
			DisableKeepAlives: true,
		},
		ModifyResponse: func(res *http.Response) error {
			if !strings.HasPrefix(res.Request.URL.Path, "/json") || res.StatusCode != http.StatusOK {
				return nil
			}
			body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
			res.Body.Close()
			if err != nil {
				return err
			}
			// Point the WebSocket URLs at this proxy, with the token when the client sent it that way.
			body = rewriteWS(body, "ws://"+inner, "ws://"+host+prefix, queryToken)
			res.Body = io.NopCloser(bytes.NewReader(body))
			res.ContentLength = int64(len(body))
			res.Header.Set("Content-Length", strconv.Itoa(len(body)))
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeErr(w, err)
		},
	}
}

// rewriteWS replaces DevTools' own WebSocket URLs in a /json response.
func rewriteWS(body []byte, from, to, token string) []byte {
	var doc any
	if json.Unmarshal(body, &doc) != nil {
		return body
	}
	fix := func(v any) any {
		s, ok := v.(string)
		if !ok || !strings.HasPrefix(s, from) {
			return v
		}
		out := to + strings.TrimPrefix(s, from)
		if token != "" {
			out += "?token=" + token
		}
		return out
	}
	var walk func(v any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case map[string]any:
			for k, x := range t {
				if k == "webSocketDebuggerUrl" {
					t[k] = fix(x)
				} else {
					t[k] = walk(x)
				}
			}
		case []any:
			for i, x := range t {
				t[i] = walk(x)
			}
		}
		return v
	}
	out, err := json.Marshal(walk(doc))
	if err != nil {
		return body
	}
	return out
}
