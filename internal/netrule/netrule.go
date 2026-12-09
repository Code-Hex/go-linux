// Package netrule decides what a machine's network rules permit: the
// rules package net builds, compiled.
package netrule

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// Rule is an allow or deny rule as package net builds one.
type Rule struct {
	Host           string
	Ports          []int
	AllowPrivateIP bool
}

// RuleOf is set by package net when it is initialized: the Rule of an
// *net.AllowPolicy or *net.DenyPolicy, given as any (this package
// cannot name package net's types: net imports it), and whether the
// policy is one of those and not nil.
var RuleOf func(policy any) (Rule, bool)

// pattern is a parsed host pattern: anything, a prefix of addresses,
// or a name pattern.
type pattern struct {
	any    bool
	prefix netip.Prefix // valid for an address pattern
	// A name pattern: suffix for "*.example.com" (".example.com"),
	// stem for "example.*" ("example."), else name.
	name, suffix, stem string
}

func parsePattern(host string) (pattern, error) {
	h := normalize(host)
	switch h {
	case "":
		return pattern{}, fmt.Errorf("net: empty host pattern")
	case "*":
		return pattern{any: true}, nil
	}
	if prefix, err := netip.ParsePrefix(h); err == nil {
		return pattern{prefix: prefix.Masked()}, nil
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return pattern{prefix: netip.PrefixFrom(addr, addr.BitLen())}, nil
	}
	p := pattern{name: h}
	if rest, ok := strings.CutPrefix(h, "*."); ok {
		p = pattern{suffix: "." + rest}
		h = rest
	} else if rest, ok := strings.CutSuffix(h, ".*"); ok {
		p = pattern{stem: rest + "."}
		h = rest
	}
	if h == "" || strings.ContainsAny(h, "*/ ") {
		return pattern{}, fmt.Errorf("net: host pattern %q: a wildcard is a whole first or last label", host)
	}
	return p, nil
}

func normalize(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

// matchesName reports whether the pattern matches a normalized name.
func (p pattern) matchesName(name string) bool {
	switch {
	case p.any:
		return true
	case p.suffix != "":
		return strings.HasSuffix(name, p.suffix) && len(name) > len(p.suffix)
	case p.stem != "":
		rest, ok := strings.CutPrefix(name, p.stem)
		return ok && rest != "" && !strings.Contains(rest, ".")
	}
	return p.name != "" && p.name == name
}

func (p pattern) matchesAddr(addr netip.Addr) bool {
	return p.any || (p.prefix.IsValid() && p.prefix.Contains(addr))
}

// matches reports whether the pattern matches an address the guest
// goes to, or one of the names the guest resolved to it.
func (p pattern) matches(names []string, addr netip.Addr) bool {
	return p.matchesAddr(addr) || slices.ContainsFunc(names, p.matchesName)
}

type rule struct {
	pattern        pattern
	ports          []int
	allowPrivateIP bool
}

func (r rule) matchesPort(port uint16) bool {
	return len(r.ports) == 0 || slices.Contains(r.ports, int(port))
}

func compileRule(host string, ports []int) (rule, error) {
	p, err := parsePattern(host)
	if err != nil {
		return rule{}, err
	}
	for _, port := range ports {
		if port < 1 || port > 65535 {
			return rule{}, fmt.Errorf("net: rule for %q: port %d is not a port", host, port)
		}
	}
	return rule{pattern: p, ports: slices.Clone(ports)}, nil
}

// Access is a compiled set of rules: the decisions it makes.
type Access struct {
	allow, deny []rule
}

// Verdict is what the rules say about a destination.
type Verdict uint8

const (
	// Unmatched: no rule decides. The destination is denied, unless the
	// machine's Permit function allows it. An address that an allow
	// rule matches but that needs AllowPrivateIP is unmatched too.
	Unmatched Verdict = iota
	// Allowed by an allow rule, and no deny rule matches.
	Allowed
	// Denied by a deny rule, whatever else says.
	Denied
)

// Compile builds the Access of the given rules. A rule with a pattern
// or port that cannot be one is an error.
func Compile(allow, deny []Rule) (*Access, error) {
	a := &Access{}
	for _, p := range allow {
		r, err := compileRule(p.Host, p.Ports)
		if err != nil {
			return nil, err
		}
		r.allowPrivateIP = p.AllowPrivateIP
		a.allow = append(a.allow, r)
	}
	for _, p := range deny {
		r, err := compileRule(p.Host, p.Ports)
		if err != nil {
			return nil, err
		}
		a.deny = append(a.deny, r)
	}
	return a, nil
}

// CompilePolicies compiles rules of package net (*net.AllowPolicy and
// *net.DenyPolicy values, through RuleOf).
func CompilePolicies[A, D any](allow []A, deny []D) (*Access, error) {
	var allowRules, denyRules []Rule
	for _, p := range allow {
		r, ok := RuleOf(p)
		if !ok {
			return nil, fmt.Errorf("net: nil allow rule")
		}
		allowRules = append(allowRules, r)
	}
	for _, p := range deny {
		r, ok := RuleOf(p)
		if !ok {
			return nil, fmt.Errorf("net: nil deny rule")
		}
		denyRules = append(denyRules, r)
	}
	return Compile(allowRules, denyRules)
}

// DeniesAll reports whether nothing is permitted: there is no allow
// rule.
func (a *Access) DeniesAll() bool { return len(a.allow) == 0 }

// AllowsName reports whether the rules let the guest resolve name.
func (a *Access) AllowsName(name string) bool { return a.NameVerdict(name) == Allowed }

// NameVerdict says whether the guest may resolve name: denied when a
// deny rule for every port matches it, allowed when an allow rule does.
func (a *Access) NameVerdict(name string) Verdict {
	name = normalize(name)
	for _, r := range a.deny {
		if len(r.ports) == 0 && r.pattern.matchesName(name) {
			return Denied
		}
	}
	if slices.ContainsFunc(a.allow, func(r rule) bool { return r.pattern.matchesName(name) }) {
		return Allowed
	}
	return Unmatched
}

// AllowsAddr reports whether the rules let the guest reach addr.
func (a *Access) AllowsAddr(names []string, addr netip.AddrPort) bool {
	return a.AddrVerdict(names, addr) == Allowed
}

// AddrVerdict says whether the guest may reach addr, an address its
// resolver was given for names (none for an address it did not get
// from a name).
func (a *Access) AddrVerdict(names []string, addr netip.AddrPort) Verdict {
	ip := addr.Addr().Unmap()
	normalized := make([]string, len(names))
	for i, name := range names {
		normalized[i] = normalize(name)
	}
	names = normalized
	for _, r := range a.deny {
		if r.matchesPort(addr.Port()) && r.pattern.matches(names, ip) {
			return Denied
		}
	}
	private := IsPrivate(ip)
	if slices.ContainsFunc(a.allow, func(r rule) bool {
		return r.matchesPort(addr.Port()) && r.pattern.matches(names, ip) && (!private || r.allowPrivateIP)
	}) {
		return Allowed
	}
	return Unmatched
}

// internalPrefixes are ranges that lead to internal networks and that
// netip.Addr's IsGlobalUnicast and IsPrivate do not exclude.
var internalPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),     // "this host"
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT, internal in many clouds
	netip.MustParsePrefix("192.0.0.0/24"),  // IETF protocol assignments
}

// IsPrivate reports whether an address needs AllowPrivateIP: only
// globally routable unicast addresses do not.
func IsPrivate(ip netip.Addr) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return true
	}
	for _, p := range internalPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
