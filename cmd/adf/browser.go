package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/browser"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
)

func browserCommand(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:   "browser",
		Short: "Drive Chromium in a desktop: tabs, snapshots, actions, extraction, fan-out runs",
		Long: "Chromium runs on each desktop's screen and adf drives it over the DevTools protocol.\n" +
			"Tabs run in parallel; each can have its own isolated context and proxy. A snapshot lists\n" +
			"the page's links, buttons and fields with refs (such as e12) to pass to 'adf browser act'.\n\n" +
			"  adf browser open a https://example.com --isolated\n" +
			"  adf browser act a TAB click --ref e3\n" +
			"  adf browser run -d a,b --urls-file urls.txt --format markdown\n" +
			"  adf browser cdp a          # an endpoint for Playwright connectOverCDP",
	}
	svc := func() (service.Browser, error) {
		if err := a.setup(); err != nil {
			return nil, err
		}
		b := a.browser()
		if b == nil {
			return nil, errors.New("the browser needs the guest agent; unset ADF_AGENT=off")
		}
		return b, nil
	}
	printTab := func(cmd *cobra.Command, t browser.Tab) {
		fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\n", t.ID, t.Context, t.Title, t.URL)
	}

	var openCtx, openProxy, openWait string
	var isolated, openSnap bool
	open := &cobra.Command{
		Use:   "open NAME [URL]",
		Short: "Open a tab and print its ID",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := svc()
			if err != nil {
				return err
			}
			req := browser.OpenRequest{Context: openCtx, Wait: openWait}
			if len(args) == 2 {
				req.URL = args[1]
			}
			if isolated || openProxy != "" {
				req.NewContext = &browser.ContextRequest{Proxy: openProxy}
			}
			ctx := a.progress(cmd.Context(), cmd.ErrOrStderr())
			t, err := b.Open(ctx, args[0], req)
			if err != nil {
				return err
			}
			printTab(cmd, t)
			if openSnap {
				s, err := b.Snapshot(ctx, args[0], t.ID, browser.SnapshotRequest{})
				if err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), s.Text)
			}
			return nil
		},
	}
	open.Flags().StringVar(&openCtx, "context", "", "context to open the tab in (default: the persistent default profile)")
	open.Flags().BoolVar(&isolated, "isolated", false, "open in a fresh isolated context, closed with the tab")
	open.Flags().StringVar(&openProxy, "proxy", "", "proxy for a fresh isolated context, such as http://user:pass@host:port")
	open.Flags().StringVar(&openWait, "wait", "", "load (default), domcontentloaded, networkidle or none")
	open.Flags().BoolVar(&openSnap, "snapshot", false, "print a snapshot of the page too")

	tabs := &cobra.Command{
		Use:   "tabs NAME",
		Short: "List tabs and contexts",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := svc()
			if err != nil {
				return err
			}
			ts, err := b.Tabs(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			for _, t := range ts {
				printTab(cmd, t)
			}
			cs, err := b.Contexts(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout())
			for _, c := range cs {
				fmt.Fprintf(cmd.OutOrStdout(), "context %s\t%d tabs\t%s\n", c.ID, c.Tabs, c.Proxy)
			}
			return nil
		},
	}

	var snapRoot string
	var snapInteractive bool
	snapshot := &cobra.Command{
		Use:   "snapshot NAME TAB",
		Short: "Print a page as text with element refs",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := svc()
			if err != nil {
				return err
			}
			s, err := b.Snapshot(cmd.Context(), args[0], args[1], browser.SnapshotRequest{Root: snapRoot, InteractiveOnly: snapInteractive})
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), s.Text)
			return nil
		},
	}
	snapshot.Flags().StringVar(&snapRoot, "root", "", "CSS selector of the part to describe")
	snapshot.Flags().BoolVar(&snapInteractive, "interactive", false, "list only elements with refs")

	var navWait string
	navigate := &cobra.Command{
		Use:   "navigate NAME TAB URL",
		Short: "Load a URL in a tab",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := svc()
			if err != nil {
				return err
			}
			t, err := b.Navigate(cmd.Context(), args[0], args[1], browser.NavigateRequest{URL: args[2], Wait: navWait})
			if err != nil {
				return err
			}
			printTab(cmd, t)
			return nil
		},
	}
	navigate.Flags().StringVar(&navWait, "wait", "", "load (default), domcontentloaded, networkidle or none")

	var act browser.ActRequest
	actCmd := &cobra.Command{
		Use:   "act NAME TAB ACTION",
		Short: "Click, fill, type, press, select, check, scroll, go back, reload or wait",
		Long: "Actions: click, double_click, hover, fill, type, press, select, check, uncheck, scroll,\n" +
			"back, forward, reload, wait. Most take --ref from a snapshot.\n\n" +
			"  adf browser act a TAB fill --ref e4 --text me@example.com\n" +
			"  adf browser act a TAB press --keys Enter\n" +
			"  adf browser act a TAB wait --text \"Thank you\"",
		Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := svc()
			if err != nil {
				return err
			}
			req := act
			req.Action = args[2]
			res, err := b.Act(cmd.Context(), args[0], args[1], req)
			if err != nil {
				return err
			}
			printTab(cmd, res.Tab)
			for _, o := range res.Opened {
				fmt.Fprint(cmd.OutOrStdout(), "opened ")
				printTab(cmd, o)
			}
			if res.Snapshot != nil {
				fmt.Fprintln(cmd.OutOrStdout(), res.Snapshot.Text)
			}
			return nil
		},
	}
	actCmd.Flags().StringVar(&act.Ref, "ref", "", "element ref from a snapshot")
	actCmd.Flags().StringVar(&act.Text, "text", "", "text to fill or type, or to wait for")
	actCmd.Flags().StringVar(&act.Keys, "keys", "", "keys to press, such as Enter or Control+A")
	actCmd.Flags().StringSliceVar(&act.Values, "value", nil, "option to select (repeat for several)")
	actCmd.Flags().StringVar(&act.Selector, "selector", "", "CSS selector to wait for")
	actCmd.Flags().IntVar(&act.DY, "dy", 0, "pixels to scroll down (negative scrolls up)")
	actCmd.Flags().IntVar(&act.MS, "ms", 0, "milliseconds to wait")
	actCmd.Flags().BoolVar(&act.Snapshot, "snapshot", false, "print a snapshot after the action")

	var ex browser.ExtractRequest
	var fields []string
	extract := &cobra.Command{
		Use:   "extract NAME TAB",
		Short: "Print a page's text, markdown, html, links or fields",
		Long: "  adf browser extract a TAB --format markdown\n" +
			"  adf browser extract a TAB --selector .product --field title=h2 --field url=a@href",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			req, err := extractRequest(ex, fields)
			if err != nil {
				return err
			}
			b, err := svc()
			if err != nil {
				return err
			}
			res, err := b.Extract(cmd.Context(), args[0], args[1], *req)
			if err != nil {
				return err
			}
			var s string
			if json.Unmarshal(res.Data, &s) == nil {
				fmt.Fprintln(cmd.OutOrStdout(), s)
				return nil
			}
			return printJSON(cmd, res.Data)
		},
	}
	addExtractFlags(extract, &ex, &fields)

	eval := &cobra.Command{
		Use:   "eval NAME TAB EXPRESSION",
		Short: "Run JavaScript (statements and await allowed) in a tab and print the last value as JSON",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := svc()
			if err != nil {
				return err
			}
			v, err := b.Eval(cmd.Context(), args[0], args[1], args[2])
			if err != nil {
				return err
			}
			return printJSON(cmd, v)
		},
	}

	var shotOut string
	var fullPage bool
	shot := &cobra.Command{
		Use:   "screenshot NAME TAB",
		Short: "Save a PNG of a tab",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := svc()
			if err != nil {
				return err
			}
			img, err := b.Screenshot(cmd.Context(), args[0], args[1], browser.ScreenshotRequest{FullPage: fullPage})
			if err != nil {
				return err
			}
			path := shotOut
			if path == "" {
				path = args[0] + "-" + args[1] + ".png"
			}
			if err := os.WriteFile(path, img, 0o644); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s (%d bytes)\n", path, len(img))
			return nil
		},
	}
	shot.Flags().StringVarP(&shotOut, "output", "o", "", "file to write (default NAME-TAB.png)")
	shot.Flags().BoolVar(&fullPage, "full-page", false, "capture the whole page")

	var closeCtx bool
	closeCmd := &cobra.Command{
		Use:   "close NAME ID",
		Short: "Close a tab (or with --context, a context and its tabs)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := svc()
			if err != nil {
				return err
			}
			if closeCtx {
				return b.CloseContext(cmd.Context(), args[0], args[1])
			}
			return b.CloseTab(cmd.Context(), args[0], args[1])
		},
	}
	closeCmd.Flags().BoolVar(&closeCtx, "context", false, "ID is a context")

	var ctxProxy, ctxBypass string
	newCtx := &cobra.Command{
		Use:   "context NAME",
		Short: "Create an isolated context, optionally with a proxy, and print its ID",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := svc()
			if err != nil {
				return err
			}
			c, err := b.NewContext(cmd.Context(), args[0], browser.ContextRequest{Proxy: ctxProxy, Bypass: ctxBypass})
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), c.ID)
			return nil
		},
	}
	newCtx.Flags().StringVar(&ctxProxy, "proxy", "", "proxy URL, such as http://user:pass@host:port")
	newCtx.Flags().StringVar(&ctxBypass, "bypass", "", "hosts that skip the proxy")

	root.AddCommand(open, tabs, snapshot, navigate, actCmd, extract, eval, shot, closeCmd, newCtx,
		browserRunCommand(a, svc), browserCDPCommand(a))
	return root
}

func addExtractFlags(cmd *cobra.Command, ex *browser.ExtractRequest, fields *[]string) {
	cmd.Flags().StringVar(&ex.Format, "format", "", "text (default), markdown, html, links or fields")
	cmd.Flags().StringVar(&ex.Selector, "selector", "", "CSS selector of the part to extract, or of the repeated item for fields")
	cmd.Flags().StringArrayVar(fields, "field", nil, "NAME=SELECTOR[@attr] (repeat); implies --format fields")
	cmd.Flags().IntVar(&ex.MaxChars, "max-chars", 0, "cap on text length")
}

func extractRequest(ex browser.ExtractRequest, fields []string) (*browser.ExtractRequest, error) {
	if len(fields) > 0 {
		ex.Fields = map[string]string{}
		for _, f := range fields {
			k, v, ok := strings.Cut(f, "=")
			if !ok || k == "" {
				return nil, fmt.Errorf("--field %q: want NAME=SELECTOR", f)
			}
			ex.Fields[k] = v
		}
		if ex.Format == "" {
			ex.Format = browser.FormatFields
		}
	}
	return &ex, nil
}

func printJSON(cmd *cobra.Command, raw json.RawMessage) error {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		fmt.Fprintln(cmd.OutOrStdout(), string(raw))
		return nil
	}
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// readList reads a file with one entry per line, ignoring blanks and # comments.
func readList(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out, nil
}

func browserRunCommand(a *app, svc func() (service.Browser, error)) *cobra.Command {
	var desktops, proxies []string
	var urlsFile, proxiesFile, proxy, wait, waitFor, output string
	var conc, timeoutMS int
	var shared, snapshot bool
	var ex browser.ExtractRequest
	var fields []string
	cmd := &cobra.Command{
		Use:   "run [URL...]",
		Short: "Load many URLs in parallel tabs across desktops and extract from each",
		Long: "Each URL gets its own tab and, unless --shared, its own isolated context. Results are\n" +
			"JSON, in the order given.\n\n" +
			"  adf browser run -d a,b --urls-file urls.txt --selector .item --field title=h2 --field link=a@href\n" +
			"  adf browser run -d a --proxies-file proxies.txt -c 8 https://example.com/1 https://example.com/2",
		RunE: func(cmd *cobra.Command, args []string) error {
			urls := append([]string(nil), args...)
			if urlsFile != "" {
				more, err := readList(urlsFile)
				if err != nil {
					return err
				}
				urls = append(urls, more...)
			}
			if proxiesFile != "" {
				more, err := readList(proxiesFile)
				if err != nil {
					return err
				}
				proxies = append(proxies, more...)
			}
			if len(desktops) == 0 {
				return errors.New("name the desktops to use with -d, such as -d a,b")
			}
			req := browser.RunRequest{Desktops: desktops, URLs: urls, Concurrency: conc, Proxy: proxy, Proxies: proxies,
				Shared: shared, Wait: wait, WaitFor: waitFor, Snapshot: snapshot, TimeoutMS: timeoutMS}
			// Extract text unless the caller asked only for snapshots: a run that extracts nothing
			// (for example one given just --max-chars) would return empty results.
			if ex.Format != "" || ex.Selector != "" || ex.MaxChars > 0 || len(fields) > 0 || !snapshot {
				e, err := extractRequest(ex, fields)
				if err != nil {
					return err
				}
				req.Extract = e
			}
			b, err := svc()
			if err != nil {
				return err
			}
			res, err := b.Run(a.progress(cmd.Context(), cmd.ErrOrStderr()), req)
			if err != nil && len(res.Items) == 0 {
				return err
			}
			out, _ := json.MarshalIndent(res, "", "  ")
			if output != "" {
				if werr := os.WriteFile(output, out, 0o644); werr != nil {
					return werr
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "%d ok, %d failed; results in %s\n", res.OK, res.Failed, output)
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), string(out))
			}
			if err == nil && res.Failed > 0 {
				err = fmt.Errorf("%d of %d URLs failed", res.Failed, len(res.Items))
			}
			return err
		},
	}
	cmd.Flags().StringSliceVarP(&desktops, "desktop", "d", nil, "desktops to use (comma-separated or repeated)")
	cmd.Flags().StringVar(&urlsFile, "urls-file", "", "file with one URL per line")
	cmd.Flags().IntVarP(&conc, "concurrency", "c", 0, "tabs at once per desktop (default 4)")
	cmd.Flags().StringVar(&proxy, "proxy", "", "proxy for every URL")
	cmd.Flags().StringArrayVar(&proxies, "proxies", nil, "proxies to rotate through (repeat)")
	cmd.Flags().StringVar(&proxiesFile, "proxies-file", "", "file with one proxy URL per line")
	cmd.Flags().BoolVar(&shared, "shared", false, "use the default profile (shared cookies) instead of a context per URL")
	cmd.Flags().StringVar(&wait, "wait", "", "load (default), domcontentloaded or networkidle")
	cmd.Flags().StringVar(&waitFor, "wait-for", "", "CSS selector to wait for after loading")
	cmd.Flags().BoolVar(&snapshot, "snapshot", false, "include each page's snapshot")
	cmd.Flags().IntVar(&timeoutMS, "timeout-ms", 0, "per URL (default 45000)")
	cmd.Flags().StringVarP(&output, "output", "o", "", "write the JSON results to this file")
	addExtractFlags(cmd, &ex, &fields)
	return cmd
}

func browserCDPCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "cdp NAME",
		Short: "Print a DevTools endpoint for Playwright, Puppeteer or Playwright MCP",
		Long: "The endpoint reaches the Chromium in the desktop through the adf daemon. It carries the\n" +
			"daemon's token, so treat it as a secret.\n\n" +
			"  Playwright:      await chromium.connectOverCDP(URL)\n" +
			"  Puppeteer:       await puppeteer.connect({ browserURL: URL })\n" +
			"  Playwright MCP:  npx @playwright/mcp --cdp-endpoint URL",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := a.setup(); err != nil {
				return err
			}
			if a.client == nil {
				return errors.New("the DevTools endpoint is served by the adf daemon; unset ADF_DAEMON=off")
			}
			// Make sure Chromium is up before handing out the endpoint.
			if _, err := a.client.Tabs(a.progress(cmd.Context(), cmd.ErrOrStderr()), args[0]); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), a.client.CDPURL(args[0]))
			return nil
		},
	}
}
