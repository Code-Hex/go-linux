package egress

import (
	"context"
	"errors"
	"fmt"
	"io"
	stdnet "net"
	"net/netip"
	"slices"
	"testing"

	"github.com/goccy/go-linux/internal/netrule"
	"github.com/goccy/go-linux/internal/netstack"
	"github.com/goccy/go-linux/net"
)

// host is a host network the test makes up: names and their addresses,
// and a record of what was asked of it.
type host struct {
	names   map[string][]string
	lookups []string
	dials   []string
	hooks   Hooks
}

func backend(t *testing.T, h *host, allow []*net.AllowPolicy, deny []*net.DenyPolicy) *Backend {
	t.Helper()
	access, err := netrule.CompilePolicies(allow, deny)
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(_ context.Context, name string) ([]netip.Addr, error) {
		h.lookups = append(h.lookups, name)
		list, ok := h.names[name]
		if !ok {
			return nil, &stdnet.DNSError{Err: "no such host", Name: name, IsNotFound: true}
		}
		var addrs []netip.Addr
		for _, a := range list {
			addrs = append(addrs, netip.MustParseAddr(a))
		}
		return addrs, nil
	}
	dial := func(_ context.Context, network string, addr netip.AddrPort) (stdnet.Conn, error) {
		h.dials = append(h.dials, network+" "+addr.String())
		client, server := stdnet.Pipe()
		if err := server.Close(); err != nil {
			return nil, err
		}
		return client, nil
	}
	return NewWith(access, h.hooks, lookup, dial)
}

func TestOnlyAllowedNamesReachTheHostsResolver(t *testing.T) {
	h := &host{names: map[string][]string{"example.com": {"93.184.216.34"}, "secret.test": {"203.0.113.1"}}}
	b := backend(t, h, []*net.AllowPolicy{net.Allow("example.com")}, nil)
	ctx := context.Background()

	if addrs, err := b.Lookup(ctx, "example.com"); err != nil || len(addrs) != 1 || addrs[0].String() != "93.184.216.34" {
		t.Fatalf("allowed name: %v, %v", addrs, err)
	}
	if _, err := b.Lookup(ctx, "secret.test"); !errors.Is(err, netstack.ErrNotFound) {
		t.Fatalf("a name outside the rules: %v, want ErrNotFound", err)
	}
	if _, err := b.Lookup(ctx, "missing.example.com"); !errors.Is(err, netstack.ErrNotFound) {
		t.Fatalf("a name outside the rules: %v, want ErrNotFound", err)
	}
	if len(h.lookups) != 1 || h.lookups[0] != "example.com" {
		t.Fatalf("the host's resolver was asked for %v", h.lookups)
	}
}

func TestConnectionsGoOnlyWhereAnAllowedNameResolved(t *testing.T) {
	h := &host{names: map[string][]string{"example.com": {"93.184.216.34"}}}
	b := backend(t, h, []*net.AllowPolicy{net.Allow("example.com").Port(443)}, nil)
	ctx := context.Background()
	addr := netip.MustParseAddrPort("93.184.216.34:443")

	// Before the guest resolved the name, the address is no one's.
	if _, err := b.DialTCP(ctx, addr); !errors.Is(err, netstack.ErrDenied) {
		t.Fatalf("an address not resolved yet: %v, want ErrDenied", err)
	}
	if _, err := b.Lookup(ctx, "example.com"); err != nil {
		t.Fatal(err)
	}
	conn, err := b.DialTCP(ctx, addr)
	if err != nil {
		t.Fatalf("the resolved address: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Error(err)
	}
	if _, err := b.DialTCP(ctx, netip.MustParseAddrPort("93.184.216.34:22")); !errors.Is(err, netstack.ErrDenied) {
		t.Fatalf("another port: %v, want ErrDenied", err)
	}
	if _, err := b.DialUDP(context.Background(), netip.MustParseAddrPort("8.8.8.8:53")); !errors.Is(err, netstack.ErrDenied) {
		t.Fatalf("a datagram to an address outside the rules: %v, want ErrDenied", err)
	}
	if len(h.dials) != 1 || h.dials[0] != "tcp4 93.184.216.34:443" {
		t.Fatalf("the host dialed %v", h.dials)
	}
}

func TestANameResolvingToAPrivateAddressIsNotFollowed(t *testing.T) {
	h := &host{names: map[string][]string{"rebind.test": {"127.0.0.1"}, "intranet.test": {"10.0.0.5"}}}
	b := backend(t, h,
		[]*net.AllowPolicy{net.Allow("rebind.test"), net.Allow("intranet.test").AllowPrivateIP()}, nil)
	ctx := context.Background()
	for _, name := range []string{"rebind.test", "intranet.test"} {
		if _, err := b.Lookup(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.DialTCP(ctx, netip.MustParseAddrPort("127.0.0.1:80")); !errors.Is(err, netstack.ErrDenied) {
		t.Fatalf("loopback through an allowed name: %v, want ErrDenied", err)
	}
	conn, err := b.DialTCP(ctx, netip.MustParseAddrPort("10.0.0.5:80"))
	if err != nil {
		t.Fatalf("a private address with AllowPrivateIP: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Error(err)
	}
}

// Permit decides what no rule does, and only that: a Deny rule's
// refusal and an Allow rule's permission never reach it.
func TestPermitDecidesWhatNoRuleDecides(t *testing.T) {
	h := &host{names: map[string][]string{
		"asked.test": {"93.184.216.34"}, "refused.test": {"203.0.113.9"},
		"blocked.test": {"198.51.100.7"}, "allowed.test": {"198.51.100.8"},
	}}
	var asked []string
	h.hooks.Permit = func(_ context.Context, to net.Destination) bool {
		asked = append(asked, fmt.Sprintf("%s %v %v:%d", to.Network, to.Names, to.Addr, to.Port))
		return slices.Contains(to.Names, "asked.test") && to.Port != 25
	}
	b := backend(t, h, []*net.AllowPolicy{net.Allow("allowed.test")}, []*net.DenyPolicy{net.Deny("blocked.test")})
	ctx := context.Background()

	for name, found := range map[string]bool{"asked.test": true, "refused.test": false, "blocked.test": false, "allowed.test": true} {
		_, err := b.Lookup(ctx, name)
		if found != (err == nil) {
			t.Errorf("lookup of %s: %v, want found %v", name, err, found)
		}
	}
	conn, err := b.DialTCP(ctx, netip.MustParseAddrPort("93.184.216.34:443"))
	if err != nil {
		t.Fatalf("a connection Permit allows: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Error(err)
	}
	if _, err := b.DialTCP(ctx, netip.MustParseAddrPort("93.184.216.34:25")); !errors.Is(err, netstack.ErrDenied) {
		t.Errorf("a connection Permit refuses: %v, want ErrDenied", err)
	}
	if _, err := b.DialUDP(ctx, netip.MustParseAddrPort("192.0.2.1:53")); !errors.Is(err, netstack.ErrDenied) {
		t.Errorf("an address of no name: %v, want ErrDenied", err)
	}
	want := []string{
		" [asked.test] invalid IP:0", " [refused.test] invalid IP:0",
		"tcp [asked.test] 93.184.216.34:443", "tcp [asked.test] 93.184.216.34:25",
		"udp [] 192.0.2.1:53",
	}
	slices.Sort(asked[:2])
	if !slices.Equal(asked, want) {
		t.Errorf("Permit was asked about\n%q\nwant\n%q", asked, want)
	}
}

// Connect carries what is allowed, in place of the host's sockets.
func TestConnectCarriesAllowedConnections(t *testing.T) {
	h := &host{names: map[string][]string{"api.test": {"93.184.216.34"}}}
	var carried []string
	h.hooks.Connect = func(_ context.Context, to net.Destination) (stdnet.Conn, error) {
		carried = append(carried, fmt.Sprintf("%s %v %v:%d", to.Network, to.Names, to.Addr, to.Port))
		client, server := stdnet.Pipe()
		go func() {
			_, err := server.Write([]byte("from Go"))
			if err := errors.Join(err, server.Close()); err != nil {
				t.Error(err)
			}
		}()
		return client, nil
	}
	b := backend(t, h, []*net.AllowPolicy{net.Allow("api.test")}, nil)
	ctx := context.Background()
	if _, err := b.Lookup(ctx, "api.test"); err != nil {
		t.Fatal(err)
	}
	conn, err := b.DialTCP(ctx, netip.MustParseAddrPort("93.184.216.34:80"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Error(err)
	}
	if string(got) != "from Go" || !slices.Equal(carried, []string{"tcp [api.test] 93.184.216.34:80"}) || len(h.dials) != 0 {
		t.Errorf("read %q; Connect carried %q; the host dialed %v", got, carried, h.dials)
	}
}

func TestOldestResolvedAddressIsForgottenFirst(t *testing.T) {
	h := &host{}
	b := backend(t, h, []*net.AllowPolicy{net.AllowAll()}, nil)
	b.mu.Lock()
	first := netip.MustParseAddr("198.51.100.1")
	b.remember(first, "first.test")
	for i := 0; i < maxResolved; i++ {
		b.remember(netip.AddrFrom4([4]byte{203, 0, byte(i >> 8), byte(i)}), "bulk.test")
	}
	_, kept := b.resolved[first]
	size := len(b.resolved)
	b.mu.Unlock()
	if kept || size != maxResolved {
		t.Fatalf("after %d more addresses the first is kept=%v among %d", maxResolved, kept, size)
	}
}

func TestHostResolverAndSockets(t *testing.T) {
	l, err := stdnet.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	})
	served := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			served <- err
			return
		}
		_, err = c.Write([]byte("hi"))
		served <- errors.Join(err, c.Close())
	}()
	access, err := netrule.CompilePolicies([]*net.AllowPolicy{net.Allow("localhost").AllowPrivateIP()}, []*net.DenyPolicy(nil))
	if err != nil {
		t.Fatal(err)
	}
	b := New(access, Hooks{})
	addrs, err := b.Lookup(context.Background(), "localhost")
	if err != nil || len(addrs) == 0 || !addrs[0].IsLoopback() {
		t.Fatalf("localhost on the host's resolver: %v, %v", addrs, err)
	}
	port := uint16(l.Addr().(*stdnet.TCPAddr).Port)
	conn, err := b.DialTCP(context.Background(), netip.AddrPortFrom(addrs[0], port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	})
	buf := make([]byte, 2)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "hi" {
		t.Fatalf("read %q, %v", buf, err)
	}
	if err := <-served; err != nil {
		t.Errorf("the host's server: %v", err)
	}
	if _, ok := conn.(interface{ CloseWrite() error }); !ok {
		t.Error("a host TCP connection cannot be half-closed")
	}
}
