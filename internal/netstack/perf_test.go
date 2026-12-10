package netstack

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	stdnet "net"
	"net/netip"
	"sync"
	"testing"
	"time"
)

func TestSendRingWrapGrowAndRelease(t *testing.T) {
	var r sendRing
	// Fill, discard half, then write past the end to force wrap-around.
	half := sendRingMin / 2
	src := make([]byte, sendRingMin)
	for i := range src {
		src[i] = byte(i*7 + 3)
	}
	if n := r.write(src[:half+100]); n != half+100 {
		t.Fatalf("first write = %d, want %d", n, half+100)
	}
	if len(r.buf) != sendRingMin {
		t.Fatalf("initial cap = %d, want %d", len(r.buf), sendRingMin)
	}
	r.discard(half)

	// Writing half bytes wraps around index 0 without growing.
	wrappedData := make([]byte, half)
	for i := range wrappedData {
		wrappedData[i] = byte(i*13 + 5)
	}
	if n := r.write(wrappedData); n != half {
		t.Fatalf("wrapped write = %d, want %d", n, half)
	}
	if len(r.buf) != sendRingMin {
		t.Fatalf("cap after wrapped write = %d, want %d", len(r.buf), sendRingMin)
	}

	want := append(append([]byte(nil), src[half:half+100]...), wrappedData...)
	got := make([]byte, len(want))
	r.copyAt(got, 0)
	if !bytes.Equal(got, want) {
		t.Fatal("copyAt across wrap-around did not match expected bytes")
	}

	// Growing preserves wrapped contents in logical order and doubles capacity.
	r.grow()
	if len(r.buf) != sendRingMin*2 {
		t.Fatalf("grown cap = %d, want %d", len(r.buf), sendRingMin*2)
	}
	gotGrown := make([]byte, len(want))
	r.copyAt(gotGrown, 0)
	if !bytes.Equal(gotGrown, want) {
		t.Fatal("grow did not preserve wrapped contents")
	}

	// Discarding all bytes resets head to 0.
	r.discard(r.size)
	if r.size != 0 || r.head != 0 {
		t.Fatalf("after full discard: size=%d head=%d, want 0, 0", r.size, r.head)
	}

	// Grow up to sendRingMax and confirm grow is a no-op beyond it.
	for len(r.buf) < sendRingMax {
		r.grow()
	}
	if len(r.buf) != sendRingMax {
		t.Fatalf("max cap = %d, want %d", len(r.buf), sendRingMax)
	}
	r.grow()
	if len(r.buf) != sendRingMax {
		t.Fatalf("cap after extra grow = %d, want %d", len(r.buf), sendRingMax)
	}

	r.release()
	if r.buf != nil || r.bp != nil || r.size != 0 || r.head != 0 {
		t.Fatalf("release did not reset ring state: buf=%v bp=%v size=%d head=%d", r.buf != nil, r.bp != nil, r.size, r.head)
	}
}

// TestSendRingReleasedOnIdleKeepAlive verifies that after a bulk transfer
// grows the send ring, acknowledging all bytes releases the ring back to
// nil even while the remote connection remains open and idle.
func TestSendRingReleasedOnIdleKeepAlive(t *testing.T) {
	const (
		remoteIP   = 0xcb007103 // 203.0.113.3
		guestPort  = 40002
		remotePort = 80
		totalBytes = 16 << 20
	)
	remoteEnd, stackEnd := stdnet.Pipe()
	defer remoteEnd.Close() //nolint:errcheck // test pipe cleanup
	defer stackEnd.Close()  //nolint:errcheck // test pipe cleanup

	type segInfo struct {
		seq   uint32
		flags byte
		n     int
	}
	segs := make(chan segInfo, 4096)

	var s *Stack
	s = New(&mockTCPBackend{
		dial: func(context.Context, netip.AddrPort) (Conn, error) {
			return stackEnd, nil
		},
	}, func(frame []byte) {
		if len(frame) >= 54 && binary.BigEndian.Uint16(frame[12:]) == etherIPv4 && frame[23] == protoTCP {
			p := frame[34:]
			hdrLen := int(p[12]>>4) * 4
			segs <- segInfo{
				seq:   binary.BigEndian.Uint32(p[4:]),
				flags: p[13],
				n:     len(p) - hdrLen,
			}
		}
		s.Recycle(frame)
	})
	defer s.Close()

	// Complete TCP handshake.
	s.Input(buildGuestTCPFrame(remoteIP, guestPort, remotePort, 300, 0, flagSYN, 65535, nil))
	var serverISN uint32
	select {
	case seg := <-segs:
		if seg.flags&(flagSYN|flagACK) != flagSYN|flagACK {
			t.Fatalf("expected SYN-ACK, got flags %#x", seg.flags)
		}
		serverISN = seg.seq
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SYN-ACK")
	}
	nextAck := serverISN + 1
	s.Input(buildGuestTCPFrame(remoteIP, guestPort, remotePort, 301, nextAck, flagACK, 65535, nil))

	// Write 16 MiB from the remote and keep remoteEnd open afterward.
	writeDone := make(chan error, 1)
	go func() {
		chunk := make([]byte, 256<<10)
		rem := totalBytes
		for rem > 0 {
			n, err := remoteEnd.Write(chunk[:min(len(chunk), rem)])
			if err != nil {
				writeDone <- err
				return
			}
			rem -= n
		}
		writeDone <- nil
	}()

	// Acknowledge every segment until all 16 MiB have been received.
	received := 0
	for received < totalBytes {
		select {
		case seg := <-segs:
			if seg.n > 0 && seg.seq == nextAck {
				nextAck += uint32(seg.n)
				received += seg.n
				s.Input(buildGuestTCPFrame(remoteIP, guestPort, remotePort, 301, nextAck, flagACK, 65535, nil))
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out after receiving %d of %d bytes", received, totalBytes)
		}
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("remote write failed: %v", err)
	}

	// Connection stays open and idle: the send ring must already be released.
	key := flowKey{guestPort: guestPort, ip: remoteIP, port: remotePort}
	s.mu.Lock()
	c := s.tcp[key]
	ringBuf := c.sendq.buf
	ringSize := c.sendq.size
	s.mu.Unlock()
	if c == nil {
		t.Fatal("expected connection to remain open")
	}
	if ringSize != 0 || ringBuf != nil {
		t.Fatalf("idle keep-alive connection still holds ring: size=%d cap=%d", ringSize, len(ringBuf))
	}
}

func TestStackRecycle(t *testing.T) {
	s := New(nil, func([]byte) {})
	defer s.Close()

	// Pooled frames have capacity maxFrameSize; recycling and allocating
	// again must preserve clean IPv4/TCP headers.
	f1, _ := s.frame(guestHardwareAddr, gatewayIP, guestIP, protoTCP, 20)
	if cap(f1) != maxFrameSize {
		t.Fatalf("cap(f1) = %d, want %d", cap(f1), maxFrameSize)
	}
	// Poison header/payload bytes before recycling.
	for i := range f1 {
		f1[i] = 0xaa
	}
	s.Recycle(f1)
	// Non-pool capacity slices are ignored safely.
	s.Recycle(make([]byte, 64))

	f2, _ := s.frame(guestHardwareAddr, gatewayIP, guestIP, protoTCP, 20)
	if f2[14] != 0x45 || f2[15] != 0 {
		t.Fatalf("stale IPv4 header bytes after recycle: %x %x", f2[14], f2[15])
	}
	if got := fold(sum16(f2[14:34], 0)); got != 0 {
		t.Fatalf("IPv4 header checksum invalid after recycle: %#04x", got)
	}
	s.Recycle(f2)
}

type mockTCPBackend struct {
	dial func(ctx context.Context, addr netip.AddrPort) (Conn, error)
}

func (m *mockTCPBackend) Lookup(context.Context, string) ([]netip.Addr, error) {
	return nil, ErrNotFound
}
func (m *mockTCPBackend) DialTCP(ctx context.Context, addr netip.AddrPort) (Conn, error) {
	return m.dial(ctx, addr)
}
func (m *mockTCPBackend) DialUDP(context.Context, netip.AddrPort) (Conn, error) {
	return nil, ErrDenied
}

// buildGuestTCPFrame builds a minimal Ethernet+IPv4+TCP frame from the
// guest (10.0.2.15) to remoteIP.
func buildGuestTCPFrame(remoteIP uint32, srcPort, dstPort uint16, seq, ack uint32, flags byte, window uint16, payload []byte) []byte {
	tcpLen := 20 + len(payload)
	f := make([]byte, 34+tcpLen)
	copy(f[0:6], gatewayMAC[:])
	copy(f[6:12], guestHardwareAddr[:])
	binary.BigEndian.PutUint16(f[12:], etherIPv4)
	f[14] = 0x45
	binary.BigEndian.PutUint16(f[16:], uint16(20+tcpLen))
	f[22], f[23] = 64, protoTCP
	binary.BigEndian.PutUint32(f[26:], guestIP)
	binary.BigEndian.PutUint32(f[30:], remoteIP)
	binary.BigEndian.PutUint16(f[24:], fold(sum16(f[14:34], 0)))

	p := f[34:]
	binary.BigEndian.PutUint16(p[0:], srcPort)
	binary.BigEndian.PutUint16(p[2:], dstPort)
	binary.BigEndian.PutUint32(p[4:], seq)
	binary.BigEndian.PutUint32(p[8:], ack)
	p[12] = 5 << 4
	p[13] = flags
	binary.BigEndian.PutUint16(p[14:], window)
	copy(p[20:], payload)
	binary.BigEndian.PutUint16(p[16:], transportSum(p, guestIP, remoteIP, protoTCP))
	return f
}

// TestInputBorrowedCopiesPayload verifies that mutating a frame buffer
// immediately after InputBorrowed returns does not corrupt the bytes
// delivered to the backend.
func TestInputBorrowedCopiesPayload(t *testing.T) {
	const remoteIP = 0xcb007101 // 203.0.113.1
	backendRead, backendWrite := stdnet.Pipe()
	defer backendRead.Close()  //nolint:errcheck // test pipe cleanup
	defer backendWrite.Close() //nolint:errcheck // test pipe cleanup

	synAck := make(chan uint32, 1)
	s := New(&mockTCPBackend{
		dial: func(context.Context, netip.AddrPort) (Conn, error) {
			return backendWrite, nil
		},
	}, func(frame []byte) {
		if len(frame) >= 54 && binary.BigEndian.Uint16(frame[12:]) == etherIPv4 && frame[23] == protoTCP {
			p := frame[34:]
			if p[13]&(flagSYN|flagACK) == flagSYN|flagACK {
				select {
				case synAck <- binary.BigEndian.Uint32(p[4:]):
				default:
				}
			}
		}
	})
	defer s.Close()

	// Complete TCP handshake.
	s.InputBorrowed(buildGuestTCPFrame(remoteIP, 40000, 80, 100, 0, flagSYN, 65535, nil))
	var serverISN uint32
	select {
	case serverISN = <-synAck:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SYN-ACK")
	}
	s.InputBorrowed(buildGuestTCPFrame(remoteIP, 40000, 80, 101, serverISN+1, flagACK, 65535, nil))

	// Send payload via InputBorrowed and immediately clobber the buffer.
	want := []byte("borrowed-payload-must-stay-intact")
	frame := buildGuestTCPFrame(remoteIP, 40000, 80, 101, serverISN+1, flagACK|flagPSH, 65535, want)
	s.InputBorrowed(frame)
	for i := range frame {
		frame[i] = 0xff
	}

	got := make([]byte, len(want))
	if err := backendRead.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	if _, err := io.ReadFull(backendRead, got); err != nil {
		t.Fatalf("backend ReadFull: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("backend received %q, want %q", got, want)
	}
}

// TestSetBatchOutputBatchesTCPFlush verifies that SetBatchOutput
// receives multiple TCP segments from one flush in a single batch call.
func TestSetBatchOutputBatchesTCPFlush(t *testing.T) {
	const remoteIP = 0xcb007102 // 203.0.113.2
	clientConn, serverConn := stdnet.Pipe()
	defer clientConn.Close() //nolint:errcheck // test pipe cleanup
	defer serverConn.Close() //nolint:errcheck // test pipe cleanup

	synAck := make(chan uint32, 1)
	var mu sync.Mutex
	var batchSizes []int
	gotBatch := make(chan struct{}, 1)

	s := New(&mockTCPBackend{
		dial: func(context.Context, netip.AddrPort) (Conn, error) {
			return serverConn, nil
		},
	}, func(frame []byte) {
		if len(frame) >= 54 && binary.BigEndian.Uint16(frame[12:]) == etherIPv4 && frame[23] == protoTCP {
			p := frame[34:]
			if p[13]&(flagSYN|flagACK) == flagSYN|flagACK {
				select {
				case synAck <- binary.BigEndian.Uint32(p[4:]):
				default:
				}
			}
		}
	})
	defer s.Close()

	s.SetBatchOutput(func(frames [][]byte) {
		mu.Lock()
		batchSizes = append(batchSizes, len(frames))
		mu.Unlock()
		for _, f := range frames {
			s.Recycle(f)
		}
		if len(frames) > 1 {
			select {
			case gotBatch <- struct{}{}:
			default:
			}
		}
	})

	s.Input(buildGuestTCPFrame(remoteIP, 40001, 80, 200, 0, flagSYN, 65535, nil))
	var serverISN uint32
	select {
	case serverISN = <-synAck:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SYN-ACK")
	}
	s.Input(buildGuestTCPFrame(remoteIP, 40001, 80, 201, serverISN+1, flagACK, 65535, nil))

	// Write enough bytes to produce multiple MSS segments in one flush.
	if _, err := clientConn.Write(bytes.Repeat([]byte("a"), 4096)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	select {
	case <-gotBatch:
	case <-time.After(2 * time.Second):
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("expected a multi-frame batch, got batch sizes %v", batchSizes)
	}
}
