package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/browser"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
)

var _ service.Browser = (*Client)(nil)

func tabPath(desktop, tab, op string) string {
	p := desktopPath(desktop, "/browser/tabs/"+url.PathEscape(tab))
	if op != "" {
		p += "/" + op
	}
	return p
}

// Tabs implements service.Browser.
func (c *Client) Tabs(ctx context.Context, desktop string) ([]browser.Tab, error) {
	var out struct {
		Tabs []browser.Tab `json:"tabs"`
	}
	err := c.do(ctx, http.MethodGet, desktopPath(desktop, "/browser/tabs"), nil, nil, &out)
	return out.Tabs, err
}

// Open implements service.Browser.
func (c *Client) Open(ctx context.Context, desktop string, req browser.OpenRequest) (browser.Tab, error) {
	var t browser.Tab
	err := c.doProgress(ctx, http.MethodPost, desktopPath(desktop, "/browser/tabs"), req, &t)
	var te *tabError
	if errors.As(err, &te) {
		return te.tab, te.err // the tab was made but the page did not finish loading
	}
	return t, err
}

// Health reports whether the browser in a desktop answers: "ok", "off" or "unresponsive". An
// unreachable daemon or an unknown desktop is "off", since nothing is known to be wrong.
func (c *Client) Health(ctx context.Context, desktop string) string {
	var out struct {
		State string `json:"state"`
	}
	if err := c.do(ctx, http.MethodGet, desktopPath(desktop, "/browser/health"), nil, nil, &out); err != nil || out.State == "" {
		return browser.HealthOff
	}
	return out.State
}

// CloseTab implements service.Browser.
func (c *Client) CloseTab(ctx context.Context, desktop, tab string) error {
	return c.do(ctx, http.MethodDelete, tabPath(desktop, tab, ""), nil, nil, nil)
}

// Contexts implements service.Browser.
func (c *Client) Contexts(ctx context.Context, desktop string) ([]browser.Context, error) {
	var out struct {
		Contexts []browser.Context `json:"contexts"`
	}
	err := c.do(ctx, http.MethodGet, desktopPath(desktop, "/browser/contexts"), nil, nil, &out)
	return out.Contexts, err
}

// NewContext implements service.Browser.
func (c *Client) NewContext(ctx context.Context, desktop string, req browser.ContextRequest) (browser.Context, error) {
	var out browser.Context
	err := c.do(ctx, http.MethodPost, desktopPath(desktop, "/browser/contexts"), nil, req, &out)
	return out, err
}

// CloseContext implements service.Browser.
func (c *Client) CloseContext(ctx context.Context, desktop, id string) error {
	return c.do(ctx, http.MethodDelete, desktopPath(desktop, "/browser/contexts/"+url.PathEscape(id)), nil, nil, nil)
}

// Navigate implements service.Browser.
func (c *Client) Navigate(ctx context.Context, desktop, tab string, req browser.NavigateRequest) (browser.Tab, error) {
	var t browser.Tab
	err := c.do(ctx, http.MethodPost, tabPath(desktop, tab, "navigate"), nil, req, &t)
	return t, err
}

// Snapshot implements service.Browser.
func (c *Client) Snapshot(ctx context.Context, desktop, tab string, req browser.SnapshotRequest) (browser.Snapshot, error) {
	var s browser.Snapshot
	err := c.do(ctx, http.MethodPost, tabPath(desktop, tab, "snapshot"), nil, req, &s)
	return s, err
}

// Act implements service.Browser.
func (c *Client) Act(ctx context.Context, desktop, tab string, req browser.ActRequest) (browser.ActResult, error) {
	var r browser.ActResult
	err := c.do(ctx, http.MethodPost, tabPath(desktop, tab, "act"), nil, req, &r)
	return r, err
}

// Extract implements service.Browser.
func (c *Client) Extract(ctx context.Context, desktop, tab string, req browser.ExtractRequest) (browser.ExtractResult, error) {
	var r browser.ExtractResult
	err := c.do(ctx, http.MethodPost, tabPath(desktop, tab, "extract"), nil, req, &r)
	return r, err
}

// Eval implements service.Browser.
func (c *Client) Eval(ctx context.Context, desktop, tab, expression string) (json.RawMessage, error) {
	var out struct {
		Value json.RawMessage `json:"value"`
	}
	err := c.do(ctx, http.MethodPost, tabPath(desktop, tab, "eval"), nil, map[string]string{"expression": expression}, &out)
	return out.Value, err
}

// Screenshot implements service.Browser.
func (c *Client) Screenshot(ctx context.Context, desktop, tab string, req browser.ScreenshotRequest) ([]byte, error) {
	q := url.Values{}
	if req.Format != "" {
		q.Set("format", req.Format)
	}
	if req.Quality > 0 {
		q.Set("quality", strconv.Itoa(req.Quality))
	}
	if req.FullPage {
		q.Set("full_page", "true")
	}
	hr, err := c.newRequest(ctx, http.MethodGet, tabPath(desktop, tab, "screenshot"), q, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("reach the adf daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, readError(resp)
	}
	return io.ReadAll(resp.Body)
}

// Run implements service.Browser.
func (c *Client) Run(ctx context.Context, req browser.RunRequest) (browser.RunResult, error) {
	var r browser.RunResult
	err := c.doProgress(ctx, http.MethodPost, "/v1/browser/run", req, &r)
	return r, err
}

// CDPURL is the DevTools endpoint of desktop's browser through the daemon, with the token
// in the URL for tools that cannot send headers.
func (c *Client) CDPURL(desktop string) string {
	return c.url(desktopPath(desktop, "/cdp"), url.Values{"token": {c.Token}})
}
