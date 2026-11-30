package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
)

type egressSetIn struct {
	Desktop         string              `json:"desktop" jsonschema:"name of the desktop"`
	Proxies         []string            `json:"proxies,omitempty" jsonschema:"upstream proxies such as http://user:pass@host:port, https://host:443 or socks5://user:pass@host:1080; several rotate with failover; empty goes direct"`
	Rotate          string              `json:"rotate,omitempty" jsonschema:"sticky (default: one proxy per desktop until it fails) or round-robin (the next proxy for every connection)"`
	Allow           []string            `json:"allow,omitempty" jsonschema:"only these destinations: host names (subdomains included), IPs or CIDR ranges"`
	Deny            []string            `json:"deny,omitempty" jsonschema:"destinations to refuse: host names (subdomains included), IPs or CIDR ranges"`
	Strict          bool                `json:"strict,omitempty" jsonschema:"let nothing leave the desktop except through adf (apps that ignore the proxy lose the network); may restart the desktop once"`
	BlockPrivate    bool                `json:"block_private,omitempty" jsonschema:"refuse direct connections to private networks (10/8, 172.16/12, 192.168/16)"`
	Routes          map[string][]string `json:"routes,omitempty" jsonschema:"named alternative proxy lists; an app selects one by giving its name as the proxy user name"`
	BlockTrackers   bool                `json:"block_trackers,omitempty" jsonschema:"refuse known ad, tracking and audience-measurement hosts: ad-heavy news and video pages load faster and use far less of the desktop's memory, so they are much less likely to hang it (consent tools, CDNs and tag managers are left alone)"`
	CNAMECheck      string              `json:"cname_check,omitempty" jsonschema:"with block_trackers and proxies: also refuse names whose CNAME chain leads to a tracker, for connections through an upstream proxy (direct ones are always checked). off (default); local asks this computer's DNS resolver, which then sees every host name; doh asks a DNS-over-HTTPS server through the same upstream proxy, so the local resolver never sees the names"`
	CNAMEDoH        string              `json:"cname_doh,omitempty" jsonschema:"https DoH JSON endpoint for cname_check=doh; default is the daemon's ADF_CNAME_DOH_URL or Cloudflare's cloudflare-dns.com/dns-query"`
	BlockIPLiterals bool                `json:"block_ip_literals,omitempty" jsonschema:"refuse connections to bare IP addresses (v4 or v6) unless an allow entry matches; for locked-down tasks, it breaks pages and apps that use IP URLs"`
}

type egressDesktopIn struct {
	Desktop string `json:"desktop" jsonschema:"name of the desktop"`
}

type egressFlowsIn struct {
	Desktop string `json:"desktop" jsonschema:"name of the desktop"`
	Limit   int    `json:"limit,omitempty" jsonschema:"how many recent connections to list (default 30)"`
}

func (t *tools) addEgress(s *mcp.Server) {
	if t.opts.Egress == nil {
		return
	}
	mcp.AddTool(s, &mcp.Tool{
		Name: "egress_set",
		Description: "Route a desktop's outbound connections through the host: upstream proxies (with rotation and failover), " +
			"allow and deny lists, blocking of ad and tracking hosts (block_trackers: use it for ad-heavy news and video pages), and strict mode. Replaces the desktop's previous egress rules. Proxy logins stay on the " +
			"host; the desktop's browser and commands use a local proxy that adf runs inside it.",
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(true)},
	}, recorded(t, "egress_set", func(in egressSetIn) string { return in.Desktop }, func(in egressSetIn) string { return "" }, t.egressSet))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "egress_status",
		Description: "Show a desktop's egress rules (passwords hidden), counters, and proxies that failed lately.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, t.egressStatus)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "egress_clear",
		Description: "Remove a desktop's egress rules, so it reaches the network directly again.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false)},
	}, recorded(t, "egress_clear", func(in egressDesktopIn) string { return in.Desktop }, func(egressDesktopIn) string { return "" }, t.egressClear))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "egress_flows",
		Description: "List a desktop's recent outbound connections through adf: destination, route, bytes, and why any were refused.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, t.egressFlows)
}

func (t *tools) egressSet(ctx context.Context, _ *mcp.CallToolRequest, in egressSetIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	st, err := t.opts.Egress.SetEgress(ctx, in.Desktop, egress.Rules{
		Proxies: in.Proxies, Rotate: in.Rotate, Allow: in.Allow, Deny: in.Deny,
		Strict: in.Strict, BlockPrivate: in.BlockPrivate, BlockTrackers: in.BlockTrackers, Routes: in.Routes,
		CNAMECheck: in.CNAMECheck, CNAMEDoH: in.CNAMEDoH, BlockIPLiterals: in.BlockIPLiterals,
	})
	if err != nil {
		return nil, nil, explain(in.Desktop, err)
	}
	return textResult(statusLines(st)...), nil, nil
}

func (t *tools) egressStatus(ctx context.Context, _ *mcp.CallToolRequest, in egressDesktopIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	st, err := t.opts.Egress.EgressStatus(ctx, in.Desktop)
	if err != nil {
		return nil, nil, explain(in.Desktop, err)
	}
	return textResult(statusLines(st)...), nil, nil
}

func (t *tools) egressClear(ctx context.Context, _ *mcp.CallToolRequest, in egressDesktopIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	if err := t.opts.Egress.ClearEgress(ctx, in.Desktop); err != nil {
		return nil, nil, explain(in.Desktop, err)
	}
	return textResult(in.Desktop + " reaches the network directly again"), nil, nil
}

func (t *tools) egressFlows(ctx context.Context, _ *mcp.CallToolRequest, in egressFlowsIn) (*mcp.CallToolResult, any, error) {
	if err := fleet.ValidateName(in.Desktop); err != nil {
		return nil, nil, err
	}
	n := in.Limit
	if n <= 0 {
		n = 30
	}
	flows, err := t.opts.Egress.EgressFlows(ctx, in.Desktop, n)
	if err != nil {
		return nil, nil, explain(in.Desktop, err)
	}
	if len(flows) == 0 {
		return textResult("no connections through adf yet"), nil, nil
	}
	lines := make([]string, 0, len(flows))
	for _, f := range flows {
		lines = append(lines, FlowLine(f))
	}
	return textResult(lines...), nil, nil
}

func statusLines(st service.EgressStatus) []string {
	lines := []string{fmt.Sprintf("%s: %s", st.Desktop, st.Summary)}
	if st.Proxy != "" {
		lines = append(lines, "local proxy in the desktop: http://"+st.Proxy+" (also SOCKS5)")
	}
	tot := st.Totals
	lines = append(lines, fmt.Sprintf("connections: %d (%d open, %d refused, %d failed), %s sent, %s received",
		tot.Flows, tot.Open, tot.Denied, tot.Failed, bytesText(tot.Sent), bytesText(tot.Received)))
	for p, until := range st.DownTill {
		lines = append(lines, fmt.Sprintf("proxy %s failed; tried last until %s", p, until.Format(time.Kitchen)))
	}
	if st.Note != "" {
		lines = append(lines, "note: "+st.Note)
	}
	return lines
}

// FlowLine describes one connection on a line.
func FlowLine(f egress.Flow) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", f.Start.Local().Format("15:04:05"), f.Target)
	if f.Route != "" {
		fmt.Fprintf(&b, " [%s]", f.Route)
	}
	if f.Via != "" {
		fmt.Fprintf(&b, " via %s", f.Via)
	}
	switch {
	case f.Denied:
		fmt.Fprintf(&b, " REFUSED: %s", f.Error)
	case f.Error != "":
		fmt.Fprintf(&b, " FAILED: %s", f.Error)
	default:
		fmt.Fprintf(&b, " %s up, %s down, %.1fs", bytesText(f.Sent), bytesText(f.Received), f.Duration)
		if f.Open {
			b.WriteString(" (open)")
		}
	}
	return b.String()
}

func bytesText(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
