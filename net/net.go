// Package net describes the network access a machine is allowed.
// Access is deny-by-default: nothing is permitted until allow rules
// say so, a deny rule always wins over an allow rule, and what no rule
// matches is denied, unless the machine's Config has a Permit function,
// which then decides (Destination says what about).
//
// The rules are enforced where the guest's traffic leaves the machine:
// on the names its resolver asks for and on the addresses and ports
// its TCP connections and UDP flows go to. They do not look inside a
// connection, so they cannot tell the HTTP requests or TLS server
// names within it apart: a rule for a name permits the addresses that
// name resolved to, whatever is then said to them.
package net

import (
	"net/netip"
	"slices"

	"github.com/goccy/go-linux/internal/netrule"
)

// AllowPolicy is an immutable allow rule: it permits one host pattern,
// optionally narrowed to ports. To permit several hosts, list several
// rules. Every chained method returns a new AllowPolicy.
//
// A host pattern is a name, matched without regard to case or a
// trailing dot, or an address:
//
//   - "example.com"     that host
//   - "*.example.com"   any subdomain at any depth, but not the apex
//   - "example.*"       a single trailing label ("example.org")
//   - "203.0.113.7"     that address
//   - "203.0.113.0/24"  the addresses of that prefix
//   - "*"               anything (AllowAll)
//
// A name rule lets the guest resolve the name and reach the addresses
// it resolved to. Only an address rule (or AllowAll) lets the guest
// reach an address it did not get from an allowed name.
type AllowPolicy struct {
	host           string
	ports          []int
	allowPrivateIP bool
}

// DenyPolicy is an immutable deny rule: it blocks one host pattern
// (the syntax of AllowPolicy), optionally narrowed to ports. What a
// DenyPolicy matches is refused whatever the allow rules say.
type DenyPolicy struct {
	host  string
	ports []int
}

// Allow returns an allow rule for one host pattern.
func Allow(host string) *AllowPolicy { return &AllowPolicy{host: host} }

// AllowAll returns an allow rule that matches every name and address.
// Private addresses still need AllowPrivateIP.
func AllowAll() *AllowPolicy { return &AllowPolicy{host: "*"} }

// Deny returns a deny rule for one host pattern.
func Deny(host string) *DenyPolicy { return &DenyPolicy{host: host} }

// Port restricts the rule to the given ports (default: any port).
func (a *AllowPolicy) Port(ports ...int) *AllowPolicy {
	c := *a
	c.ports = append(slices.Clone(a.ports), ports...)
	return &c
}

// AllowPrivateIP lets the rule reach loopback, link-local, private and
// other addresses that are not globally routable, which are refused by
// default so that a name cannot lead the guest into the host's own
// networks.
func (a *AllowPolicy) AllowPrivateIP() *AllowPolicy {
	c := *a
	c.ports = slices.Clone(a.ports)
	c.allowPrivateIP = true
	return &c
}

// Port restricts the deny to the given ports (default: any port). A
// deny narrowed to ports does not stop the guest from resolving the
// name.
func (d *DenyPolicy) Port(ports ...int) *DenyPolicy {
	c := *d
	c.ports = append(slices.Clone(d.ports), ports...)
	return &c
}

// Destination is what the guest tries to reach: what a Permit function
// is asked about, and what a Connect function connects to.
type Destination struct {
	// Network is "tcp" or "udp"; empty when the guest resolves a name.
	Network string
	// Names are the names the guest resolved to Addr (none when it
	// reaches an address it did not get from a name), or, when it
	// resolves a name, that name alone.
	Names []string
	// Addr and Port are where the guest connects; both zero when it
	// resolves a name.
	Addr netip.Addr
	Port uint16
}

// IsPrivate reports whether an address needs AllowPrivateIP: only
// globally routable unicast addresses do not.
func IsPrivate(ip netip.Addr) bool { return netrule.IsPrivate(ip) }

func init() {
	netrule.RuleOf = func(policy any) (netrule.Rule, bool) {
		switch p := policy.(type) {
		case *AllowPolicy:
			if p != nil {
				return netrule.Rule{Host: p.host, Ports: slices.Clone(p.ports), AllowPrivateIP: p.allowPrivateIP}, true
			}
		case *DenyPolicy:
			if p != nil {
				return netrule.Rule{Host: p.host, Ports: slices.Clone(p.ports)}, true
			}
		}
		return netrule.Rule{}, false
	}
}
