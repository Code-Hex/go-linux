package vsock

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

const testGuestCID = 3

// guest is the guest's end of the protocol as a test drives it: it
// records the host's packets and sends the ones the test asks for.
type guest struct {
	t    *testing.T
	host *Host

	mu      sync.Mutex
	packets []packet
	arrived chan struct{}
}

type packet struct {
	header  header
	payload []byte
}

func newGuest(t *testing.T) *guest {
	g := &guest{t: t, arrived: make(chan struct{}, 1)}
	g.host = NewHost(func(pkt []byte) {
		g.mu.Lock()
		g.packets = append(g.packets, packet{decodeHeader(pkt), append([]byte(nil), pkt[HeaderSize:]...)})
		g.mu.Unlock()
		select {
		case g.arrived <- struct{}{}:
		default:
		}
	})
	g.host.GuestReady(testGuestCID, HeaderSize+1024)
	return g
}

// next waits for the host's next packet.
func (g *guest) next() packet {
	g.t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		g.mu.Lock()
		if len(g.packets) > 0 {
			p := g.packets[0]
			g.packets = g.packets[1:]
			g.mu.Unlock()
			return p
		}
		g.mu.Unlock()
		select {
		case <-g.arrived:
		case <-deadline:
			g.t.Fatal("the host sent no packet")
		}
	}
}

// expect waits for the host's next packet and checks its operation.
func (g *guest) expect(op uint16) packet {
	g.t.Helper()
	p := g.next()
	if p.header.op != op {
		g.t.Fatalf("the host sent op %d, want %d", p.header.op, op)
	}
	return p
}

// send hands the host one packet of the connection the host opened with
// the request req.
func (g *guest) send(req packet, op uint16, flags, bufAlloc, fwdCnt uint32, payload []byte) {
	g.host.HandlePacket(encodePacket(header{
		srcCID: testGuestCID, dstCID: HostCID,
		srcPort: req.header.dstPort, dstPort: req.header.srcPort,
		typ: typeStream, op: op, flags: flags, bufAlloc: bufAlloc, fwdCnt: fwdCnt,
	}, payload))
}

// dial has the host connect to port and the guest accept with the given
// receive buffer.
func (g *guest) dial(port, bufAlloc uint32) (*Conn, packet) {
	g.t.Helper()
	type result struct {
		conn *Conn
		err  error
	}
	done := make(chan result, 1)
	go func() {
		c, err := g.host.Dial(context.Background(), port)
		done <- result{c, err}
	}()
	req := g.expect(opRequest)
	if req.header.dstPort != port || req.header.srcCID != HostCID || req.header.dstCID != testGuestCID {
		g.t.Fatalf("request header %+v", req.header)
	}
	g.send(req, opResponse, 0, bufAlloc, 0, nil)
	r := <-done
	if r.err != nil {
		g.t.Fatalf("dial: %v", r.err)
	}
	return r.conn, req
}

func TestDialIsRefusedByAReset(t *testing.T) {
	g := newGuest(t)
	done := make(chan error, 1)
	go func() {
		_, err := g.host.Dial(context.Background(), 7)
		done <- err
	}()
	req := g.expect(opRequest)
	g.send(req, opReset, 0, 0, 0, nil)
	if err := <-done; !errors.Is(err, ErrRefused) {
		t.Fatalf("dial = %v, want ErrRefused", err)
	}
}

func TestDialWaitsForTheDriverAndHonorsItsContext(t *testing.T) {
	host := NewHost(func([]byte) {})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := host.Dial(ctx, 7); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("dial before the driver is up = %v, want a deadline error", err)
	}
}

// A host closed before the driver came up refuses a Dial that waits for
// the driver, and one made after.
func TestCloseBeforeTheDriverRefusesDial(t *testing.T) {
	h := NewHost(func([]byte) {})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	waiting := make(chan error, 1)
	go func() {
		_, err := h.Dial(ctx, 7)
		waiting <- err
	}()
	h.Close()
	h.Close()
	if err := <-waiting; !errors.Is(err, ErrClosed) {
		t.Errorf("a Dial waiting when the host closed: %v, want ErrClosed", err)
	}
	if _, err := h.Dial(ctx, 7); !errors.Is(err, ErrClosed) {
		t.Errorf("a Dial after the close: %v, want ErrClosed", err)
	}
	// The driver that comes up after the close changes nothing.
	h.GuestReady(3, 4096)
	if _, err := h.Dial(ctx, 7); !errors.Is(err, ErrClosed) {
		t.Errorf("a Dial after the close and the driver: %v, want ErrClosed", err)
	}
}

func TestDataFlowsBothWaysWithinCredit(t *testing.T) {
	g := newGuest(t)
	// The guest takes 10 bytes at a time.
	conn, req := g.dial(7, 10)

	written := make(chan error, 1)
	go func() {
		_, err := conn.Write([]byte("0123456789abcdefghij"))
		written <- err
	}()
	first := g.expect(opReadWrite)
	if string(first.payload) != "0123456789" {
		t.Fatalf("first packet %q, want the 10 bytes of credit", first.payload)
	}
	// Without credit the host asks for the guest's counters and waits.
	g.expect(opCreditRequest)
	select {
	case err := <-written:
		t.Fatalf("write finished without credit: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	g.send(req, opCreditUpdate, 0, 10, 10, nil)
	second := g.expect(opReadWrite)
	if string(second.payload) != "abcdefghij" {
		t.Fatalf("second packet %q", second.payload)
	}
	if err := <-written; err != nil {
		t.Fatalf("write: %v", err)
	}

	g.send(req, opReadWrite, 0, 10, 20, []byte("hello "))
	g.send(req, opReadWrite, 0, 10, 20, []byte("host"))
	g.send(req, opShutdown, shutdownSend, 10, 20, nil)
	got, err := io.ReadAll(conn)
	if err != nil || string(got) != "hello host" {
		t.Fatalf("read %q, %v; want %q then end of file", got, err, "hello host")
	}
}

func TestPacketsStayWithinTheDriversMaximum(t *testing.T) {
	g := newGuest(t)
	conn, _ := g.dial(7, 1<<20)
	data := bytes.Repeat([]byte{'x'}, 3000)
	wrote := make(chan error, 1)
	go func() {
		_, err := conn.Write(data)
		wrote <- err
	}()
	var got []byte
	for len(got) < len(data) {
		p := g.expect(opReadWrite)
		if len(p.payload) > 1024 {
			t.Fatalf("a packet carries %d bytes, the driver takes 1024", len(p.payload))
		}
		got = append(got, p.payload...)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("the packets do not add up to what was written")
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
}

func TestReaderGrantsCreditAsItReads(t *testing.T) {
	g := newGuest(t)
	conn, req := g.dial(7, 1<<20)
	chunk := bytes.Repeat([]byte{'y'}, receiveWindow/4)
	g.send(req, opReadWrite, 0, 1<<20, 0, chunk)
	if _, err := io.ReadFull(conn, make([]byte, len(chunk))); err != nil {
		t.Fatal(err)
	}
	update := g.expect(opCreditUpdate)
	if update.header.fwdCnt != uint32(len(chunk)) || update.header.bufAlloc != receiveWindow {
		t.Fatalf("credit update %+v, want fwd_cnt %d of a %d window", update.header, len(chunk), receiveWindow)
	}
}

func TestDataBeyondTheWindowResetsTheConnection(t *testing.T) {
	g := newGuest(t)
	conn, req := g.dial(7, 1<<20)
	g.send(req, opReadWrite, 0, 1<<20, 0, make([]byte, receiveWindow))
	g.send(req, opReadWrite, 0, 1<<20, 0, []byte{1})
	g.expect(opReset)
	if _, err := conn.Write([]byte("x")); !errors.Is(err, ErrReset) {
		t.Fatalf("write after the reset = %v, want ErrReset", err)
	}
}

func TestGuestResetEndsReadsAndWrites(t *testing.T) {
	g := newGuest(t)
	conn, req := g.dial(7, 100)
	g.send(req, opReset, 0, 0, 0, nil)
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, ErrReset) {
		t.Errorf("read = %v, want ErrReset", err)
	}
	if _, err := conn.Write([]byte("x")); !errors.Is(err, ErrReset) {
		t.Errorf("write = %v, want ErrReset", err)
	}
}

func TestGuestCloseKeepsItsDataReadable(t *testing.T) {
	g := newGuest(t)
	conn, req := g.dial(7, 100)
	g.send(req, opReadWrite, 0, 100, 0, []byte("last words"))
	g.send(req, opShutdown, shutdownReceive|shutdownSend, 100, 0, nil)
	// The host completes the guest's close with a reset.
	g.expect(opReset)
	got, err := io.ReadAll(conn)
	if err != nil || string(got) != "last words" {
		t.Fatalf("read %q, %v", got, err)
	}
	if _, err := conn.Write([]byte("x")); !errors.Is(err, ErrPeerClosedReceive) {
		t.Errorf("write to a closed peer = %v, want ErrPeerClosedReceive", err)
	}
}

func TestCloseShutsDownAndUnblocksAReader(t *testing.T) {
	g := newGuest(t)
	conn, req := g.dial(7, 100)
	read := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 1))
		read <- err
	}()
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if p := g.expect(opShutdown); p.header.flags != shutdownSend {
		t.Fatalf("CloseWrite sent flags %d", p.header.flags)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if p := g.expect(opShutdown); p.header.flags != shutdownReceive|shutdownSend {
		t.Fatalf("Close sent flags %d", p.header.flags)
	}
	if err := <-read; !errors.Is(err, ErrClosed) {
		t.Errorf("blocked read after Close = %v, want ErrClosed", err)
	}
	g.send(req, opReset, 0, 0, 0, nil)
	if err := conn.Close(); !errors.Is(err, ErrClosed) {
		t.Errorf("second Close = %v, want ErrClosed", err)
	}
}

func TestPacketForAnUnknownConnectionIsReset(t *testing.T) {
	g := newGuest(t)
	g.host.HandlePacket(encodePacket(header{
		srcCID: testGuestCID, dstCID: HostCID, srcPort: 1234, dstPort: 564,
		typ: typeStream, op: opRequest,
	}, nil))
	rst := g.expect(opReset)
	if rst.header.srcPort != 564 || rst.header.dstPort != 1234 {
		t.Fatalf("reset header %+v", rst.header)
	}
	// A reset is never answered.
	g.host.HandlePacket(encodePacket(header{
		srcCID: testGuestCID, dstCID: HostCID, srcPort: 1234, dstPort: 564,
		typ: typeStream, op: opReset,
	}, nil))
	g.host.HandlePacket([]byte{1, 2, 3}) // shorter than a header: dropped
	g.mu.Lock()
	n := len(g.packets)
	g.mu.Unlock()
	if n != 0 {
		t.Fatalf("the host answered a reset or a malformed packet with %d packets", n)
	}
}

func TestHostCloseEndsConnectionsAndDials(t *testing.T) {
	g := newGuest(t)
	conn, _ := g.dial(7, 100)
	g.host.Close()
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, ErrClosed) {
		t.Errorf("read after the host closed = %v, want ErrClosed", err)
	}
	if _, err := g.host.Dial(context.Background(), 7); !errors.Is(err, ErrClosed) {
		t.Errorf("dial after the host closed = %v, want ErrClosed", err)
	}
}

func TestListenAcceptsTheGuestsConnection(t *testing.T) {
	g := newGuest(t)
	accepted := make(chan *Conn, 1)
	stop, err := g.host.Listen(564, func(c *Conn) { accepted <- c })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.host.Listen(564, func(*Conn) {}); !errors.Is(err, ErrPortInUse) {
		t.Fatalf("second Listen = %v, want ErrPortInUse", err)
	}
	g.host.HandlePacket(encodePacket(header{
		srcCID: testGuestCID, dstCID: HostCID, srcPort: 1234, dstPort: 564,
		typ: typeStream, op: opRequest, bufAlloc: 100,
	}, nil))
	resp := g.expect(opResponse)
	if resp.header.srcPort != 564 || resp.header.dstPort != 1234 || resp.header.dstCID != testGuestCID {
		t.Fatalf("response header %+v", resp.header)
	}
	conn := <-accepted
	// The request and its answer stand for the host's Dial: req names
	// the connection from the host's side.
	req := packet{header: header{srcPort: 564, dstPort: 1234}}
	g.send(req, opReadWrite, 0, 100, 0, []byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("read %q, %v", buf, err)
	}
	if _, err := conn.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	if p := g.expect(opReadWrite); string(p.payload) != "pong" {
		t.Fatalf("payload %q", p.payload)
	}
	conn.Reset()
	g.expect(opReset)

	stop()
	g.host.HandlePacket(encodePacket(header{
		srcCID: testGuestCID, dstCID: HostCID, srcPort: 1235, dstPort: 564,
		typ: typeStream, op: opRequest,
	}, nil))
	g.expect(opReset)
}
