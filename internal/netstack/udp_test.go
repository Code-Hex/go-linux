package netstack

import (
	"context"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"
)

// loopback is a Backend that reaches services on the host's loopback,
// whatever address the guest asked for: TCP connections go to tcp, UDP
// flows to udp.
type loopback struct {
	nowhere
	tcp, udp string
}

func (b loopback) DialTCP(ctx context.Context, _ netip.AddrPort) (Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", b.tcp)
}

func (b loopback) DialUDP(ctx context.Context, _ netip.AddrPort) (Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "udp", b.udp)
}

// listenUDP is a UDP socket on the loopback, closed when the test ends.
func listenUDP(t *testing.T) net.PacketConn {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Some tests close it themselves, which then fails here again:
		// only that is let pass.
		if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Error(err)
		}
	})
	return c
}

// unusedUDPPort is the address of a UDP port of the loopback that nobody
// listens on.
//
// A port of 20000 to 29999 is no listener's of port 0: those are given
// from 32768 up on Linux and 49152 up on macOS. One that is free now
// stays free, unless something asks for it by its number.
func unusedUDPPort(t *testing.T) string {
	t.Helper()
	for port := 20000 + rand.IntN(10000); ; port = 20000 + (port-20000+1)%10000 {
		address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		c, err := net.ListenPacket("udp", address)
		if err != nil {
			continue
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		return address
	}
}

// A datagram to a port nobody listens on is refused by the remote's
// host, and the guest learns it as ICMP port unreachable that quotes
// its datagram.
func TestRefusedDatagramIsAnsweredPortUnreachable(t *testing.T) {
	addr := unusedUDPPort(t)
	l := newLink()
	s := New(loopback{udp: addr}, l.deliver)
	defer s.Close()
	s.Input(guestFrame(remoteIP, protoUDP, datagram(40000, 9999, "anyone?")))
	f := l.next(t)
	if f[23] != protoICMP || f[34] != 3 || f[35] != icmpPortUnreachable {
		t.Fatalf("answer: protocol %d, type %d, code %d; want ICMP port unreachable", f[23], f[34], f[35])
	}
	quote := f[42:]
	if src, dst := binary.BigEndian.Uint32(f[26:]), binary.BigEndian.Uint32(quote[16:]); src != remoteIP || dst != remoteIP {
		t.Errorf("the error comes from %#x and quotes a datagram to %#x, want both %#x", src, dst, remoteIP)
	}
	if port := binary.BigEndian.Uint16(quote[22:]); port != 9999 {
		t.Errorf("the error quotes a datagram to port %d, want 9999", port)
	}
}

// The remote's datagrams reach the guest from the address the guest
// sent to, with a checksum that verifies, a computed zero sent as all
// ones; a datagram beyond the guest's MTU is lost, as the stack sends no
// fragments.
func TestRemoteDatagramsReachTheGuest(t *testing.T) {
	remote := listenUDP(t)
	l := newLink()
	s := New(loopback{udp: remote.LocalAddr().String()}, l.deliver)
	defer s.Close()
	s.Input(guestFrame(remoteIP, protoUDP, datagram(40000, 7, "hi")))
	buf := make([]byte, 64)
	n, from, err := remote.ReadFrom(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "hi" {
		t.Fatalf("the remote got %q, want %q", buf[:n], "hi")
	}

	// Two bytes that make the datagram's checksum come out zero.
	reply := make([]byte, 10)
	binary.BigEndian.PutUint16(reply[0:], 7)
	binary.BigEndian.PutUint16(reply[2:], 40000)
	binary.BigEndian.PutUint16(reply[4:], 10)
	for x := range 1 << 16 {
		binary.BigEndian.PutUint16(reply[8:], uint16(x))
		if transportSum(reply, remoteIP, guestIP, protoUDP) == 0 {
			break
		}
	}
	if _, err := remote.WriteTo(make([]byte, 2000), from); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.WriteTo(reply[8:], from); err != nil {
		t.Fatal(err)
	}
	f := l.next(t)
	if f[23] != protoUDP || len(f) != 34+10 {
		t.Fatalf("the guest got a frame of protocol %d and %d bytes, want the 2-byte datagram", f[23], len(f))
	}
	p := f[34:]
	if src, sport, dport := binary.BigEndian.Uint32(f[26:]), binary.BigEndian.Uint16(p[0:]), binary.BigEndian.Uint16(p[2:]); src != remoteIP || sport != 7 || dport != 40000 {
		t.Errorf("the datagram comes from %#x:%d to port %d, want %#x:7 to port 40000", src, sport, dport, remoteIP)
	}
	if sum := binary.BigEndian.Uint16(p[6:]); sum != 0xffff {
		t.Errorf("the checksum field is %#x, want 0xffff for a computed zero", sum)
	}
	if sum := transportSum(p, remoteIP, guestIP, protoUDP); sum != 0 {
		t.Errorf("the datagram's checksum does not verify (%#x)", sum)
	}
}

// watched is a flow's host end that says when it is closed.
type watched struct {
	net.Conn
	port   uint16
	closed chan struct{}
	once   sync.Once
}

func (w *watched) Close() error {
	w.once.Do(func() { close(w.closed) })
	return w.Conn.Close()
}

// held is a Backend whose UDP dials complete when the test lets them,
// each to a socket of the test's.
type held struct {
	nowhere
	release chan struct{}
	sink    string
	opened  chan *watched
}

func (h *held) DialUDP(ctx context.Context, addr netip.AddrPort) (Conn, error) {
	select {
	case <-h.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "udp", h.sink)
	if err != nil {
		return nil, err
	}
	w := &watched{Conn: c, port: addr.Port(), closed: make(chan struct{})}
	h.opened <- w
	return w, nil
}

// One flow more than the stack keeps drops one, and the connection of
// the dropped flow is closed once its dial completes.
func TestFlowsBeyondTheBoundDropOne(t *testing.T) {
	sink := listenUDP(t)
	h := &held{release: make(chan struct{}), sink: sink.LocalAddr().String(), opened: make(chan *watched, maxFlows+1)}
	s := New(h, newLink().deliver)
	defer s.Close()
	for i := range maxFlows + 1 {
		s.Input(guestFrame(remoteIP, protoUDP, datagram(40000, uint16(10000+i), "x")))
	}
	s.mu.Lock()
	kept := len(s.udp)
	dropped := -1
	for i := range maxFlows + 1 {
		if s.udp[flowKey{guestPort: 40000, ip: remoteIP, port: uint16(10000 + i)}] == nil {
			dropped = 10000 + i
		}
	}
	s.mu.Unlock()
	if kept != maxFlows || dropped < 0 {
		t.Fatalf("the stack keeps %d flows, want %d and one dropped", kept, maxFlows)
	}
	close(h.release)
	for range maxFlows + 1 {
		w := received(t, h.opened)
		if int(w.port) == dropped {
			received(t, w.closed)
			return
		}
	}
	t.Fatalf("no dial for the dropped flow to port %d", dropped)
}

// A flow without a datagram for longer than udpIdle is dropped by the
// sweep, which goes on while flows are left.
func TestIdleFlowIsSweptAway(t *testing.T) {
	sink := listenUDP(t)
	h := &held{release: make(chan struct{}), sink: sink.LocalAddr().String(), opened: make(chan *watched, 2)}
	close(h.release)
	s := New(h, newLink().deliver)
	defer s.Close()
	idle := flowKey{guestPort: 40000, ip: remoteIP, port: 1}
	active := flowKey{guestPort: 40000, ip: remoteIP, port: 2}
	s.Input(guestFrame(remoteIP, protoUDP, datagram(idle.guestPort, idle.port, "idle")))
	s.Input(guestFrame(remoteIP, protoUDP, datagram(active.guestPort, active.port, "active")))
	conns := map[uint16]*watched{}
	for range 2 {
		w := received(t, h.opened)
		conns[w.port] = w
	}
	// The idle flow's last datagram as long ago as udpIdle and more:
	// waiting for it is no use to a test.
	s.mu.Lock()
	s.udp[idle].lastActive = time.Now().Add(-udpIdle - time.Second)
	s.mu.Unlock()
	s.expireFlows()
	<-conns[idle.port].closed
	s.mu.Lock()
	_, idleKept := s.udp[idle]
	_, activeKept := s.udp[active]
	sweeps := s.udpSweep != nil
	s.mu.Unlock()
	if idleKept || !activeKept || !sweeps {
		t.Errorf("after the sweep: idle flow kept %v, active flow kept %v, next sweep due %v; want false, true, true", idleKept, activeKept, sweeps)
	}
}

// dhcpMessage is a client's DHCP message of kind, with options before
// its kind as given.
func dhcpMessage(kind byte, before ...byte) []byte {
	m := make([]byte, 240)
	m[0], m[1], m[2] = 1, 1, 6
	copy(m[4:], []byte{0xde, 0xad, 0xbe, 0xef})
	copy(m[28:], guestHardwareAddr[:])
	binary.BigEndian.PutUint32(m[236:], 0x63825363)
	m = append(m, before...)
	return append(m, 53, 1, kind, 255)
}

// Pad options of a DHCP message are passed over: the DISCOVER behind
// them gets its OFFER of the guest's address.
func TestDHCPPassesOverPadOptions(t *testing.T) {
	l := newLink()
	s := New(nowhere{}, l.deliver)
	defer s.Close()
	s.Input(guestFrame(broadcast, protoUDP, datagram(68, 67, string(dhcpMessage(1, 0, 0, 0)))))
	f := l.next(t)
	reply := f[42:]
	if reply[0] != 2 || binary.BigEndian.Uint32(reply[4:]) != 0xdeadbeef || binary.BigEndian.Uint32(reply[16:]) != guestIP {
		t.Fatalf("reply op %d, xid %#x, address %#x; want a reply to 0xdeadbeef offering %#x",
			reply[0], binary.BigEndian.Uint32(reply[4:]), binary.BigEndian.Uint32(reply[16:]), guestIP)
	}
	if kind := reply[240:243]; kind[0] != 53 || kind[2] != 2 {
		t.Errorf("reply's first option %v, want an OFFER (53, 1, 2)", kind)
	}
}

// query is a DNS query of the guest's resolver for name's A records.
func query(id uint16, name string) []byte {
	q := binary.BigEndian.AppendUint16(nil, id)
	q = append(q, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0)
	for len(name) > 0 {
		label := name
		for i := range len(name) {
			if name[i] == '.' {
				label = name[:i]
				break
			}
		}
		q = append(append(q, byte(len(label))), label...)
		name = name[min(len(label)+1, len(name)):]
	}
	return append(q, 0, 0, 1, 0, 1)
}

// answer is the DNS reply in a frame for the guest.
type answer struct {
	id    uint16
	rcode int
	addrs []netip.Addr
}

func readAnswer(t *testing.T, f []byte) answer {
	t.Helper()
	if f[23] != protoUDP || binary.BigEndian.Uint16(f[34:]) != 53 {
		t.Fatalf("a frame of protocol %d, want a DNS reply", f[23])
	}
	r := f[42:]
	a := answer{id: binary.BigEndian.Uint16(r), rcode: int(r[3] & 0xf)}
	// The answers follow the question; each ends in its 4 bytes of
	// address.
	i := 12
	for r[i] != 0 {
		i += 1 + int(r[i])
	}
	i += 5
	for range binary.BigEndian.Uint16(r[6:]) {
		a.addrs = append(a.addrs, netip.AddrFrom4([4]byte(r[i+12:i+16])))
		i += 16
	}
	return a
}

// resolver is a Backend that answers names from a table.
type resolver struct {
	nowhere
	names map[string][]netip.Addr
	err   error
}

func (r resolver) Lookup(_ context.Context, name string) ([]netip.Addr, error) {
	if addrs, ok := r.names[name]; ok {
		return addrs, nil
	}
	return nil, r.err
}

// A name the Backend fails to resolve is a server failure for the
// guest, and only the IPv4 addresses of a name are its answers.
func TestLookupAnswers(t *testing.T) {
	l := newLink()
	s := New(resolver{
		names: map[string][]netip.Addr{"mixed.test": {netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("192.0.2.7")}},
		err:   errors.New("the resolver is down"),
	}, l.deliver)
	defer s.Close()
	s.Input(guestFrame(dnsIP, protoUDP, datagram(40000, 53, string(query(1, "down.test")))))
	if a := readAnswer(t, l.next(t)); a.id != 1 || a.rcode != 2 || len(a.addrs) != 0 {
		t.Errorf("answer for a failed lookup: %+v, want id 1, server failure (2), no addresses", a)
	}
	s.Input(guestFrame(dnsIP, protoUDP, datagram(40000, 53, string(query(2, "mixed.test")))))
	if a := readAnswer(t, l.next(t)); a.id != 2 || a.rcode != 0 || len(a.addrs) != 1 || a.addrs[0] != netip.MustParseAddr("192.0.2.7") {
		t.Errorf("answer for a name with IPv6 and IPv4 addresses: %+v, want id 2 and 192.0.2.7 only", a)
	}
}

// stalled is a Backend whose lookups wait until the test lets them
// answer.
type stalled struct {
	nowhere
	asked   chan string
	release chan struct{}
}

func (s *stalled) Lookup(ctx context.Context, name string) ([]netip.Addr, error) {
	s.asked <- name
	select {
	case <-s.release:
		return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Queries beyond maxLookups in flight are dropped, not asked of the
// Backend; once the lookups end, queries are answered again.
func TestLookupsInFlightAreBounded(t *testing.T) {
	b := &stalled{asked: make(chan string, maxLookups+2), release: make(chan struct{})}
	l := newLink()
	s := New(b, l.deliver)
	defer s.Close()
	for id := range maxLookups + 1 {
		s.Input(guestFrame(dnsIP, protoUDP, datagram(40000, 53, string(query(uint16(id), "slow.test")))))
	}
	s.mu.Lock()
	inFlight := s.lookups
	s.mu.Unlock()
	if inFlight != maxLookups {
		t.Fatalf("%d lookups in flight, want %d", inFlight, maxLookups)
	}
	for range maxLookups {
		received(t, b.asked)
	}
	close(b.release)
	answered := map[uint16]bool{}
	for range maxLookups {
		answered[readAnswer(t, l.next(t)).id] = true
	}
	if len(answered) != maxLookups || answered[maxLookups] {
		t.Errorf("answered %d queries, the dropped one among them: %v; want the first %d", len(answered), answered[maxLookups], maxLookups)
	}
	s.Input(guestFrame(dnsIP, protoUDP, datagram(40000, 53, string(query(1000, "slow.test")))))
	received(t, b.asked)
	if a := readAnswer(t, l.next(t)); a.id != 1000 {
		t.Errorf("after the lookups ended, the answer is for query %d, want 1000", a.id)
	}
}
