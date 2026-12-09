// Package egress is where a machine's traffic leaves it: the network
// stack's Backend, which resolves names and makes connections on the
// host, each only as the machine's network rules permit.
package egress

import (
	"context"
	"errors"
	stdnet "net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/goccy/go-linux/internal/netrule"
	"github.com/goccy/go-linux/internal/netstack"
	"github.com/goccy/go-linux/net"
)

const (
	dialTimeout = 30 * time.Second
	// maxResolved bounds the addresses whose names are remembered; the
	// address resolved longest ago is forgotten first, and the guest
	// has to resolve its name again to reach it.
	maxResolved = 4096
	// maxNamesPerAddr bounds the names remembered for one address.
	maxNamesPerAddr = 16
)

// Backend carries a machine's traffic within its rules.
//
// A rule for a name permits addresses, not names: the guest is given
// the addresses the host resolved for a name it may ask for, and its
// connections go to exactly those addresses, so a name cannot resolve
// one way when it is judged and another way when it is used.
type Backend struct {
	access  *netrule.Access
	lookup  Lookup
	permit  Permit
	connect Connect

	mu sync.Mutex
	// resolved holds, for each address the guest's resolver was given,
	// the names it was given for; order lists them oldest first.
	resolved map[netip.Addr][]string
	order    []netip.Addr
}

// Lookup resolves a name to IPv4 addresses on the host.
type Lookup func(ctx context.Context, name string) ([]netip.Addr, error)

// Dial connects on the host: network is "tcp4" or "udp4".
type Dial func(ctx context.Context, network string, addr netip.AddrPort) (stdnet.Conn, error)

// Permit decides about a destination no rule decides (netrule.Unmatched).
type Permit func(ctx context.Context, to net.Destination) bool

// Connect makes the host's end of a connection the guest may make.
type Connect func(ctx context.Context, to net.Destination) (stdnet.Conn, error)

// Hooks are the Config's functions: Permit, where nil denies what no
// rule decides, and Connect, where nil connects on the host's sockets.
type Hooks struct {
	Permit  Permit
	Connect Connect
}

// New makes the Backend of the given rules and hooks, on the host's
// resolver and sockets.
func New(access *netrule.Access, hooks Hooks) *Backend {
	dialer := &stdnet.Dialer{Timeout: dialTimeout}
	return NewWith(access, hooks,
		func(ctx context.Context, name string) ([]netip.Addr, error) {
			return stdnet.DefaultResolver.LookupNetIP(ctx, "ip4", name)
		},
		func(ctx context.Context, network string, addr netip.AddrPort) (stdnet.Conn, error) {
			return dialer.DialContext(ctx, network, addr.String())
		})
}

// NewWith makes the Backend of the given rules and hooks on a resolver
// and a dialer of the caller's; the dialer carries what hooks.Connect
// does not.
func NewWith(access *netrule.Access, hooks Hooks, lookup Lookup, dial Dial) *Backend {
	connect := hooks.Connect
	if connect == nil {
		connect = func(ctx context.Context, to net.Destination) (stdnet.Conn, error) {
			return dial(ctx, to.Network+"4", netip.AddrPortFrom(to.Addr, to.Port))
		}
	}
	return &Backend{access: access, lookup: lookup, permit: hooks.Permit, connect: connect, resolved: map[netip.Addr][]string{}}
}

// Lookup resolves a name the rules, or Permit, let the guest ask for;
// any other name does not exist for the guest, and is not asked of the
// host's resolver.
func (b *Backend) Lookup(ctx context.Context, name string) ([]netip.Addr, error) {
	switch b.access.NameVerdict(name) {
	case netrule.Denied:
		return nil, netstack.ErrNotFound
	case netrule.Unmatched:
		if b.permit == nil || !b.permit(ctx, net.Destination{Names: []string{name}}) {
			return nil, netstack.ErrNotFound
		}
	}
	addrs, err := b.lookup(ctx, name)
	if err != nil {
		var dnsErr *stdnet.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			return nil, netstack.ErrNotFound
		}
		return nil, err
	}
	out := make([]netip.Addr, 0, len(addrs))
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, addr := range addrs {
		addr = addr.Unmap()
		if !addr.Is4() {
			continue
		}
		b.remember(addr, name)
		out = append(out, addr)
	}
	return out, nil
}

// remember records that the guest was given addr for name. b.mu is
// held.
func (b *Backend) remember(addr netip.Addr, name string) {
	names, known := b.resolved[addr]
	if slices.Contains(names, name) {
		return
	}
	if !known {
		if len(b.order) >= maxResolved {
			delete(b.resolved, b.order[0])
			b.order = b.order[1:]
		}
		b.order = append(b.order, addr)
	}
	if len(names) >= maxNamesPerAddr {
		names = names[1:]
	}
	b.resolved[addr] = append(names, name)
}

// open connects to addr over network ("tcp" or "udp") if the rules, or
// Permit, let the guest reach it.
func (b *Backend) open(ctx context.Context, network string, addr netip.AddrPort) (netstack.Conn, error) {
	b.mu.Lock()
	names := slices.Clone(b.resolved[addr.Addr()])
	b.mu.Unlock()
	to := net.Destination{Network: network, Names: names, Addr: addr.Addr().Unmap(), Port: addr.Port()}
	switch b.access.AddrVerdict(names, addr) {
	case netrule.Denied:
		return nil, netstack.ErrDenied
	case netrule.Unmatched:
		if b.permit == nil || !b.permit(ctx, to) {
			return nil, netstack.ErrDenied
		}
	}
	return b.connect(ctx, to)
}

// DialTCP connects to addr if the rules, or Permit, let the guest.
func (b *Backend) DialTCP(ctx context.Context, addr netip.AddrPort) (netstack.Conn, error) {
	return b.open(ctx, "tcp", addr)
}

// DialUDP opens a flow to addr if the rules, or Permit, let the guest.
func (b *Backend) DialUDP(ctx context.Context, addr netip.AddrPort) (netstack.Conn, error) {
	return b.open(ctx, "udp", addr)
}
