package egress

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// How a desktop spreads its connections over several proxies.
const (
	// RotateSticky keeps each desktop (and route) on one proxy while it works, so a site sees
	// one address per session. It moves to the next only when that proxy fails.
	RotateSticky = "sticky"
	// RotateRoundRobin uses the next proxy for every connection.
	RotateRoundRobin = "round-robin"
)

// Values of Rules.CNAMECheck.
const (
	CNAMEOff     = "off"
	CNAMELocal   = "local"
	CNAMEDoHMode = "doh"
)

// Rules decide where one desktop's connections go. The zero value sends everything direct.
type Rules struct {
	// Proxies are upstream proxy URLs (http, https, socks5), tried in rotation with failover.
	// Empty means direct.
	Proxies []string `json:"proxies,omitempty"`
	Rotate  string   `json:"rotate,omitempty"` // RotateSticky (default) or RotateRoundRobin
	// Routes are named alternatives to Proxies: a browser context with a proxy of its own,
	// or a login an app gives the desktop's local proxy. An empty list, or "direct", means
	// direct.
	Routes map[string][]string `json:"routes,omitempty"`
	// Allow, when not empty, lists the only destinations allowed; Deny lists destinations
	// refused. Each entry is a host name, which also covers its subdomains ("example.com",
	// "*.example.com"), an IP address, or a CIDR range. Ranges match IP destinations, and
	// the addresses a name resolves to when the connection goes direct.
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
	// BlockPrivate refuses direct connections to private networks (10/8, 172.16/12,
	// 192.168/16, 100.64/10, fc00::/7). Loopback and link-local addresses, which are the
	// host's own and its cloud metadata, are always refused direct.
	BlockPrivate bool `json:"block_private,omitempty"`
	// BlockTrackers refuses the hosts on adf's built-in list of ad, tracking and audience
	// measurement hosts (trackers.txt). Heavy news and video pages load a fraction of the
	// scripts, so they are faster and far less likely to exhaust a desktop's memory.
	BlockTrackers bool `json:"block_trackers,omitempty"`
	// CNAMECheck, with BlockTrackers, also follows the CNAME chain of names requested THROUGH
	// an upstream proxy (direct connections are always checked). "" or "off" (default) does
	// not, because adf does not resolve names there and doing so would tell a resolver the
	// names. "local" asks this computer's resolver, which therefore sees every host name.
	// "doh" asks a DNS-over-HTTPS server (CNAMEDoH) through the same upstream proxy the
	// connection will use, so the local resolver never sees the name.
	CNAMECheck string `json:"cname_check,omitempty"`
	// CNAMEDoH is the DoH endpoint (an https URL speaking the JSON API, application/dns-json)
	// that CNAMECheck "doh" asks. Empty uses $ADF_CNAME_DOH_URL, else DefaultDoHURL.
	CNAMEDoH string `json:"cname_doh,omitempty"`
	// BlockIPLiterals refuses connections to a bare IP address (v4 or v6) as destination,
	// unless an Allow entry (an IP or CIDR range) matches it. For locked-down tasks.
	BlockIPLiterals bool `json:"block_ip_literals,omitempty"`
	// Strict lets nothing leave the desktop except through adf: the runtime limits the
	// desktop's own network to its loopback, where the local proxy listens.
	Strict bool `json:"strict,omitempty"`
}

// ErrBadRules reports rules adf cannot apply.
var ErrBadRules = errors.New("bad egress rules")

// Normalize checks r and returns it in canonical form: proxy URLs parsed, rotation
// defaulted, patterns lower-cased, routes sorted.
func (r Rules) Normalize() (Rules, error) {
	out := r
	var err error
	if out.Proxies, err = normProxies(r.Proxies); err != nil {
		return Rules{}, err
	}
	switch strings.ToLower(strings.TrimSpace(r.Rotate)) {
	case "", RotateSticky:
		out.Rotate = RotateSticky
	case RotateRoundRobin, "roundrobin", "rr":
		out.Rotate = RotateRoundRobin
	default:
		return Rules{}, fmt.Errorf("%w: rotate %q (want %s or %s)", ErrBadRules, r.Rotate, RotateSticky, RotateRoundRobin)
	}
	if len(r.Routes) > 0 {
		out.Routes = map[string][]string{}
		for name, ps := range r.Routes {
			name = strings.TrimSpace(name)
			if name == "" || strings.ContainsAny(name, ":@/ ") {
				return Rules{}, fmt.Errorf("%w: route name %q", ErrBadRules, name)
			}
			if out.Routes[name], err = normProxies(ps); err != nil {
				return Rules{}, err
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(r.CNAMECheck)) {
	case "", CNAMEOff:
		out.CNAMECheck = ""
	case CNAMELocal:
		out.CNAMECheck = CNAMELocal
	case CNAMEDoHMode:
		out.CNAMECheck = CNAMEDoHMode
	default:
		return Rules{}, fmt.Errorf("%w: cname_check %q (want off, %s or %s)", ErrBadRules, r.CNAMECheck, CNAMELocal, CNAMEDoHMode)
	}
	if out.CNAMECheck != "" && !r.BlockTrackers {
		return Rules{}, fmt.Errorf("%w: cname_check needs block_trackers", ErrBadRules)
	}
	out.CNAMEDoH = strings.TrimSpace(r.CNAMEDoH)
	if out.CNAMEDoH != "" {
		if out.CNAMECheck != CNAMEDoHMode {
			return Rules{}, fmt.Errorf("%w: cname_doh only applies with cname_check=%s", ErrBadRules, CNAMEDoHMode)
		}
		u, err := url.Parse(out.CNAMEDoH)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
			return Rules{}, fmt.Errorf("%w: cname_doh must be an https URL without a login", ErrBadRules)
		}
	}
	if out.Allow, err = normPatterns(r.Allow); err != nil {
		return Rules{}, err
	}
	if out.Deny, err = normPatterns(r.Deny); err != nil {
		return Rules{}, err
	}
	return out, nil
}

func normProxies(in []string) ([]string, error) {
	var out []string
	for _, p := range in {
		u, err := ParseUpstream(p)
		if err != nil {
			return nil, err
		}
		if u.IsDirect() {
			continue
		}
		out = append(out, u.URL())
	}
	return out, nil
}

func normPatterns(in []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, p := range in {
		p = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(p), "."))
		p = strings.TrimPrefix(p, "*.")
		if p == "" {
			continue
		}
		if strings.Contains(p, "/") {
			pf, err := netip.ParsePrefix(p)
			if err != nil {
				return nil, fmt.Errorf("%w: range %q: %v", ErrBadRules, p, err)
			}
			p = pf.Masked().String()
		} else if strings.ContainsAny(p, " :*@") && net.ParseIP(p) == nil {
			return nil, fmt.Errorf("%w: pattern %q (want a host name, an IP or a CIDR range)", ErrBadRules, p)
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Summary is a short description of r for listings, with no passwords in it.
func (r Rules) Summary() string {
	var parts []string
	switch len(r.Proxies) {
	case 0:
		parts = append(parts, "direct")
	case 1:
		parts = append(parts, "via "+Redact(r.Proxies[0]))
	default:
		parts = append(parts, fmt.Sprintf("via %d proxies (%s)", len(r.Proxies), r.Rotate))
	}
	if len(r.Routes) > 0 {
		parts = append(parts, fmt.Sprintf("%d routes", len(r.Routes)))
	}
	if len(r.Allow) > 0 {
		parts = append(parts, fmt.Sprintf("allow %d", len(r.Allow)))
	}
	if len(r.Deny) > 0 {
		parts = append(parts, fmt.Sprintf("deny %d", len(r.Deny)))
	}
	if r.BlockTrackers {
		parts = append(parts, "blocks ads and trackers")
	}
	if r.CNAMECheck != "" {
		parts = append(parts, "cname check "+r.CNAMECheck)
	}
	if r.BlockIPLiterals {
		parts = append(parts, "blocks bare IP addresses")
	}
	if r.Strict {
		parts = append(parts, "strict")
	}
	return strings.Join(parts, ", ")
}

// Redacted returns a copy of r with proxy passwords hidden, for showing to clients.
func (r Rules) Redacted() Rules {
	out := r
	out.Proxies = redactAll(r.Proxies)
	if r.Routes != nil {
		out.Routes = map[string][]string{}
		for k, v := range r.Routes {
			out.Routes[k] = redactAll(v)
		}
	}
	return out
}

func redactAll(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	for i, p := range in {
		out[i] = Redact(p)
	}
	return out
}

// matcher tests destinations against a list of patterns.
type matcher struct {
	names    []string
	prefixes []netip.Prefix
}

func newMatcher(patterns []string) matcher {
	var m matcher
	for _, p := range patterns {
		if pf, err := netip.ParsePrefix(p); err == nil {
			m.prefixes = append(m.prefixes, pf)
			continue
		}
		if a, err := netip.ParseAddr(p); err == nil {
			m.prefixes = append(m.prefixes, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
			continue
		}
		m.names = append(m.names, p)
	}
	return m
}

func (m matcher) empty() bool { return len(m.names) == 0 && len(m.prefixes) == 0 }

// host reports whether a host name or IP literal matches.
func (m matcher) host(h string) bool {
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	if a, err := netip.ParseAddr(h); err == nil {
		return m.addr(a)
	}
	for _, n := range m.names {
		if h == n || strings.HasSuffix(h, "."+n) {
			return true
		}
	}
	return false
}

func (m matcher) addr(a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range m.prefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

var privateRanges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fc00::/7"),
}

// directRefusal says why a direct connection to a may not be made, or returns "".
func directRefusal(a netip.Addr, blockPrivate bool) string {
	a = a.Unmap()
	switch {
	case a.IsLoopback():
		return "loopback addresses are the host's own"
	case a.IsLinkLocalUnicast(), a.IsLinkLocalMulticast():
		return "link-local addresses (such as cloud metadata) are off limits"
	case a.IsUnspecified(), a.IsMulticast(), a.IsInterfaceLocalMulticast():
		return "not a destination address"
	case a.Is4() && a.As4()[0] == 0:
		return "not a destination address"
	}
	if blockPrivate {
		for _, p := range privateRanges {
			if p.Contains(a) {
				return "private networks are blocked for this desktop"
			}
		}
	}
	return ""
}

// hiddenPassword is how Redact shows a password.
const hiddenPassword = "****"

// KeepSecrets fills passwords shown as "****" (as in Redacted rules) from old, matching on
// scheme, user and host, so rules read back from a status can be changed and sent again.
// A hidden password with no match is an error rather than a wrong login.
func (r Rules) KeepSecrets(old Rules) (Rules, error) {
	known := map[string]string{}
	add := func(list []string) {
		for _, s := range list {
			if u, err := ParseUpstream(s); err == nil && u.HasAuth {
				known[u.Scheme+"://"+u.User+"@"+u.Host] = u.Password
			}
		}
	}
	add(old.Proxies)
	for _, ps := range old.Routes {
		add(ps)
	}
	fill := func(list []string) ([]string, error) {
		out := make([]string, len(list))
		for i, s := range list {
			out[i] = s
			u, err := ParseUpstream(s)
			if err != nil || !u.HasAuth || u.Password != hiddenPassword {
				continue
			}
			pw, ok := known[u.Scheme+"://"+u.User+"@"+u.Host]
			if !ok {
				return nil, fmt.Errorf("%w: %s hides a password adf does not have; give it in full", ErrBadRules, u)
			}
			u.Password = pw
			out[i] = u.URL()
		}
		return out, nil
	}
	out := r
	var err error
	if out.Proxies, err = fill(r.Proxies); err != nil {
		return Rules{}, err
	}
	if r.Routes != nil {
		out.Routes = map[string][]string{}
		for name, ps := range r.Routes {
			if out.Routes[name], err = fill(ps); err != nil {
				return Rules{}, err
			}
		}
	}
	return out, nil
}

// numericHost recognises the legacy inet_aton spellings of an IPv4 address that
// netip.ParseAddr rejects: one to four dotted parts (an optional trailing dot), each decimal,
// octal (leading 0) or hex (0x), the last part filling the remaining bytes, such as
// 0x7f000001, 2130706433, 017700000001, 127.1 and 0177.0.0.1. As in the WHATWG URL IPv4
// parser, a host whose last part is a number is numeric whether or not it is valid; then the
// address is the zero value (an invalid spelling still never names a host). Names such as
// 1password.com, 0x.example.com, 123abc.net and 1e3.example are not numeric. Plain
// dotted quads and IPv6 are for netip.ParseAddr and report false here.
func numericHost(h string) (netip.Addr, bool) {
	if _, err := netip.ParseAddr(h); err == nil {
		return netip.Addr{}, false
	}
	parts := strings.Split(h, ".")
	if len(parts) > 1 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if !isNumberSyntax(parts[len(parts)-1]) {
		return netip.Addr{}, false
	}
	if len(parts) > 4 {
		return netip.Addr{}, true
	}
	var vals []uint64
	for _, p := range parts {
		v, ok := numberPart(p)
		if !ok {
			return netip.Addr{}, true
		}
		vals = append(vals, v)
	}
	last := vals[len(vals)-1]
	for _, v := range vals[:len(vals)-1] {
		if v > 255 {
			return netip.Addr{}, true
		}
	}
	if last >= uint64(1)<<(8*uint(5-len(vals))) {
		return netip.Addr{}, true
	}
	n := last
	for i, v := range vals[:len(vals)-1] {
		n += v << (8 * uint(3-i))
	}
	return netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}), true
}

// isNumberSyntax reports whether p looks like a number: digits, or 0x and hex digits.
func isNumberSyntax(p string) bool {
	if p == "" {
		return false
	}
	if len(p) >= 2 && p[0] == '0' && (p[1] == 'x' || p[1] == 'X') {
		for _, c := range p[2:] {
			if !isHex(c) {
				return false
			}
		}
		return true
	}
	for _, c := range p {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func isHex(c rune) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// numberPart parses one part as decimal, octal (leading 0) or hex (0x); ok is false for
// anything else, including a value too large for 64 bits.
func numberPart(p string) (uint64, bool) {
	if !isNumberSyntax(p) {
		return 0, false
	}
	base, digits := 10, p
	switch {
	case len(p) >= 2 && p[0] == '0' && (p[1] == 'x' || p[1] == 'X'):
		base, digits = 16, p[2:]
	case len(p) >= 2 && p[0] == '0':
		base, digits = 8, p[1:]
	}
	if digits == "" {
		return 0, true
	}
	v, err := strconv.ParseUint(digits, base, 64)
	return v, err == nil
}
