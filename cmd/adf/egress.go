package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/mcpserver"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
)

// egressFlags are the flags that describe a desktop's egress rules, shared by
// 'adf egress set' and 'adf create'.
type egressFlags struct {
	proxies       []string
	proxiesFile   string
	rotate        string
	allow, deny   []string
	routes        []string
	strict        bool
	blockPrivate  bool
	blockTrackers bool
	cnameCheck    string
	cnameDoH      string
	blockIPLits   bool
}

func (f *egressFlags) register(fs *pflag.FlagSet) {
	fs.StringArrayVar(&f.proxies, "proxy", nil, "upstream proxy URL, such as http://user:pass@host:port or socks5://host:1080 (repeat to rotate)")
	fs.StringVar(&f.proxiesFile, "proxies-file", "", "read proxy URLs from a file, one per line (- for stdin); keeps passwords out of your shell history")
	fs.StringVar(&f.rotate, "rotate", "", "with several proxies: sticky (default) or round-robin")
	fs.StringArrayVar(&f.allow, "allow", nil, "allow only these destinations: host (subdomains included), IP or CIDR (repeatable)")
	fs.StringArrayVar(&f.deny, "deny", nil, "refuse these destinations: host (subdomains included), IP or CIDR (repeatable)")
	fs.StringArrayVar(&f.routes, "route", nil, "named route NAME=PROXY[,PROXY...]; an app picks it by using NAME as its proxy user name (repeatable)")
	fs.BoolVar(&f.strict, "strict", false, "let nothing leave the desktop except through adf (may restart it once)")
	fs.BoolVar(&f.blockPrivate, "block-private", false, "refuse direct connections to private networks")
	fs.BoolVar(&f.blockTrackers, "block-trackers", false, "refuse known ad, tracking and audience-measurement hosts (pages load faster and use far less memory)")
	fs.StringVar(&f.cnameCheck, "cname-check", "", "with --block-trackers, also check CNAME aliases of names reached through an upstream proxy: local (asks your computer's DNS, which then sees the names) or doh (asks a DNS-over-HTTPS server through the proxy; the local DNS never sees them)")
	fs.StringVar(&f.cnameDoH, "cname-doh", "", "DoH JSON endpoint for --cname-check=doh (default $ADF_CNAME_DOH_URL, else "+egress.DefaultDoHURL+")")
	fs.BoolVar(&f.blockIPLits, "block-ip-literals", false, "refuse connections to bare IP addresses unless --allow matches them (for locked-down tasks)")
}

// given reports whether any egress flag was set.
func (f *egressFlags) given(fs *pflag.FlagSet) bool {
	for _, n := range []string{"proxy", "proxies-file", "rotate", "allow", "deny", "route", "strict", "block-private", "block-trackers", "cname-check", "cname-doh", "block-ip-literals"} {
		if fs.Changed(n) {
			return true
		}
	}
	return false
}

func (f *egressFlags) rules(stdin io.Reader) (egress.Rules, error) {
	r := egress.Rules{Proxies: append([]string(nil), f.proxies...), Rotate: f.rotate, Allow: f.allow, Deny: f.deny,
		Strict: f.strict, BlockPrivate: f.blockPrivate, BlockTrackers: f.blockTrackers,
		CNAMECheck: f.cnameCheck, CNAMEDoH: f.cnameDoH, BlockIPLiterals: f.blockIPLits}
	if f.proxiesFile != "" {
		var in io.Reader = stdin
		if f.proxiesFile != "-" {
			file, err := os.Open(f.proxiesFile)
			if err != nil {
				return egress.Rules{}, err
			}
			defer file.Close()
			in = file
		}
		sc := bufio.NewScanner(in)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line != "" && !strings.HasPrefix(line, "#") {
				r.Proxies = append(r.Proxies, line)
			}
		}
		if err := sc.Err(); err != nil {
			return egress.Rules{}, err
		}
	}
	for _, rt := range f.routes {
		name, list, ok := strings.Cut(rt, "=")
		if !ok || strings.TrimSpace(name) == "" {
			return egress.Rules{}, fmt.Errorf("--route %q: want NAME=PROXY[,PROXY...]", egress.Redact(rt))
		}
		if r.Routes == nil {
			r.Routes = map[string][]string{}
		}
		for _, p := range strings.Split(list, ",") {
			if p = strings.TrimSpace(p); p != "" {
				r.Routes[strings.TrimSpace(name)] = append(r.Routes[strings.TrimSpace(name)], p)
			}
		}
		if _, ok := r.Routes[strings.TrimSpace(name)]; !ok {
			r.Routes[strings.TrimSpace(name)] = nil // a direct route
		}
	}
	return r, nil
}

func egressCommand(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:   "egress",
		Short: "Route a desktop's outbound connections: proxies, rotation, allow and deny lists, strict mode",
		Long: "adf runs a local proxy (HTTP and SOCKS5 on 127.0.0.1:3128) inside each desktop that has egress\n" +
			"rules; its browser and the commands adf runs use it. Every connection is decided on the host and\n" +
			"goes out through the desktop's upstream proxies, or directly, so proxy logins never enter the\n" +
			"desktop. Strict mode closes every other way out.\n\n" +
			"  adf egress set a --proxy http://user:pass@proxy.example:8080\n" +
			"  adf egress set a --proxies-file proxies.txt --rotate round-robin --strict\n" +
			"  adf egress set a --allow example.com --allow 203.0.113.0/24\n" +
			"  adf egress strict a off\n" +
			"  adf egress flows a",
	}
	svc := func() (service.Egress, error) {
		if err := a.setup(); err != nil {
			return nil, err
		}
		e := a.egress()
		if e == nil {
			return nil, errors.New("egress needs the guest agent; unset ADF_AGENT=off")
		}
		return e, nil
	}
	var asJSON bool
	printStatus := func(cmd *cobra.Command, st service.EgressStatus) error {
		if asJSON {
			return writeJSONOut(cmd, st)
		}
		fmt.Fprintln(cmd.OutOrStdout(), strings.Join(statusText(st), "\n"))
		return nil
	}

	var f egressFlags
	set := &cobra.Command{
		Use:   "set NAME",
		Short: "Replace a desktop's egress rules",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := f.rules(cmd.InOrStdin())
			if err != nil {
				return err
			}
			e, err := svc()
			if err != nil {
				return err
			}
			st, err := e.SetEgress(a.progress(cmd.Context(), cmd.ErrOrStderr()), args[0], r)
			if err != nil {
				return err
			}
			return printStatus(cmd, st)
		},
	}
	f.register(set.Flags())

	show := &cobra.Command{
		Use:   "show NAME",
		Short: "Show a desktop's egress rules (passwords hidden) and counters",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := svc()
			if err != nil {
				return err
			}
			st, err := e.EgressStatus(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return printStatus(cmd, st)
		},
	}

	strict := &cobra.Command{
		Use:   "strict NAME on|off",
		Short: "Turn strict mode on or off, keeping the other rules",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var on bool
			switch strings.ToLower(args[1]) {
			case "on", "true", "1":
				on = true
			case "off", "false", "0":
			default:
				return fmt.Errorf("want on or off, not %q", args[1])
			}
			e, err := svc()
			if err != nil {
				return err
			}
			st, err := e.EgressStatus(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			r := st.Rules // passwords show as ****, which SetEgress keeps
			r.Strict = on
			st, err = e.SetEgress(a.progress(cmd.Context(), cmd.ErrOrStderr()), args[0], r)
			if err != nil {
				return err
			}
			return printStatus(cmd, st)
		},
	}

	clear := &cobra.Command{
		Use:   "clear NAME",
		Short: "Remove a desktop's egress rules, so it goes direct again",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := svc()
			if err != nil {
				return err
			}
			if err := e.ClearEgress(a.progress(cmd.Context(), cmd.ErrOrStderr()), args[0]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s goes direct again\n", args[0])
			return nil
		},
	}

	var limit int
	flows := &cobra.Command{
		Use:   "flows NAME",
		Short: "List a desktop's recent connections through adf, newest first",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := svc()
			if err != nil {
				return err
			}
			fl, err := e.EgressFlows(cmd.Context(), args[0], limit)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSONOut(cmd, fl)
			}
			if len(fl) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "no connections through adf yet")
			}
			for _, x := range fl {
				fmt.Fprintln(cmd.OutOrStdout(), mcpserver.FlowLine(x))
			}
			return nil
		},
	}
	flows.Flags().IntVarP(&limit, "limit", "n", 30, "how many connections to list (0 for all kept)")

	for _, c := range []*cobra.Command{set, show, strict, flows} {
		c.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	}
	root.AddCommand(set, show, strict, clear, flows)
	return root
}

func statusText(st service.EgressStatus) []string {
	lines := []string{st.Desktop + ": " + st.Summary}
	if st.Enabled {
		for _, p := range st.Rules.Proxies {
			lines = append(lines, "  proxy "+p)
		}
		for name, ps := range st.Rules.Routes {
			if len(ps) == 0 {
				ps = []string{"direct"}
			}
			lines = append(lines, fmt.Sprintf("  route %s: %s", name, strings.Join(ps, ", ")))
		}
		if len(st.Rules.Allow) > 0 {
			lines = append(lines, "  allow "+strings.Join(st.Rules.Allow, ", "))
		}
		if len(st.Rules.Deny) > 0 {
			lines = append(lines, "  deny "+strings.Join(st.Rules.Deny, ", "))
		}
		if st.Proxy != "" {
			lines = append(lines, "  apps in the desktop use http://"+st.Proxy+" (or socks5h://"+st.Proxy+")")
		}
	}
	t := st.Totals
	lines = append(lines, fmt.Sprintf("  %d connections, %d open, %d refused, %d failed", t.Flows, t.Open, t.Denied, t.Failed))
	for p, until := range st.DownTill {
		lines = append(lines, fmt.Sprintf("  %s failed lately; tried last until %s", p, until.Local().Format("15:04:05")))
	}
	if st.Note != "" {
		lines = append(lines, "  note: "+st.Note)
	}
	return lines
}

func writeJSONOut(cmd *cobra.Command, v any) error {
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
