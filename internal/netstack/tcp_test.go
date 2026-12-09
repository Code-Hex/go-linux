package netstack

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
)

// remoteIP is the address the guest connects to in these tests.
const remoteIP = 0x5db8d822 // 93.184.216.34

// pipes is a Backend whose TCP connections end in the test: each one is
// an in-memory connection, whose remote end the test gets.
type pipes struct {
	nowhere
	remotes chan net.Conn
}

func newPipes() *pipes { return &pipes{remotes: make(chan net.Conn, 16)} }

func (p *pipes) DialTCP(context.Context, netip.AddrPort) (Conn, error) {
	host, remote := net.Pipe()
	p.remotes <- remote
	return host, nil
}

// remote is the remote end of the next connection the stack made; it is
// closed when the test ends.
func (p *pipes) remote(t *testing.T) net.Conn {
	t.Helper()
	r := received(t, p.remotes)
	t.Cleanup(func() {
		// The test may have closed it already: a pipe's end closes again
		// without failing.
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	return r
}

// segment is a TCP segment the stack sent the guest.
type segment struct {
	seq, ack uint32
	flags    byte
	window   uint16
	payload  []byte
}

// next is the next frame for the guest, which must be a TCP segment
// whose checksum verifies.
func next(t *testing.T, l *link) segment {
	t.Helper()
	f := l.next(t)
	if len(f) < 54 || f[23] != protoTCP {
		t.Fatalf("a frame of %d bytes and protocol %d, want a TCP segment", len(f), f[23])
	}
	p := f[34:]
	if sum := transportSum(p, binary.BigEndian.Uint32(f[26:]), binary.BigEndian.Uint32(f[30:]), protoTCP); sum != 0 {
		t.Fatalf("a segment whose checksum does not verify (%#x)", sum)
	}
	return segment{
		seq:     binary.BigEndian.Uint32(p[4:]),
		ack:     binary.BigEndian.Uint32(p[8:]),
		flags:   p[13],
		window:  binary.BigEndian.Uint16(p[14:]),
		payload: p[int(p[12]>>4)*4:],
	}
}

// guestConn is the guest's end of one TCP connection, as the test plays
// it.
type guestConn struct {
	s       *Stack
	port    uint16
	dstPort uint16
	// nxt is the guest's next sequence number, and rcv the next one it
	// expects of the stack.
	nxt, rcv uint32
	// window is what the guest advertises.
	window uint16
}

func newGuestConn(s *Stack, port uint16) *guestConn {
	return &guestConn{s: s, port: port, dstPort: 80, nxt: 1000, window: 65535}
}

// sendAt sends one segment with seq and the guest's options.
func (g *guestConn) sendAt(seq uint32, flags byte, options, payload []byte) {
	seg := make([]byte, 20, 20+len(options)+len(payload))
	binary.BigEndian.PutUint16(seg[0:], g.port)
	binary.BigEndian.PutUint16(seg[2:], g.dstPort)
	binary.BigEndian.PutUint32(seg[4:], seq)
	if flags&flagACK != 0 {
		binary.BigEndian.PutUint32(seg[8:], g.rcv)
	}
	seg[12] = byte((20+len(options))/4) << 4
	seg[13] = flags
	binary.BigEndian.PutUint16(seg[14:], g.window)
	seg = append(append(seg, options...), payload...)
	g.s.Input(guestFrame(remoteIP, protoTCP, seg))
}

// send sends one segment in order and moves the guest's sequence on.
func (g *guestConn) send(flags byte, payload []byte) {
	g.sendAt(g.nxt, flags, nil, payload)
	g.nxt += uint32(len(payload))
	if flags&(flagSYN|flagFIN) != 0 {
		g.nxt++
	}
}

// open sends SYN and takes the SYN-ACK.
func (g *guestConn) open(t *testing.T, l *link) segment {
	t.Helper()
	g.send(flagSYN, nil)
	synAck := next(t, l)
	if synAck.flags != flagSYN|flagACK || synAck.ack != g.nxt {
		t.Fatalf("answer to SYN: flags %#x, ack %d; want SYN|ACK acknowledging %d", synAck.flags, synAck.ack, g.nxt)
	}
	g.rcv = synAck.seq + 1
	return synAck
}

// connect opens the connection and completes the handshake.
func (g *guestConn) connect(t *testing.T, l *link) {
	t.Helper()
	g.open(t, l)
	g.send(flagACK, nil)
}

// receive takes segments until size bytes of data have come, each in
// order, and returns them.
func (g *guestConn) receive(t *testing.T, l *link, size int) []byte {
	t.Helper()
	var data []byte
	for len(data) < size {
		seg := next(t, l)
		if len(seg.payload) == 0 {
			continue
		}
		if seg.seq != g.rcv {
			t.Fatalf("data at %d, want it at %d", seg.seq, g.rcv)
		}
		data = append(data, seg.payload...)
		g.rcv += uint32(len(seg.payload))
	}
	return data
}

func write(t *testing.T, w io.Writer, data string) {
	t.Helper()
	if _, err := io.WriteString(w, data); err != nil {
		t.Fatal(err)
	}
}

// A remote that speaks first, before the guest has acknowledged the
// SYN-ACK, has its bytes held until the handshake is complete, and
// then they follow the SYN-ACK in order.
func TestRemoteThatSpeaksFirstWaitsForTheHandshake(t *testing.T) {
	b, l := newPipes(), newLink()
	s := New(b, l.deliver)
	defer s.Close()
	g := newGuestConn(s, 40000)
	g.open(t, l)
	remote := b.remote(t)
	// A pipe's write returns once the stack has read it: the second
	// one, once the first was queued for the guest.
	write(t, remote, "220 ")
	write(t, remote, "ready\r\n")
	g.send(flagACK, nil)
	if got := string(g.receive(t, l, 11)); got != "220 ready\r\n" {
		t.Errorf("the guest got %q, want %q", got, "220 ready\r\n")
	}
}

// A SYN sent again while the SYN-ACK is unacknowledged is answered with
// the SYN-ACK again; an ACK that acknowledges something else than the
// SYN-ACK is answered with a reset at its number (RFC 9293), and leaves
// the handshake where it was.
func TestHandshakeAnswersARepeatedSYN(t *testing.T) {
	b, l := newPipes(), newLink()
	s := New(b, l.deliver)
	defer s.Close()
	g := newGuestConn(s, 40001)
	first := g.open(t, l)
	remote := b.remote(t)

	g.rcv = first.seq + 7
	g.sendAt(g.nxt, flagACK, nil, nil)
	if rst := next(t, l); rst.flags != flagRST || rst.seq != first.seq+7 {
		t.Fatalf("answer to an ACK of nothing sent: flags %#x, seq %d; want a reset at %d", rst.flags, rst.seq, first.seq+7)
	}
	g.rcv = first.seq + 1
	g.sendAt(g.nxt-1, flagSYN, nil, nil)
	again := next(t, l)
	if again.flags != flagSYN|flagACK || again.seq != first.seq || again.ack != first.ack {
		t.Fatalf("answer to the repeated SYN: flags %#x, seq %d, ack %d; want the SYN-ACK again (seq %d, ack %d)",
			again.flags, again.seq, again.ack, first.seq, first.ack)
	}
	g.send(flagACK, nil)
	write(t, remote, "ok")
	if got := string(g.receive(t, l, 2)); got != "ok" {
		t.Errorf("the guest got %q after the handshake, want %q", got, "ok")
	}
}

// slowDial is a Backend whose TCP dial completes when the test lets it,
// whatever the stack has decided about the connection meanwhile.
type slowDial struct {
	nowhere
	proceed chan struct{}
	remotes chan net.Conn
}

func (d *slowDial) DialTCP(context.Context, netip.AddrPort) (Conn, error) {
	// The dial completes whatever the stack decided meanwhile (the
	// guest's reset ends its context): that is what the tests see to.
	<-d.proceed
	host, remote := net.Pipe()
	d.remotes <- remote
	return host, nil
}

// Segments of the guest while the Backend dials are passed over: the
// SYN-ACK, once the dial completes, is the first answer.
func TestSegmentsWhileDialingArePassedOver(t *testing.T) {
	d := &slowDial{proceed: make(chan struct{}), remotes: make(chan net.Conn, 1)}
	l := newLink()
	s := New(d, l.deliver)
	defer s.Close()
	g := newGuestConn(s, 40002)
	g.send(flagSYN, nil)
	g.sendAt(g.nxt, flagACK, nil, nil)
	g.sendAt(g.nxt, flagACK|flagPSH, nil, []byte("early"))
	close(d.proceed)
	synAck := next(t, l)
	if synAck.flags != flagSYN|flagACK || synAck.ack != g.nxt {
		t.Fatalf("first answer: flags %#x, ack %d; want the SYN-ACK acknowledging %d", synAck.flags, synAck.ack, g.nxt)
	}
	remote := received(t, d.remotes)
	if err := remote.Close(); err != nil {
		t.Error(err)
	}
}

// A dial that completes after the guest reset the connection has its
// connection closed: the remote sees it end.
func TestDialCompletedAfterTheGuestGaveUpIsClosed(t *testing.T) {
	d := &slowDial{proceed: make(chan struct{}), remotes: make(chan net.Conn, 1)}
	s := New(d, newLink().deliver)
	defer s.Close()
	g := newGuestConn(s, 40003)
	g.send(flagSYN, nil)
	g.sendAt(g.nxt, flagRST, nil, nil)
	close(d.proceed)
	remote := received(t, d.remotes)
	t.Cleanup(func() {
		if err := remote.Close(); err != nil {
			t.Error(err)
		}
	})
	if n, err := remote.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("the remote read %d bytes, %v; want the connection's end", n, err)
	}
}

// Data beyond what the guest has sent in order is not taken: the
// guest is told again what is expected, and the remote gets the bytes
// in order only.
func TestOutOfOrderDataGetsTheSameAcknowledgment(t *testing.T) {
	b, l := newPipes(), newLink()
	s := New(b, l.deliver)
	defer s.Close()
	g := newGuestConn(s, 40004)
	g.connect(t, l)
	remote := b.remote(t)

	g.sendAt(g.nxt+100, flagACK|flagPSH, nil, []byte("later"))
	if dup := next(t, l); dup.flags != flagACK || dup.ack != g.nxt || len(dup.payload) != 0 {
		t.Fatalf("answer to out-of-order data: flags %#x, ack %d; want an ACK of %d", dup.flags, dup.ack, g.nxt)
	}
	g.send(flagACK|flagPSH, []byte("first"))
	got := make([]byte, 5)
	if _, err := io.ReadFull(remote, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != "first" {
		t.Errorf("the remote got %q, want %q", got, "first")
	}
	if ack := next(t, l); ack.ack != g.nxt {
		t.Errorf("the in-order data is acknowledged to %d, want %d", ack.ack, g.nxt)
	}
}

// A segment of no connection is reset; without ACK, the reset
// acknowledges what the segment carried, its FIN included.
func TestSegmentOfNoConnectionIsReset(t *testing.T) {
	l := newLink()
	s := New(nowhere{}, l.deliver)
	defer s.Close()
	g := newGuestConn(s, 40005)
	g.sendAt(5000, flagFIN, nil, []byte("ab"))
	rst := next(t, l)
	if rst.flags != flagRST|flagACK || rst.ack != 5003 {
		t.Fatalf("answer: flags %#x, ack %d; want RST|ACK acknowledging 5003", rst.flags, rst.ack)
	}
}

// A SYN whose options end in one cut short keeps what came before it,
// here nothing: the stack sends segments of the default size of 536
// bytes.
func TestSYNWithAnOptionCutShortKeepsTheDefaultSegmentSize(t *testing.T) {
	b, l := newPipes(), newLink()
	s := New(b, l.deliver)
	defer s.Close()
	g := newGuestConn(s, 40006)
	g.sendAt(g.nxt, flagSYN, []byte{1, 1, 1, 2}, nil) // three NOPs, then MSS's kind alone
	g.nxt++
	synAck := next(t, l)
	if synAck.flags != flagSYN|flagACK {
		t.Fatalf("answer to SYN: flags %#x", synAck.flags)
	}
	g.rcv = synAck.seq + 1
	g.send(flagACK, nil)
	remote := b.remote(t)
	write(t, remote, string(bytes.Repeat([]byte("x"), 1200)))
	var sizes []int
	for got := 0; got < 1200; {
		seg := next(t, l)
		if len(seg.payload) == 0 {
			continue // the SYN-ACK again, had the ACK come late
		}
		sizes = append(sizes, len(seg.payload))
		got += len(seg.payload)
	}
	if len(sizes) != 3 || sizes[0] != 536 || sizes[1] != 536 || sizes[2] != 128 {
		t.Errorf("segment sizes %v, want [536 536 128]", sizes)
	}
}

// A remote that resets the connection resets the guest's.
func TestRemoteResetResetsTheGuest(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := ln.Close(); err != nil {
			t.Error(err)
		}
	})
	l := newLink()
	s := New(loopback{tcp: ln.Addr().String()}, l.deliver)
	defer s.Close()
	g := newGuestConn(s, 40007)
	g.connect(t, l)
	accepted, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	server, ok := accepted.(*net.TCPConn)
	if !ok {
		t.Fatalf("accepted a %T", accepted)
	}
	// Closing with a linger of zero resets the connection.
	if err := server.SetLinger(0); err != nil {
		t.Fatal(err)
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	if rst := next(t, l); rst.flags != flagRST|flagACK || rst.seq != g.rcv {
		t.Fatalf("after the remote's reset the guest got flags %#x at %d, want RST|ACK at %d", rst.flags, rst.seq, g.rcv)
	}
}

// When the remote has finished, the guest gets FIN; bytes the guest
// sends after that cannot be written to the remote, and the guest's
// connection is reset.
func TestGuestDataForARemoteThatHasEndedResetsTheConnection(t *testing.T) {
	b, l := newPipes(), newLink()
	s := New(b, l.deliver)
	defer s.Close()
	g := newGuestConn(s, 40008)
	g.connect(t, l)
	remote := b.remote(t)
	if err := remote.Close(); err != nil {
		t.Fatal(err)
	}
	fin := next(t, l)
	if fin.flags != flagFIN|flagACK || fin.seq != g.rcv {
		t.Fatalf("after the remote's end the guest got flags %#x at %d, want FIN|ACK at %d", fin.flags, fin.seq, g.rcv)
	}
	g.rcv++
	g.send(flagACK|flagPSH, []byte("late"))
	for {
		seg := next(t, l)
		if seg.flags&flagRST != 0 {
			break
		}
		if seg.flags != flagACK {
			t.Fatalf("the guest got flags %#x, want an ACK and then the reset", seg.flags)
		}
	}
}

// A reset of the guest while its bytes are being written to the remote
// ends the remote's connection: the remote reads part of the bytes, in
// order, and then the end.
func TestGuestResetEndsTheRemoteMidWrite(t *testing.T) {
	b, l := newPipes(), newLink()
	s := New(b, l.deliver)
	defer s.Close()
	g := newGuestConn(s, 40009)
	g.connect(t, l)
	remote := b.remote(t)
	const sent = "0123456789"
	g.send(flagACK|flagPSH, []byte(sent))
	// The pipe's write stays in progress until the remote has read all
	// of it.
	first := make([]byte, 1)
	if _, err := io.ReadFull(remote, first); err != nil {
		t.Fatal(err)
	}
	g.sendAt(g.nxt, flagRST, nil, nil)
	rest, err := io.ReadAll(remote)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(first) + string(rest); len(got) > len(sent) || got != sent[:len(got)] {
		t.Errorf("the remote read %q, want a beginning of %q", got, sent)
	}
}

// Close ends every connection: the remote sees its end. A second Close
// does nothing, and the closed stack takes no more frames.
func TestCloseEndsTheConnections(t *testing.T) {
	b, l := newPipes(), newLink()
	s := New(b, l.deliver)
	g := newGuestConn(s, 40010)
	g.connect(t, l)
	remote := b.remote(t)
	s.Close()
	if n, err := remote.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("the remote read %d bytes, %v after Close; want the connection's end", n, err)
	}
	s.Close()
	g.port++
	g.send(flagSYN, nil)
	s.mu.Lock()
	open := len(s.tcp)
	s.mu.Unlock()
	if open != 0 {
		t.Errorf("the closed stack holds %d connections", open)
	}
}

// A SYN-ACK the guest does not acknowledge is sent again.
func TestUnacknowledgedSYNACKIsSentAgain(t *testing.T) {
	b, l := newPipes(), newLink()
	s := New(b, l.deliver)
	defer s.Close()
	g := newGuestConn(s, 40011)
	first := g.open(t, l)
	b.remote(t)
	again := next(t, l)
	if again.flags != flagSYN|flagACK || again.seq != first.seq || again.ack != first.ack {
		t.Fatalf("after silence the guest got flags %#x, seq %d, ack %d; want the SYN-ACK again", again.flags, again.seq, again.ack)
	}
}

// Data the guest does not acknowledge is sent again from where the
// acknowledged data ends.
func TestUnacknowledgedDataIsSentAgain(t *testing.T) {
	b, l := newPipes(), newLink()
	s := New(b, l.deliver)
	defer s.Close()
	g := newGuestConn(s, 40012)
	g.connect(t, l)
	remote := b.remote(t)
	write(t, remote, "hello")
	first := next(t, l)
	again := next(t, l)
	if string(first.payload) != "hello" || again.seq != first.seq || string(again.payload) != "hello" {
		t.Fatalf("the guest got %q at %d, then %q at %d; want %q twice at the same place",
			first.payload, first.seq, again.payload, again.seq, "hello")
	}
}

// Bytes for a guest whose window is closed wait, and the stack probes
// the window until the guest opens it; then the bytes go.
func TestClosedWindowIsProbed(t *testing.T) {
	b, l := newPipes(), newLink()
	s := New(b, l.deliver)
	defer s.Close()
	g := newGuestConn(s, 40013)
	g.open(t, l)
	g.window = 0
	g.send(flagACK, nil)
	remote := b.remote(t)
	write(t, remote, "hello")
	probe := next(t, l)
	if probe.flags != flagACK || probe.seq != g.rcv-1 || len(probe.payload) != 0 {
		t.Fatalf("the guest got flags %#x at %d with %d bytes, want a probe at %d without data", probe.flags, probe.seq, len(probe.payload), g.rcv-1)
	}
	g.window = 65535
	g.send(flagACK, nil)
	if got := string(g.receive(t, l, 5)); got != "hello" {
		t.Errorf("after the window opened the guest got %q, want %q", got, "hello")
	}
}
