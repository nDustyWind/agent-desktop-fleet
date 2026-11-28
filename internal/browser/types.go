package browser

import "encoding/json"

// Tab is one page in a desktop's browser.
type Tab struct {
	ID      string `json:"id"`      // short, stable while the tab lives
	Context string `json:"context"` // "default" or a context ID
	URL     string `json:"url"`
	Title   string `json:"title"`
}

// Context is an isolated browser profile: its own cookies, storage and cache, and
// optionally its own proxy. "default" is the browser's persistent profile.
type Context struct {
	ID    string `json:"id"`
	Proxy string `json:"proxy,omitempty"` // without the password
	Tabs  int    `json:"tabs"`
}

// ContextRequest creates a context.
type ContextRequest struct {
	// Proxy is a proxy URL such as http://user:pass@host:port, https://host:port or
	// socks5://host:port. Chromium cannot authenticate to SOCKS proxies.
	Proxy string `json:"proxy,omitempty"`
	// Bypass lists hosts that skip the proxy, such as "localhost,*.internal".
	Bypass string `json:"bypass,omitempty"`
}

// OpenRequest opens a tab.
type OpenRequest struct {
	URL string `json:"url,omitempty"` // "" opens about:blank
	// Context is the context to open the tab in; "" is the default profile.
	Context string `json:"context,omitempty"`
	// NewContext opens the tab in a new isolated context instead, closed with the tab.
	NewContext *ContextRequest `json:"new_context,omitempty"`
	Wait       string          `json:"wait,omitempty"` // see NavigateRequest
	TimeoutMS  int             `json:"timeout_ms,omitempty"`
}

// Wait conditions for navigation.
const (
	WaitLoad        = "load"             // the load event (default)
	WaitDOM         = "domcontentloaded" // the DOMContentLoaded event
	WaitNetworkIdle = "networkidle"      // no network activity for 500 ms
	WaitNone        = "none"             // return once the navigation is committed
)

// NavigateRequest loads a URL in a tab.
type NavigateRequest struct {
	URL       string `json:"url"`
	Wait      string `json:"wait,omitempty"`
	TimeoutMS int    `json:"timeout_ms,omitempty"`
}

// SnapshotRequest describes a page as text.
type SnapshotRequest struct {
	Root            string `json:"root,omitempty"` // CSS selector; "" is the whole page
	InteractiveOnly bool   `json:"interactive_only,omitempty"`
	MaxChars        int    `json:"max_chars,omitempty"`
}

// Snapshot is a page as an outline of roles, names and element refs. Pass a ref to Act.
type Snapshot struct {
	Tab       Tab    `json:"tab"`
	Text      string `json:"text"`
	Refs      int    `json:"refs"`
	Truncated bool   `json:"truncated,omitempty"`
}

// Browser actions.
const (
	ActClick       = "click"
	ActDoubleClick = "double_click"
	ActHover       = "hover"
	ActFill        = "fill"   // replace the field's content with Text
	ActType        = "type"   // type Text key by key at the focus (or into Ref)
	ActPress       = "press"  // press Keys, such as "Enter" or "Control+A"
	ActSelect      = "select" // choose Values in a <select>
	ActCheck       = "check"
	ActUncheck     = "uncheck"
	ActScroll      = "scroll" // scroll Ref into view, or the page by DY pixels
	ActBack        = "back"
	ActForward     = "forward"
	ActReload      = "reload"
	ActWait        = "wait" // wait for Text or Selector to appear, or for MS milliseconds
)

// ActRequest is one action in a tab.
type ActRequest struct {
	Action   string   `json:"action"`
	Ref      string   `json:"ref,omitempty"` // from a snapshot
	Text     string   `json:"text,omitempty"`
	Keys     string   `json:"keys,omitempty"`
	Values   []string `json:"values,omitempty"`
	Selector string   `json:"selector,omitempty"`
	DY       int      `json:"dy,omitempty"`
	MS       int      `json:"ms,omitempty"`
	// Snapshot returns a new snapshot after the action.
	Snapshot  bool `json:"snapshot,omitempty"`
	TimeoutMS int  `json:"timeout_ms,omitempty"`
}

// ActResult is the tab after an action.
type ActResult struct {
	Tab      Tab       `json:"tab"`
	Snapshot *Snapshot `json:"snapshot,omitempty"`
	// Navigated is true when the action loaded another page.
	Navigated bool `json:"navigated,omitempty"`
	// Opened lists tabs the action opened, such as a link with target=_blank.
	Opened []Tab `json:"opened,omitempty"`
}

// Extract formats.
const (
	FormatText     = "text"
	FormatMarkdown = "markdown"
	FormatHTML     = "html"
	FormatLinks    = "links"
	FormatFields   = "fields"
)

// ExtractRequest pulls content out of a page. See extract.js for the formats.
type ExtractRequest struct {
	Format   string            `json:"format,omitempty"` // default text
	Selector string            `json:"selector,omitempty"`
	Fields   map[string]string `json:"fields,omitempty"`
	MaxChars int               `json:"max_chars,omitempty"`
}

// ExtractResult is extracted content: a string for text, markdown and html, and JSON
// arrays for links and fields.
type ExtractResult struct {
	Tab  Tab             `json:"tab"`
	Data json.RawMessage `json:"data"`
}

// ScreenshotRequest captures a tab.
type ScreenshotRequest struct {
	Format   string `json:"format,omitempty"` // png (default) or jpeg
	Quality  int    `json:"quality,omitempty"`
	FullPage bool   `json:"full_page,omitempty"`
}

// RunRequest loads many URLs in parallel, each in its own tab, and extracts from each.
type RunRequest struct {
	// Desktops share the work; each runs up to Concurrency tabs at once.
	Desktops    []string `json:"desktops"`
	URLs        []string `json:"urls"`
	Concurrency int      `json:"concurrency,omitempty"` // per desktop; default 4
	// Proxy gives every URL's context this proxy. Proxies rotates through a list instead.
	Proxy   string   `json:"proxy,omitempty"`
	Proxies []string `json:"proxies,omitempty"`
	// Shared runs every URL in the default profile instead of a fresh context each, so
	// cookies (such as a login) carry over.
	Shared    bool            `json:"shared,omitempty"`
	Wait      string          `json:"wait,omitempty"`
	WaitFor   string          `json:"wait_for,omitempty"` // a CSS selector to wait for after loading
	Extract   *ExtractRequest `json:"extract,omitempty"`
	Snapshot  bool            `json:"snapshot,omitempty"`
	TimeoutMS int             `json:"timeout_ms,omitempty"` // per URL; default 45 s
	// Retries is how many more times a URL that failed is tried; default 1.
	Retries *int `json:"retries,omitempty"`
}

// RunItem is the outcome for one URL.
type RunItem struct {
	URL      string          `json:"url"`
	Desktop  string          `json:"desktop"`
	OK       bool            `json:"ok"`
	Error    string          `json:"error,omitempty"`
	Status   int             `json:"status,omitempty"` // HTTP status of the page
	FinalURL string          `json:"final_url,omitempty"`
	Title    string          `json:"title,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	Snapshot string          `json:"snapshot,omitempty"`
	Attempts int             `json:"attempts"`
	MS       int64           `json:"ms"`
}

// RunResult is every URL's outcome, in the order given.
type RunResult struct {
	Items  []RunItem `json:"items"`
	OK     int       `json:"ok"`
	Failed int       `json:"failed"`
	MS     int64     `json:"ms"`
}

// EmulateRequest sets how a tab presents itself to the page: its viewport and preferred
// colour scheme. Zero Width and Height keep the window's own size.
type EmulateRequest struct {
	Width  int     `json:"width,omitempty"`
	Height int     `json:"height,omitempty"`
	Scale  float64 `json:"scale,omitempty"` // device pixel ratio; 0 means 1
	Mobile bool    `json:"mobile,omitempty"`
	// ColorScheme is "light", "dark" or "" for the system's.
	ColorScheme string `json:"color_scheme,omitempty"`
}
