package netstack

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	stdnet "net"
	"strconv"
	"sync"
	"syscall"
	"time"
)

const (
	ephemeralPortMin = 49152
	ephemeralPortMax = 65535
	pipeBufCap       = 256 << 10
)

// DialContext opens a TCP connection from the host (or an external
// library) into a listening socket inside the guest over the virtual
// Ethernet link, analogous to gVisor's gonet.DialContext.
//
// network must be "tcp" or "tcp4". address is "host:port" where host is
// empty or the guest's IPv4 address (10.0.2.15).
func (s *Stack) DialContext(ctx context.Context, network, address string) (stdnet.Conn, error) {
	switch network {
	case "tcp", "tcp4":
	default:
		return nil, stdnet.UnknownNetworkError(network)
	}
	host, portStr, err := stdnet.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if host != "" && host != "10.0.2.15" {
		return nil, fmt.Errorf("netstack: cannot dial %q: guest address is 10.0.2.15", host)
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return nil, fmt.Errorf("netstack: invalid port %q", portStr)
	}
	dstPort := uint16(p)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	if len(s.tcp) >= maxConnections {
		s.mu.Unlock()
		return nil, errors.New("netstack: too many open connections")
	}
	srcPort, ok := s.allocEphemeral(dstPort)
	if !ok {
		s.mu.Unlock()
		return nil, errors.New("netstack: no ephemeral ports available")
	}
	key := flowKey{guestPort: dstPort, ip: gatewayIP, port: srcPort}
	localAddr := &stdnet.TCPAddr{IP: stdnet.IPv4(10, 0, 2, 2), Port: int(srcPort)}
	remoteAddr := &stdnet.TCPAddr{IP: stdnet.IPv4(10, 0, 2, 15), Port: int(dstPort)}
	client, server := newPipeConnPair(localAddr, remoteAddr)

	c := &tcpConn{
		stack:     s,
		key:       key,
		state:     tcpSynSent,
		iss:       rand.Uint32(),
		mss:       ownMSS,
		rcvWS:     4,
		rto:       retransmitTimeout,
		conn:      server,
		dialDone:  make(chan error, 1),
		readCond:  sync.NewCond(&s.mu),
		writeCond: sync.NewCond(&s.mu),
	}
	c.sndUna, c.sndNxt = c.iss, c.iss
	s.tcp[key] = c
	done := c.dialDone
	c.syn()
	s.mu.Unlock()

	select {
	case err := <-done:
		if err != nil {
			_ = client.Close() //nolint:errcheck // dial failed; closing the local end
			return nil, err
		}
		return client, nil
	case <-ctx.Done():
		s.mu.Lock()
		if c.state == tcpSynSent {
			c.reset()
		}
		s.mu.Unlock()
		_ = client.Close() //nolint:errcheck // dial canceled; closing the local end
		return nil, ctx.Err()
	}
}

// allocEphemeral picks an unused host source port for a connection to
// dstPort. s.mu is held.
func (s *Stack) allocEphemeral(dstPort uint16) (uint16, bool) {
	span := ephemeralPortMax - ephemeralPortMin + 1
	for range span {
		if s.ephemeral < ephemeralPortMin || s.ephemeral >= ephemeralPortMax {
			s.ephemeral = ephemeralPortMin
		} else {
			s.ephemeral++
		}
		key := flowKey{guestPort: dstPort, ip: gatewayIP, port: s.ephemeral}
		if _, used := s.tcp[key]; !used {
			return s.ephemeral, true
		}
	}
	return 0, false
}

// inputSynSent handles a segment arriving while waiting for the guest's
// SYN-ACK on a host-initiated DialContext. s.mu is held.
func (c *tcpConn) inputSynSent(flags byte, seq, ack uint32, window uint16, opts []byte) {
	if flags&flagRST != 0 {
		if flags&flagACK == 0 || ack == c.sndNxt {
			if c.dialDone != nil {
				c.dialDone <- syscall.ECONNREFUSED
				c.dialDone = nil
			}
			c.close()
		}
		return
	}
	if flags&(flagSYN|flagACK) != flagSYN|flagACK || ack != c.sndNxt {
		return
	}
	mss, wscale, scaled := 536, uint8(0), false
	for i := 0; i < len(opts); {
		kind := opts[i]
		if kind == 0 {
			break
		}
		if kind == 1 {
			i++
			continue
		}
		if i+1 >= len(opts) {
			break
		}
		size := int(opts[i+1])
		if kind == 2 && i+4 <= len(opts) {
			mss = int(binary.BigEndian.Uint16(opts[i+2:]))
		}
		if kind == 3 && i+3 <= len(opts) {
			wscale, scaled = min(opts[i+2], 14), true
		}
		i += max(2, size)
	}
	c.mss = max(mss, 64)
	c.sndWS = wscale
	if !scaled {
		c.rcvWS = 0
	}
	c.irs = seq
	c.rcvNxt = seq + 1
	c.sndUna = ack
	c.sndWL = ack + uint32(window)<<c.sndWS
	c.retries = 0
	c.rto = retransmitTimeout
	c.clearTimer()
	c.state = tcpEstablished
	c.sendBufPtr = sendBufPool.Get().(*[]byte)
	c.sendq.buf = *c.sendBufPtr
	c.ack()
	if c.dialDone != nil {
		c.dialDone <- nil
		c.dialDone = nil
	}
	go c.readRemote()
	go c.writeRemote()
}

// --- Buffered in-memory full-duplex net.Conn pair ---------------------------------

type pipeBuf struct {
	mu          sync.Mutex
	cond        *sync.Cond
	buf         []byte
	head, size  int
	writeClosed bool
	readClosed  bool
	readDL      time.Time
	writeDL     time.Time
}

func newPipeBuf() *pipeBuf {
	p := &pipeBuf{buf: make([]byte, pipeBufCap)}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *pipeBuf) read(dst []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.size == 0 && !p.writeClosed && !p.readClosed {
		if !p.readDL.IsZero() && !time.Now().Before(p.readDL) {
			return 0, osTimeoutError{}
		}
		var stop func() bool
		if !p.readDL.IsZero() {
			t := time.AfterFunc(time.Until(p.readDL), func() {
				p.mu.Lock()
				p.cond.Broadcast()
				p.mu.Unlock()
			})
			stop = t.Stop
		}
		p.cond.Wait()
		if stop != nil {
			stop()
		}
	}
	if p.size == 0 {
		if p.readClosed {
			return 0, stdnet.ErrClosed
		}
		return 0, io.EOF
	}
	n := min(len(dst), p.size)
	first := copy(dst[:n], p.buf[p.head:])
	if first < n {
		copy(dst[first:n], p.buf)
	}
	p.head = (p.head + n) % len(p.buf)
	p.size -= n
	p.cond.Broadcast()
	return n, nil
}

func (p *pipeBuf) write(src []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	written := 0
	for len(src) > 0 {
		for p.size == len(p.buf) && !p.writeClosed && !p.readClosed {
			if !p.writeDL.IsZero() && !time.Now().Before(p.writeDL) {
				return written, osTimeoutError{}
			}
			var stop func() bool
			if !p.writeDL.IsZero() {
				t := time.AfterFunc(time.Until(p.writeDL), func() {
					p.mu.Lock()
					p.cond.Broadcast()
					p.mu.Unlock()
				})
				stop = t.Stop
			}
			p.cond.Wait()
			if stop != nil {
				stop()
			}
		}
		if p.writeClosed || p.readClosed {
			return written, io.ErrClosedPipe
		}
		free := len(p.buf) - p.size
		n := min(len(src), free)
		tail := (p.head + p.size) % len(p.buf)
		first := copy(p.buf[tail:], src[:n])
		if first < n {
			copy(p.buf, src[first:n])
		}
		p.size += n
		src = src[n:]
		written += n
		p.cond.Broadcast()
	}
	return written, nil
}

func (p *pipeBuf) closeWrite() {
	p.mu.Lock()
	p.writeClosed = true
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *pipeBuf) closeRead() {
	p.mu.Lock()
	p.readClosed = true
	p.cond.Broadcast()
	p.mu.Unlock()
}

type pipeConn struct {
	rx, tx     *pipeBuf
	localAddr  stdnet.Addr
	remoteAddr stdnet.Addr
}

func newPipeConnPair(aAddr, bAddr stdnet.Addr) (*pipeConn, *pipeConn) {
	aToB := newPipeBuf()
	bToA := newPipeBuf()
	return &pipeConn{rx: bToA, tx: aToB, localAddr: aAddr, remoteAddr: bAddr},
		&pipeConn{rx: aToB, tx: bToA, localAddr: bAddr, remoteAddr: aAddr}
}

func (c *pipeConn) Read(p []byte) (int, error)  { return c.rx.read(p) }
func (c *pipeConn) Write(p []byte) (int, error) { return c.tx.write(p) }
func (c *pipeConn) CloseWrite() error           { c.tx.closeWrite(); return nil }
func (c *pipeConn) Close() error {
	c.tx.closeWrite()
	c.rx.closeRead()
	return nil
}
func (c *pipeConn) LocalAddr() stdnet.Addr  { return c.localAddr }
func (c *pipeConn) RemoteAddr() stdnet.Addr { return c.remoteAddr }
func (c *pipeConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)  //nolint:errcheck // SetReadDeadline always returns nil
	_ = c.SetWriteDeadline(t) //nolint:errcheck // SetWriteDeadline always returns nil
	return nil
}
func (c *pipeConn) SetReadDeadline(t time.Time) error {
	c.rx.mu.Lock()
	c.rx.readDL = t
	c.rx.cond.Broadcast()
	c.rx.mu.Unlock()
	return nil
}
func (c *pipeConn) SetWriteDeadline(t time.Time) error {
	c.tx.mu.Lock()
	c.tx.writeDL = t
	c.tx.cond.Broadcast()
	c.tx.mu.Unlock()
	return nil
}

type osTimeoutError struct{}

func (osTimeoutError) Error() string   { return "i/o timeout" }
func (osTimeoutError) Timeout() bool   { return true }
func (osTimeoutError) Temporary() bool { return true }
