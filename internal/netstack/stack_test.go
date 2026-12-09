package netstack

import (
	"context"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"net/netip"
	"sync"
	"testing"
	"time"
)

// nowhere is a Backend that carries nothing.
type nowhere struct{}

func (nowhere) Lookup(context.Context, string) ([]netip.Addr, error) { return nil, ErrNotFound }
func (nowhere) DialTCP(context.Context, netip.AddrPort) (Conn, error) {
	return nil, ErrDenied
}
func (nowhere) DialUDP(context.Context, netip.AddrPort) (Conn, error) { return nil, ErrDenied }

// link collects the frames the stack sends the guest.
type link struct {
	mu     sync.Mutex
	frames [][]byte
	got    chan struct{}
}

func newLink() *link { return &link{got: make(chan struct{}, 1024)} }

func (l *link) deliver(f []byte) {
	l.mu.Lock()
	l.frames = append(l.frames, f)
	l.mu.Unlock()
	l.got <- struct{}{}
}

// received is the next value of ch, which a minute at most is waited
// for: what does not come is a failure, not a wait for the test's
// timeout.
func received[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(time.Minute):
		t.Fatal("nothing came in a minute")
		var none T
		return none
	}
}

func (l *link) next(t *testing.T) []byte {
	t.Helper()
	select {
	case <-l.got:
	case <-time.After(time.Minute):
		t.Fatal("no frame came for the guest")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.frames[0]
	l.frames = l.frames[1:]
	return f
}

// guestFrame is an IPv4 frame from the guest to dst.
func guestFrame(dst uint32, proto byte, l4 []byte) []byte {
	f := make([]byte, 34+len(l4))
	copy(f[0:], gatewayMAC[:])
	copy(f[6:], guestHardwareAddr[:])
	binary.BigEndian.PutUint16(f[12:], etherIPv4)
	f[14] = 0x45
	binary.BigEndian.PutUint16(f[16:], uint16(20+len(l4)))
	f[22], f[23] = 64, proto
	binary.BigEndian.PutUint32(f[26:], guestIP)
	binary.BigEndian.PutUint32(f[30:], dst)
	copy(f[34:], l4)
	return f
}

func tcpSegment(srcPort, dstPort uint16, seq uint32, flags byte) []byte {
	s := make([]byte, 20)
	binary.BigEndian.PutUint16(s[0:], srcPort)
	binary.BigEndian.PutUint16(s[2:], dstPort)
	binary.BigEndian.PutUint32(s[4:], seq)
	s[12] = 5 << 4
	s[13] = flags
	binary.BigEndian.PutUint16(s[14:], 65535)
	return s
}

func TestDeniedConnectionIsReset(t *testing.T) {
	l := newLink()
	s := New(nowhere{}, l.deliver)
	defer s.Close()
	s.Input(guestFrame(0x5db8d822, protoTCP, tcpSegment(40000, 443, 1000, flagSYN)))
	f := l.next(t)
	seg := f[34:]
	if f[23] != protoTCP || seg[13] != flagRST|flagACK {
		t.Fatalf("answer to a denied SYN: protocol %d, flags %#x", f[23], seg[13])
	}
	if ack := binary.BigEndian.Uint32(seg[8:]); ack != 1001 {
		t.Errorf("the reset acknowledges %d, want 1001", ack)
	}
	if got := transportSum(seg, binary.BigEndian.Uint32(f[26:]), binary.BigEndian.Uint32(f[30:]), protoTCP); got != 0 {
		t.Errorf("the reset's checksum does not verify (%#x)", got)
	}
	s.mu.Lock()
	open := len(s.tcp)
	s.mu.Unlock()
	if open != 0 {
		t.Errorf("%d connections kept after a denied dial", open)
	}
}

func TestDeniedDatagramIsAnsweredProhibited(t *testing.T) {
	l := newLink()
	s := New(nowhere{}, l.deliver)
	defer s.Close()
	dgram := make([]byte, 12)
	binary.BigEndian.PutUint16(dgram[0:], 40000)
	binary.BigEndian.PutUint16(dgram[2:], 9999)
	binary.BigEndian.PutUint16(dgram[4:], 12)
	s.Input(guestFrame(0x5db8d822, protoUDP, dgram))
	f := l.next(t)
	if f[23] != protoICMP || f[34] != 3 || f[35] != icmpProhibited {
		t.Fatalf("answer to a denied datagram: protocol %d, type %d, code %d", f[23], f[34], f[35])
	}
}

// gated is a Backend whose DialUDP waits until the test lets it
// decide, as a machine's Permit may.
type gated struct {
	nowhere
	decide chan bool
	sent   chan []byte
}

func (g *gated) DialUDP(ctx context.Context, _ netip.AddrPort) (Conn, error) {
	select {
	case allow := <-g.decide:
		if !allow {
			return nil, ErrDenied
		}
		return &recorder{sent: g.sent, closed: make(chan struct{})}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// recorder is a flow's host end that passes on what the guest sends.
type recorder struct {
	sent   chan []byte
	closed chan struct{}
	once   sync.Once
}

func (r *recorder) Write(p []byte) (int, error) {
	r.sent <- append([]byte(nil), p...)
	return len(p), nil
}
func (r *recorder) Read([]byte) (int, error) {
	<-r.closed
	return 0, io.EOF
}
func (r *recorder) Close() error { r.once.Do(func() { close(r.closed) }); return nil }

func datagram(srcPort, dstPort uint16, payload string) []byte {
	d := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint16(d[0:], srcPort)
	binary.BigEndian.PutUint16(d[2:], dstPort)
	binary.BigEndian.PutUint16(d[4:], uint16(len(d)))
	copy(d[8:], payload)
	return d
}

// A flow whose opening waits holds up nothing else, and keeps the
// guest's datagrams until it is open.
func TestFlowWaitsForItsBackend(t *testing.T) {
	l := newLink()
	g := &gated{decide: make(chan bool), sent: make(chan []byte, 8)}
	s := New(g, l.deliver)
	defer s.Close()
	for _, p := range []string{"one", "two", "three"} {
		s.Input(guestFrame(0x5db8d822, protoUDP, datagram(40000, 9999, p)))
	}
	// Meanwhile the stack answers the guest's resolver.
	query := []byte{0x12, 0x34, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0, 1, 'x', 0, 0, 1, 0, 1}
	s.Input(guestFrame(dnsIP, protoUDP, datagram(40001, 53, string(query))))
	if f := l.next(t); f[23] != protoUDP || binary.BigEndian.Uint16(f[34:]) != 53 {
		t.Fatalf("no answer to a query while a flow waits: protocol %d", f[23])
	}
	g.decide <- true
	for _, want := range []string{"one", "two", "three"} {
		if got := string(<-g.sent); got != want {
			t.Fatalf("the backend got %q, want %q", got, want)
		}
	}
	// A refused flow is answered prohibited once it is refused.
	s.Input(guestFrame(0x5db8d822, protoUDP, datagram(40002, 9999, "no")))
	g.decide <- false
	if f := l.next(t); f[23] != protoICMP || f[34] != 3 || f[35] != icmpProhibited {
		t.Fatalf("answer to a refused flow: protocol %d, type %d, code %d", f[23], f[34], f[35])
	}
}

func TestUnknownNameIsAnsweredNoSuchName(t *testing.T) {
	l := newLink()
	s := New(nowhere{}, l.deliver)
	defer s.Close()
	query := []byte{0x12, 0x34, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0, 4, 'n', 'o', 'n', 'e', 4, 't', 'e', 's', 't', 0, 0, 1, 0, 1}
	dgram := make([]byte, 8+len(query))
	binary.BigEndian.PutUint16(dgram[0:], 40000)
	binary.BigEndian.PutUint16(dgram[2:], 53)
	binary.BigEndian.PutUint16(dgram[4:], uint16(len(dgram)))
	copy(dgram[8:], query)
	s.Input(guestFrame(dnsIP, protoUDP, dgram))
	f := l.next(t)
	reply := f[42:]
	if id := binary.BigEndian.Uint16(reply); id != 0x1234 {
		t.Fatalf("reply id %#x", id)
	}
	if flags := binary.BigEndian.Uint16(reply[2:]); flags&0x8000 == 0 || flags&0xf != 3 {
		t.Fatalf("reply flags %#x, want a response with the name error code", flags)
	}
}

// TestHostileFramesAreSurvived feeds the stack what a guest that means
// harm could send: valid frames cut short at every length, and frames
// of random bytes with plausible headers.
func TestHostileFramesAreSurvived(t *testing.T) {
	s := New(nowhere{}, func([]byte) {})
	defer s.Close()
	syn := tcpSegment(40000, 443, 1, flagSYN)
	syn = append(syn, 2, 4, 5, 0xb4, 3, 3, 7, 1, 2, 255, 0, 0) // options, one with a length past the header
	syn[12] = byte(len(syn)/4) << 4
	dhcp := make([]byte, 8+244)
	binary.BigEndian.PutUint16(dhcp[2:], 67)
	binary.BigEndian.PutUint16(dhcp[4:], uint16(len(dhcp)))
	dhcp[8] = 1
	binary.BigEndian.PutUint32(dhcp[8+236:], 0x63825363)
	copy(dhcp[8+240:], []byte{53, 200, 1, 53}) // an option longer than the message
	dns := make([]byte, 8+16)
	binary.BigEndian.PutUint16(dns[2:], 53)
	binary.BigEndian.PutUint16(dns[4:], uint16(len(dns)))
	copy(dns[8:], []byte{0, 1, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0, 63, 'a', 'b', 0xc0}) // a label longer than the message
	arp := make([]byte, 42)
	binary.BigEndian.PutUint16(arp[12:], etherARP)
	binary.BigEndian.PutUint16(arp[20:], 1)

	samples := [][]byte{
		guestFrame(0x5db8d822, protoTCP, syn),
		guestFrame(broadcast, protoUDP, dhcp),
		guestFrame(dnsIP, protoUDP, dns),
		guestFrame(gatewayIP, protoICMP, []byte{8, 0, 0, 0, 0, 1, 0, 1}),
		arp,
	}
	for _, sample := range samples {
		for n := 0; n <= len(sample); n++ {
			s.Input(append([]byte(nil), sample[:n]...))
		}
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < 20000; i++ {
		sample := samples[rng.IntN(len(samples))]
		f := append([]byte(nil), sample...)
		// Corrupt a few bytes anywhere, header lengths included.
		for j := rng.IntN(6); j >= 0; j-- {
			f[rng.IntN(len(f))] = byte(rng.Uint32())
		}
		s.Input(f[:rng.IntN(len(f)+1)])
	}
}
