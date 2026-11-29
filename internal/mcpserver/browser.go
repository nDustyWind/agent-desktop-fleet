package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/browser"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
)

// maxBrowserText caps text a browser tool returns, to protect the agent's context window.
const maxBrowserText = 100 * 1024

type browserOpenIn struct {
	Desktop  string `json:"desktop" jsonschema:"name of the desktop, as given to create_desktop"`
	URL      string `json:"url,omitempty" jsonschema:"page to load; empty opens a blank tab"`
	Context  string `json:"context,omitempty" jsonschema:"context ID from browser_context or browser_tabs; empty is the default profile, whose cookies and logins persist"`
	Isolated bool   `json:"isolated,omitempty" jsonschema:"open in a fresh isolated context (own cookies and storage), closed with the tab"`
	Proxy    string `json:"proxy,omitempty" jsonschema:"proxy for the fresh isolated context, such as http://user:pass@host:port or socks5://host:port; implies isolated"`
	Wait     string `json:"wait,omitempty" jsonschema:"load (default), domcontentloaded, networkidle or none"`
	Snapshot *bool  `json:"snapshot,omitempty" jsonschema:"return a snapshot of the page (default true)"`
}

type browserTabIn struct {
	Desktop string `json:"desktop" jsonschema:"name of the desktop"`
	Tab     string `json:"tab" jsonschema:"tab ID from browser_open or browser_tabs"`
}

type browserTabsIn struct {
	Desktop string `json:"desktop" jsonschema:"name of the desktop"`
}

type browserNavigateIn struct {
	Desktop  string `json:"desktop" jsonschema:"name of the desktop"`
	Tab      string `json:"tab" jsonschema:"tab ID"`
	URL      string `json:"url" jsonschema:"page to load"`
	Wait     string `json:"wait,omitempty" jsonschema:"load (default), domcontentloaded, networkidle or none"`
	Snapshot *bool  `json:"snapshot,omitempty" jsonschema:"return a snapshot of the page (default true)"`
}

type browserSnapshotIn struct {
	Desktop         string `json:"desktop" jsonschema:"name of the desktop"`
	Tab             string `json:"tab" jsonschema:"tab ID"`
	Root            string `json:"root,omitempty" jsonschema:"CSS selector to snapshot only part of the page"`
	InteractiveOnly bool   `json:"interactive_only,omitempty" jsonschema:"list only elements with refs (links, buttons, fields), without text"`
	MaxChars        int    `json:"max_chars,omitempty" jsonschema:"cap on the snapshot's length (default 24000)"`
}

type browserActIn struct {
	Desktop  string   `json:"desktop" jsonschema:"name of the desktop"`
	Tab      string   `json:"tab" jsonschema:"tab ID"`
	Action   string   `json:"action" jsonschema:"click, double_click, hover, fill, type, press, select, check, uncheck, scroll, back, forward, reload or wait"`
	Ref      string   `json:"ref,omitempty" jsonschema:"element ref from the latest snapshot, such as e12"`
	Text     string   `json:"text,omitempty" jsonschema:"fill: the field's new content; type: text to type key by key; wait: text to wait for"`
	Keys     string   `json:"keys,omitempty" jsonschema:"press: keys such as Enter, Tab, Escape, Control+A or 'Tab Tab Enter'"`
	Values   []string `json:"values,omitempty" jsonschema:"select: option values or labels"`
	Selector string   `json:"selector,omitempty" jsonschema:"wait: CSS selector to wait for"`
	DY       int      `json:"dy,omitempty" jsonschema:"scroll: pixels to scroll the page down (negative is up) when no ref is given; default 600"`
	MS       int      `json:"ms,omitempty" jsonschema:"wait: milliseconds to wait when no text or selector is given"`
	Snapshot *bool    `json:"snapshot,omitempty" jsonschema:"return a new snapshot after the action (default true)"`
}

type browserExtractIn struct {
	Desktop  string            `json:"desktop" jsonschema:"name of the desktop"`
	Tab      string            `json:"tab" jsonschema:"tab ID"`
	Format   string            `json:"format,omitempty" jsonschema:"text (default), markdown, html, links or fields"`
	Selector string            `json:"selector,omitempty" jsonschema:"CSS selector: the part of the page to extract, or for fields the repeated item (such as .product)"`
	Fields   map[string]string `json:"fields,omitempty" jsonschema:"fields format: name to CSS selector inside each item, ending in @attr for an attribute (such as a@href); empty selects the item itself"`
	MaxChars int               `json:"max_chars,omitempty" jsonschema:"cap on text length (default 100000)"`
}

type browserEvalIn struct {
	Desktop    string `json:"desktop" jsonschema:"name of the desktop"`
	Tab        string `json:"tab" jsonschema:"tab ID"`
	Expression string `json:"expression" jsonschema:"JavaScript run in the page: one expression or several statements, top-level await allowed; the value of the last statement is returned as JSON"`
}

type browserScreenshotIn struct {
	Desktop  string `json:"desktop" jsonschema:"name of the desktop"`
	Tab      string `json:"tab" jsonschema:"tab ID"`
	FullPage bool   `json:"full_page,omitempty" jsonschema:"capture the whole page, not just the visible part"`
}

type browserCloseIn struct {
	Desktop string `json:"desktop" jsonschema:"name of the desktop"`
	Tab     string `json:"tab,omitempty" jsonschema:"tab ID to close"`
	Context string `json:"context,omitempty" jsonschema:"context ID to close, with all its tabs"`
}

type browserContextIn struct {
	Desktop string `json:"desktop" jsonschema:"name of the desktop"`
	Proxy   string `json:"proxy,omitempty" jsonschema:"proxy for every tab in the context, such as http://user:pass@host:port"`
	Bypass  string `json:"bypass,omitempty" jsonschema:"hosts that skip the proxy, such as *.internal,example.com"`
}

type browserRunIn struct {
	Desktops    []string                `json:"desktops" jsonschema:"desktops to spread the work over"`
	URLs        []string                `json:"urls" jsonschema:"pages to load, each in its own tab"`
	Concurrency int                     `json:"concurrency,omitempty" jsonschema:"tabs at once per desktop (default 4, at most 32)"`
	Proxy       string                  `json:"proxy,omitempty" jsonschema:"proxy for every page"`
	Proxies     []string                `json:"proxies,omitempty" jsonschema:"proxies to rotate through, one per page; a retry uses the next"`
	Shared      bool                    `json:"shared,omitempty" jsonschema:"use the default profile (shared cookies, such as a login) instead of a fresh context per page"`
	Wait        string                  `json:"wait,omitempty" jsonschema:"load (default), domcontentloaded or networkidle"`
	WaitFor     string                  `json:"wait_for,omitempty" jsonschema:"CSS selector to wait for after loading"`
	Extract     *browser.ExtractRequest `json:"extract,omitempty" jsonschema:"what to extract from each page, as in browser_extract (format, selector, fields)"`
	Snapshot    bool                    `json:"snapshot,omitempty" jsonschema:"include each page's snapshot"`
	TimeoutMS   int                     `json:"timeout_ms,omitempty" jsonschema:"per page (default 45000)"`
}

func (t *tools) addBrowser(s *mcp.Server) {
	if t.opts.Browser == nil {
		return
	}
	mcp.AddTool(s, &mcp.Tool{
		Name: "browser_open",
		Description: "Open a Chromium tab in a desktop and load a page; returns the tab ID and a text snapshot of the page " +
			"in which links, buttons and fields have refs (such as [ref=e12]) to pass to browser_act. Tabs run in parallel, " +
			"so open several to work on many pages at once. isolated gives the tab its own cookies; proxy routes it through a proxy. " +
			"Prefer the browser tools over screenshots and clicks for web pages: they are faster and exact.",
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(true)},
	}, recorded(t, "browser_open", func(in browserOpenIn) string { return in.Desktop }, func(in browserOpenIn) string { return in.URL }, t.browserOpen))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_tabs",
		Description: "List the desktop's browser tabs and contexts (isolated profiles and their proxies).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, t.browserTabs)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_navigate",
		Description: "Load a URL in a tab and return a snapshot.",
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(true)},
	}, recorded(t, "browser_navigate", func(in browserNavigateIn) string { return in.Desktop }, func(in browserNavigateIn) string { return in.URL }, t.browserNavigate))
	mcp.AddTool(s, &mcp.Tool{
		Name: "browser_snapshot",
		Description: "Describe a tab as text: headings, text, and links, buttons and fields with refs to act on. " +
			"Refs stay valid until the page navigates; take a new snapshot after that.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, t.browserSnapshot)
	mcp.AddTool(s, &mcp.Tool{
		Name: "browser_act",
		Description: "Act on a tab: click, double_click, hover, fill (replace a field's text), type (key by key), press keys, " +
			"select options, check, uncheck, scroll, back, forward, reload, or wait for text or a selector. Clicks and keys are " +
			"real input events. Returns whether the page navigated, any tabs it opened, and a new snapshot.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(true)},
	}, recorded(t, "browser_act", func(in browserActIn) string { return in.Desktop }, browserActDetail, t.browserAct))
	mcp.AddTool(s, &mcp.Tool{
		Name: "browser_extract",
		Description: "Extract content from a tab: text, markdown, html, links, or fields (one record per repeated item, " +
			"such as selector .product with fields {\"title\": \"h2\", \"url\": \"a@href\", \"price\": \".price\"}).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, t.browserExtract)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_eval",
		Description: "Run JavaScript in a tab and return the value of its last statement as JSON. Statements and top-level await are allowed, and promises are awaited.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true)},
	}, recorded(t, "browser_eval", func(in browserEvalIn) string { return in.Desktop }, nil, t.browserEval))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_screenshot",
		Description: "Capture a tab as an image (the page only, without the rest of the desktop).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, t.browserScreenshot)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_context",
		Description: "Create an isolated browser context (its own cookies, storage and proxy) to open tabs in with browser_open context.",
	}, recorded(t, "browser_context", func(in browserContextIn) string { return in.Desktop }, nil, t.browserContext))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_close",
		Description: "Close a tab, or a context with all its tabs.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true), IdempotentHint: true},
	}, recorded(t, "browser_close", func(in browserCloseIn) string { return in.Desktop }, nil, t.browserClose))
	mcp.AddTool(s, &mcp.Tool{
		Name: "browser_run",
		Description: "Load many URLs in parallel across one or more desktops (each page in its own tab, by default its own " +
			"isolated context, optionally through rotating proxies), extract from each, and return every result in order. " +
			"Use it for scraping or checking many pages; failed pages are retried once.",
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(true)},
	}, recorded(t, "browser_run", func(in browserRunIn) string { return strings.Join(in.Desktops, ",") },
		func(in browserRunIn) string { return fmt.Sprintf("%d URLs", len(in.URLs)) }, t.browserRun))
}

func browserActDetail(in browserActIn) string {
	d := in.Action
	if in.Ref != "" {
		d += " " + in.Ref
	}
	if in.Action == browser.ActFill || in.Action == browser.ActType {
		d += fmt.Sprintf(" (%d characters)", len([]rune(in.Text))) // never the text: it can be a password
	}
	if in.Keys != "" {
		d += " " + in.Keys
	}
	return d
}

func textResult(parts ...string) *mcp.CallToolResult {
	text := strings.Join(parts, "\n")
	if len(text) > maxBrowserText {
		text = text[:maxBrowserText] + "\n[truncated]"
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

func tabLine(tab browser.Tab) string {
	return fmt.Sprintf("tab %s (context %s): %s <%s>", tab.ID, tab.Context, tab.Title, tab.URL)
}

func want(b *bool) bool { return b == nil || *b }

func (t *tools) browserOpen(ctx context.Context, req *mcp.CallToolRequest, in browserOpenIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	ctx, done := withProgress(ctx, req)
	defer done()
	or := browser.OpenRequest{URL: in.URL, Context: in.Context, Wait: in.Wait}
	if in.Isolated || in.Proxy != "" {
		or.NewContext = &browser.ContextRequest{Proxy: in.Proxy}
	}
	tab, err := t.opts.Browser.Open(ctx, in.Desktop, or)
	if err != nil {
		if tab.ID != "" {
			return textResult(tabLine(tab), "error: "+err.Error()), nil, nil
		}
		return nil, nil, explain(in.Desktop, err)
	}
	if !want(in.Snapshot) {
		return textResult(tabLine(tab)), nil, nil
	}
	snap, err := t.opts.Browser.Snapshot(ctx, in.Desktop, tab.ID, browser.SnapshotRequest{})
	if err != nil {
		return nil, nil, err
	}
	return textResult(tabLine(snap.Tab), snap.Text), nil, nil
}

func (t *tools) browserTabs(ctx context.Context, _ *mcp.CallToolRequest, in browserTabsIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	tabs, err := t.opts.Browser.Tabs(ctx, in.Desktop)
	if err != nil {
		return nil, nil, explain(in.Desktop, err)
	}
	cs, err := t.opts.Browser.Contexts(ctx, in.Desktop)
	if err != nil {
		return nil, nil, err
	}
	lines := []string{"tabs:"}
	for _, tab := range tabs {
		lines = append(lines, "  "+tabLine(tab))
	}
	lines = append(lines, "contexts:")
	for _, c := range cs {
		l := fmt.Sprintf("  %s: %d tabs", c.ID, c.Tabs)
		if c.Proxy != "" {
			l += ", proxy " + c.Proxy
		}
		lines = append(lines, l)
	}
	return textResult(lines...), nil, nil
}

func (t *tools) browserNavigate(ctx context.Context, _ *mcp.CallToolRequest, in browserNavigateIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	tab, err := t.opts.Browser.Navigate(ctx, in.Desktop, in.Tab, browser.NavigateRequest{URL: in.URL, Wait: in.Wait})
	if err != nil {
		return nil, nil, explain(in.Desktop, err)
	}
	if !want(in.Snapshot) {
		return textResult(tabLine(tab)), nil, nil
	}
	snap, err := t.opts.Browser.Snapshot(ctx, in.Desktop, in.Tab, browser.SnapshotRequest{})
	if err != nil {
		return nil, nil, err
	}
	return textResult(tabLine(snap.Tab), snap.Text), nil, nil
}

func (t *tools) browserSnapshot(ctx context.Context, _ *mcp.CallToolRequest, in browserSnapshotIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	snap, err := t.opts.Browser.Snapshot(ctx, in.Desktop, in.Tab, browser.SnapshotRequest{Root: in.Root, InteractiveOnly: in.InteractiveOnly, MaxChars: in.MaxChars})
	if err != nil {
		return nil, nil, explain(in.Desktop, err)
	}
	return textResult(tabLine(snap.Tab), snap.Text), nil, nil
}

func (t *tools) browserAct(ctx context.Context, _ *mcp.CallToolRequest, in browserActIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	res, err := t.opts.Browser.Act(ctx, in.Desktop, in.Tab, browser.ActRequest{Action: in.Action, Ref: in.Ref, Text: in.Text,
		Keys: in.Keys, Values: in.Values, Selector: in.Selector, DY: in.DY, MS: in.MS, Snapshot: want(in.Snapshot)})
	if err != nil {
		return nil, nil, explain(in.Desktop, err)
	}
	lines := []string{tabLine(res.Tab)}
	if res.Navigated {
		lines = append(lines, "the page navigated; refs from before no longer apply")
	}
	for _, o := range res.Opened {
		lines = append(lines, "opened "+tabLine(o))
	}
	if res.Snapshot != nil {
		lines = append(lines, res.Snapshot.Text)
	}
	return textResult(lines...), nil, nil
}

func (t *tools) browserExtract(ctx context.Context, _ *mcp.CallToolRequest, in browserExtractIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	res, err := t.opts.Browser.Extract(ctx, in.Desktop, in.Tab, browser.ExtractRequest{Format: in.Format, Selector: in.Selector, Fields: in.Fields, MaxChars: in.MaxChars})
	if err != nil {
		return nil, nil, explain(in.Desktop, err)
	}
	var s string
	if json.Unmarshal(res.Data, &s) == nil {
		return textResult(tabLine(res.Tab), s), nil, nil
	}
	return textResult(tabLine(res.Tab), string(res.Data)), nil, nil
}

func (t *tools) browserEval(ctx context.Context, _ *mcp.CallToolRequest, in browserEvalIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	v, err := t.opts.Browser.Eval(ctx, in.Desktop, in.Tab, in.Expression)
	if err != nil {
		return nil, nil, explain(in.Desktop, err)
	}
	return textResult(string(v)), nil, nil
}

func (t *tools) browserScreenshot(ctx context.Context, _ *mcp.CallToolRequest, in browserScreenshotIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	img, err := t.opts.Browser.Screenshot(ctx, in.Desktop, in.Tab, browser.ScreenshotRequest{FullPage: in.FullPage})
	if err != nil {
		return nil, nil, explain(in.Desktop, err)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: img, MIMEType: "image/png"}}}, nil, nil
}

func (t *tools) browserContext(ctx context.Context, _ *mcp.CallToolRequest, in browserContextIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	c, err := t.opts.Browser.NewContext(ctx, in.Desktop, browser.ContextRequest{Proxy: in.Proxy, Bypass: in.Bypass})
	if err != nil {
		return nil, nil, explain(in.Desktop, err)
	}
	line := "context " + c.ID
	if c.Proxy != "" {
		line += " with proxy " + c.Proxy
	}
	return textResult(line + "; open tabs in it with browser_open context " + c.ID), nil, nil
}

func (t *tools) browserClose(ctx context.Context, _ *mcp.CallToolRequest, in browserCloseIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	switch {
	case in.Tab != "" && in.Context != "":
		return nil, nil, fmt.Errorf("give tab or context, not both")
	case in.Tab != "":
		if err := t.opts.Browser.CloseTab(ctx, in.Desktop, in.Tab); err != nil {
			return nil, nil, explain(in.Desktop, err)
		}
		return textResult("closed tab " + in.Tab), nil, nil
	case in.Context != "":
		if err := t.opts.Browser.CloseContext(ctx, in.Desktop, in.Context); err != nil {
			return nil, nil, explain(in.Desktop, err)
		}
		return textResult("closed context " + in.Context), nil, nil
	}
	return nil, nil, fmt.Errorf("give the tab or context to close")
}

func (t *tools) browserRun(ctx context.Context, req *mcp.CallToolRequest, in browserRunIn) (*mcp.CallToolResult, any, error) {
	for _, d := range in.Desktops {
		if err := fleet.ValidateName(d); err != nil {
			return nil, nil, err
		}
	}
	ctx, done := withProgress(ctx, req)
	defer done()
	res, err := t.opts.Browser.Run(ctx, browser.RunRequest{Desktops: in.Desktops, URLs: in.URLs, Concurrency: in.Concurrency,
		Proxy: in.Proxy, Proxies: in.Proxies, Shared: in.Shared, Wait: in.Wait, WaitFor: in.WaitFor, Extract: in.Extract,
		Snapshot: in.Snapshot, TimeoutMS: in.TimeoutMS})
	if err != nil && len(res.Items) == 0 {
		return nil, nil, err
	}
	b, _ := json.Marshal(res)
	summary := fmt.Sprintf("%d ok, %d failed in %.1fs", res.OK, res.Failed, float64(res.MS)/1000)
	if len(b) > maxBrowserText {
		summary += "; the results are too long to show in full: extract fewer fields or run fewer URLs at a time"
	}
	return textResult(summary, string(b)), nil, nil
}
