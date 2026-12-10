package netstack

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"net/netip"
	"sync"
	"time"
)

const (
	flagFIN = 1
	flagSYN = 2
	flagRST = 4
	flagPSH = 8
	flagACK = 16

	// receiveBuffer is how many bytes from the guest wait for the
	// remote before the guest's window closes.
	receiveBuffer = 256 << 10
	// sendRingMinShift..sendRingMaxShift bound the power-of-2 ring
	// sizes a connection's send buffer grows through (64 KiB to 2 MiB).
	sendRingMinShift = 16
	sendRingMaxShift = 21
	sendRingMin      = 1 << sendRingMinShift
	sendRingMax      = 1 << sendRingMaxShift
	// readBufSize is the per-connection buffer readRemote reads into
	// before copying into sendq, so a blocked Read never pins a grown
	// ring buffer on an idle connection.
	readBufSize = 64 << 10
	// sendBufferLow is the watermark at which a paused reader at
	// sendRingMax resumes, avoiding wake-up storms on every ACK.
	sendBufferLow = sendRingMax / 2

	retransmitTimeout    = time.Second
	maxRetransmitTimeout = 8 * time.Second
	maxRetries           = 8

	// maxConnections bounds the guest's TCP connections, so that it
	// cannot use up the host's sockets; one more is reset.
	maxConnections = 1024
	// ownMSS is the segment size the guest is told to send.
	ownMSS = 1460
)

type tcpState uint8

const (
	tcpConnecting  tcpState = iota // the Backend is dialing
	tcpSynReceived                 // SYN-ACK sent
	tcpEstablished
	tcpClosed
)

// Sequence numbers wrap: they are compared by their signed difference.
func seqDiff(a, b uint32) int32 { return int32(a - b) }

var sendRingPools [sendRingMaxShift - sendRingMinShift + 1]sync.Pool

func init() {
	for i := range sendRingPools {
		size := 1 << (sendRingMinShift + i)
		sendRingPools[i] = sync.Pool{
			New: func() any {
				b := make([]byte, size)
				return &b
			},
		}
	}
}

func ringPoolIndex(size int) int {
	idx := 0
	for s := sendRingMin; s < size; s <<= 1 {
		idx++
	}
	return idx
}

// sendRing is a ring buffer whose capacity doubles from sendRingMin up
// to sendRingMax while the guest is behind and is released back to the
// pool as soon as it drains. All access is guarded by Stack.mu.
type sendRing struct {
	bp   *[]byte
	buf  []byte
	head int
	size int
}

func (r *sendRing) ensureMin() {
	if r.buf != nil {
		return
	}
	bp := sendRingPools[0].Get().(*[]byte)
	r.bp = bp
	r.buf = *bp
	r.head = 0
	r.size = 0
}

func (r *sendRing) grow() {
	oldCap := len(r.buf)
	newCap := oldCap * 2
	if newCap > sendRingMax {
		return
	}
	nbp := sendRingPools[ringPoolIndex(newCap)].Get().(*[]byte)
	nbuf := *nbp
	if r.size > 0 {
		r.copyAt(nbuf[:r.size], 0)
	}
	sendRingPools[ringPoolIndex(oldCap)].Put(r.bp)
	r.bp = nbp
	r.buf = nbuf
	r.head = 0
}

func (r *sendRing) release() {
	if r.bp == nil {
		return
	}
	sendRingPools[ringPoolIndex(len(r.buf))].Put(r.bp)
	r.bp = nil
	r.buf = nil
	r.head = 0
	r.size = 0
}

// write appends as many bytes of p as fit (growing the ring up to
// sendRingMax if needed) and returns the number of bytes written.
func (r *sendRing) write(p []byte) int {
	if len(p) == 0 {
		return 0
	}
	r.ensureMin()
	for len(r.buf)-r.size < len(p) && len(r.buf) < sendRingMax {
		r.grow()
	}
	free := len(r.buf) - r.size
	if free <= 0 {
		return 0
	}
	n := min(len(p), free)
	mask := len(r.buf) - 1
	tail := (r.head + r.size) & mask
	first := copy(r.buf[tail:], p[:n])
	if first < n {
		copy(r.buf, p[first:n])
	}
	r.size += n
	return n
}

func (r *sendRing) discard(n int) {
	r.size -= n
	if r.size == 0 {
		r.head = 0
		return
	}
	mask := len(r.buf) - 1
	r.head = (r.head + n) & mask
}

func (r *sendRing) copyAt(dst []byte, off int) {
	mask := len(r.buf) - 1
	pos := (r.head + off) & mask
	n := copy(dst, r.buf[pos:])
	if n < len(dst) {
		copy(dst[n:], r.buf)
	}
}

// tcpConn is one connection of the guest, terminated here and carried
// on by a Conn of the Backend. Everything is guarded by the stack's mu.
type tcpConn struct {
	stack *Stack
	key   flowKey
	state tcpState
	// readCond wakes readRemote; writeCond wakes writeRemote.
	readCond  *sync.Cond
	writeCond *sync.Cond
	cancel    context.CancelFunc
	conn      Conn

	// Receiving from the guest.
	irs     uint32 // the guest's initial sequence number
	rcvNxt  uint32
	rcvWS   uint8    // the shift of the window the guest is shown
	lastWnd int      // the window the guest last saw
	toHost  [][]byte // the guest's bytes the remote has not been written yet
	// buffered counts toHost and what is being written.
	buffered int
	guestFin bool

	// Sending to the guest: sendq holds the bytes from sndUna on, first
	// those in flight, then those not sent yet.
	iss, sndUna, sndNxt uint32
	sndWL               uint32 // the right edge of the guest's window
	sndWS               uint8
	mss                 int
	sendq               sendRing
	remoteEOF           bool // the remote ended: FIN follows the data
	finSent             bool

	rto           time.Duration
	retries       int
	timer         *time.Timer
	timerActive   bool
	timerDeadline time.Time
}

func (s *Stack) tcpInput(seg []byte, dst uint32, borrowed bool) {
	if len(seg) < 20 {
		return
	}
	headerLen := int(seg[12]>>4) * 4
	if headerLen < 20 || headerLen > len(seg) {
		return
	}
	srcPort := binary.BigEndian.Uint16(seg[0:])
	dstPort := binary.BigEndian.Uint16(seg[2:])
	seq := binary.BigEndian.Uint32(seg[4:])
	ack := binary.BigEndian.Uint32(seg[8:])
	flags := seg[13]
	window := binary.BigEndian.Uint16(seg[14:])
	payload := seg[headerLen:]
	key := flowKey{guestPort: srcPort, ip: dst, port: dstPort}
	c := s.tcp[key]

	if flags&(flagSYN|flagACK) == flagSYN {
		if c != nil && c.irs == seq {
			c.input(flags, seq, ack, window, payload, borrowed)
			return
		}
		if c != nil {
			c.close()
		}
		mss, wscale, scaled := 536, uint8(0), false
		for i := 20; i < headerLen; {
			kind := seg[i]
			if kind == 0 {
				break
			}
			if kind == 1 {
				i++
				continue
			}
			if i+1 >= headerLen {
				break
			}
			size := int(seg[i+1])
			if kind == 2 && i+4 <= headerLen {
				mss = int(binary.BigEndian.Uint16(seg[i+2:]))
			}
			if kind == 3 && i+3 <= headerLen {
				wscale, scaled = min(seg[i+2], 14), true
			}
			i += max(2, size)
		}
		c = &tcpConn{
			stack: s, key: key, state: tcpConnecting,
			irs: seq, rcvNxt: seq + 1,
			iss: rand.Uint32(), mss: max(mss, 64), sndWS: wscale,
			rto: retransmitTimeout,
		}
		if scaled {
			c.rcvWS = 4
		}
		c.readCond = sync.NewCond(&s.mu)
		c.writeCond = sync.NewCond(&s.mu)
		c.sndUna, c.sndNxt = c.iss, c.iss
		c.sndWL = c.iss + 1 + uint32(window)
		addr, ok := remote(dst)
		if !ok || len(s.tcp) >= maxConnections {
			s.sendTCP(key, 0, c.rcvNxt, flagRST|flagACK, 0, nil, nil, 0, 0)
			return
		}
		s.tcp[key] = c
		ctx, cancel := context.WithCancel(s.ctx)
		c.cancel = cancel
		go c.dial(ctx, netip.AddrPortFrom(addr, dstPort))
		return
	}
	if c != nil {
		c.input(flags, seq, ack, window, payload, borrowed)
		return
	}
	if flags&flagRST != 0 {
		return
	}
	// No such connection: reset.
	if flags&flagACK != 0 {
		s.sendTCP(key, ack, 0, flagRST, 0, nil, nil, 0, 0)
		return
	}
	next := seq + uint32(len(payload))
	if flags&flagFIN != 0 {
		next++
	}
	s.sendTCP(key, 0, next, flagRST|flagACK, 0, nil, nil, 0, 0)
}

// sendTCP sends the guest one segment of the connection key names,
// copying size payload bytes from ring starting at logical offset off.
// s.mu is held.
func (s *Stack) sendTCP(key flowKey, seq, ack uint32, flags byte, window uint16, opts []byte, ring *sendRing, off, size int) {
	headerLen := 20 + len(opts)
	f, p := s.frame(s.guestMAC, key.ip, guestIP, protoTCP, headerLen+size)
	binary.BigEndian.PutUint16(p[0:], key.port)
	binary.BigEndian.PutUint16(p[2:], key.guestPort)
	binary.BigEndian.PutUint32(p[4:], seq)
	if flags&flagACK != 0 {
		binary.BigEndian.PutUint32(p[8:], ack)
	} else {
		binary.BigEndian.PutUint32(p[8:], 0)
	}
	p[12] = byte(headerLen/4) << 4
	p[13] = flags
	binary.BigEndian.PutUint16(p[14:], window)
	p[16], p[17], p[18], p[19] = 0, 0, 0, 0
	copy(p[20:], opts)
	if size > 0 {
		ring.copyAt(p[headerLen:headerLen+size], off)
	}
	binary.BigEndian.PutUint16(p[16:], transportSum(p, key.ip, guestIP, protoTCP))
	s.emit(f)
}

// dial connects to the remote, then answers the guest's SYN.
func (c *tcpConn) dial(ctx context.Context, addr netip.AddrPort) {
	conn, err := c.stack.backend.DialTCP(ctx, addr)
	s := c.stack
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.state != tcpConnecting {
		if err == nil {
			conn.Close() //nolint:errcheck // the connection ended while dialing: no one is left to tell
		}
		return
	}
	if err != nil {
		// Refused, unreachable or denied: the guest's connect fails.
		s.sendTCP(c.key, 0, c.rcvNxt, flagRST|flagACK, 0, nil, nil, 0, 0)
		c.close()
		return
	}
	c.conn = conn
	c.state = tcpSynReceived
	c.synAck()
	go c.readRemote()
	go c.writeRemote()
}

func (c *tcpConn) window() uint16 {
	free := max(0, receiveBuffer-c.buffered)
	return uint16(min(free>>c.rcvWS, 0xffff))
}

// send sends one segment with len bytes of sendq from seq on.
func (c *tcpConn) send(flags byte, seq uint32, size int, opts []byte) {
	wnd := c.window()
	c.lastWnd = int(wnd) << c.rcvWS
	off := 0
	if size > 0 {
		off = int(seqDiff(seq, c.sndUna))
	}
	c.stack.sendTCP(c.key, seq, c.rcvNxt, flags, wnd, opts, &c.sendq, off, size)
}

func (c *tcpConn) ack() { c.send(flagACK, c.sndNxt, 0, nil) }

func (c *tcpConn) synAck() {
	opts := []byte{2, 4, ownMSS >> 8, ownMSS & 0xff}
	if c.sndWS != 0 || c.rcvWS != 0 {
		opts = append(opts, 1, 3, 3, c.rcvWS)
	}
	c.send(flagSYN|flagACK, c.iss, 0, opts)
	c.sndNxt = c.iss + 1
	c.armTimer()
}

// inFlight is how many bytes of sendq were sent and are not
// acknowledged.
func (c *tcpConn) inFlight() int {
	n := int(seqDiff(c.sndNxt, c.sndUna))
	if c.finSent {
		n--
	}
	return n
}

// flush sends what the guest's window allows, then FIN if it is due.
func (c *tcpConn) flush() {
	if c.state != tcpEstablished {
		return
	}
	s := c.stack
	prevBatch := s.batching
	s.batching = true
	sent := false
	for {
		unsent := c.sendq.size - c.inFlight()
		room := int(seqDiff(c.sndWL, c.sndNxt))
		if unsent <= 0 || room <= 0 || c.finSent {
			break
		}
		n := min(unsent, room, c.mss)
		flags := byte(flagACK)
		if n == unsent || n == room {
			flags |= flagPSH
		}
		c.send(flags, c.sndNxt, n, nil)
		c.sndNxt += uint32(n)
		sent = true
	}
	if c.remoteEOF && !c.finSent && c.inFlight() == c.sendq.size {
		c.send(flagFIN|flagACK, c.sndNxt, 0, nil)
		c.sndNxt++
		c.finSent = true
		sent = true
	}
	s.batching = prevBatch
	if !prevBatch {
		s.flushBatch()
	}
	if sent || (c.sendq.size > 0 && seqDiff(c.sndWL, c.sndNxt) <= 0) {
		c.armTimer()
	}
}

func (c *tcpConn) armTimer() {
	if c.timerActive {
		return
	}
	c.restartTimer()
}

// restartTimer starts or restarts the retransmission timer from now
// (RFC 6298 section 5.3) while reusing the connection's single Timer.
func (c *tcpConn) restartTimer() {
	c.timerActive = true
	c.timerDeadline = time.Now().Add(c.rto)
	if c.timer == nil {
		c.timer = time.AfterFunc(c.rto, func() {
			s := c.stack
			s.mu.Lock()
			defer s.mu.Unlock()
			if !c.timerActive || time.Now().Before(c.timerDeadline) {
				return
			}
			c.timerActive = false
			c.onTimer()
		})
		return
	}
	c.timer.Reset(c.rto)
}

func (c *tcpConn) clearTimer() {
	if c.timerActive {
		c.timerActive = false
		if c.timer != nil {
			c.timer.Stop()
		}
	}
}

func (c *tcpConn) onTimer() {
	if c.state == tcpClosed {
		return
	}
	c.retries++
	if c.retries > maxRetries {
		// The guest does not answer.
		c.send(flagRST|flagACK, c.sndNxt, 0, nil)
		c.close()
		return
	}
	c.rto = min(c.rto*2, maxRetransmitTimeout)
	switch {
	case c.state == tcpSynReceived:
		c.sndNxt = c.iss
		c.synAck()
	case seqDiff(c.sndNxt, c.sndUna) > 0:
		// Go back N. The link loses nothing; this happens only when
		// the guest dropped frames, under memory pressure.
		c.sndNxt = c.sndUna
		c.finSent = false
		c.flush()
	case c.sendq.size > 0:
		// A zero window probe: a segment outside the window makes the
		// guest acknowledge.
		c.send(flagACK, c.sndUna-1, 0, nil)
		c.armTimer()
	}
}

// close forgets the connection and ends its goroutines. It sends
// nothing.
func (c *tcpConn) close() {
	if c.state == tcpClosed {
		return
	}
	c.state = tcpClosed
	c.clearTimer()
	if c.stack.tcp[c.key] == c {
		delete(c.stack.tcp, c.key)
	}
	if c.cancel != nil {
		c.cancel()
	}
	if c.conn != nil {
		c.conn.Close() //nolint:errcheck // the connection has ended; nothing is left to tell
	}
	c.sendq.release()
	c.readCond.Signal()
	c.writeCond.Signal()
}

// reset ends the connection for both sides.
func (c *tcpConn) reset() {
	if c.state == tcpClosed {
		return
	}
	c.send(flagRST|flagACK, c.sndNxt, 0, nil)
	c.close()
}

// input takes one segment of the guest.
func (c *tcpConn) input(flags byte, seq, ack uint32, window uint16, payload []byte, borrowed bool) {
	if flags&flagRST != 0 {
		c.close()
		return
	}
	if flags&flagSYN != 0 {
		// A SYN again: answered again once there is an answer.
		if c.state == tcpSynReceived {
			c.sndNxt = c.iss
			c.clearTimer()
			c.synAck()
		}
		return
	}
	if flags&flagACK == 0 || c.state == tcpConnecting {
		return
	}

	if seqDiff(c.sndUna, ack) < 0 && seqDiff(ack, c.sndNxt) <= 0 {
		n := int(seqDiff(ack, c.sndUna))
		if c.state == tcpSynReceived {
			c.state = tcpEstablished
			n--
		}
		if c.finSent && ack == c.sndNxt {
			n--
		}
		if n > 0 {
			c.sendq.discard(n)
			if c.sendq.size == 0 {
				c.sendq.release()
			}
			if c.sendq.size <= sendBufferLow {
				c.readCond.Signal()
			}
		}
		c.sndUna = ack
		c.retries = 0
		c.rto = retransmitTimeout
		if c.sndUna != c.sndNxt {
			c.restartTimer()
		} else {
			c.clearTimer()
		}
	}
	if c.state == tcpSynReceived {
		// An ACK of anything but the SYN-ACK is answered with a reset at
		// its number, as RFC 9293 (3.10.7.4) has it; the handshake stays
		// where it was.
		c.send(flagRST, ack, 0, nil)
		return
	}
	if seqDiff(c.sndUna, ack) <= 0 {
		c.sndWL = ack + uint32(window)<<c.sndWS
	}
	if c.sndUna == c.sndNxt {
		c.retries = 0 // a window probe was answered
	}

	// Data and FIN, in order only: anything else gets the same
	// acknowledgment again.
	fin := flags&flagFIN != 0
	needAck := false
	if len(payload) > 0 || fin {
		skip := int(seqDiff(c.rcvNxt, seq))
		size := len(payload)
		if fin {
			size++
		}
		if skip < 0 || skip >= size {
			c.ack()
			return
		}
		data := payload[min(skip, len(payload)):]
		if len(data) > 0 && !c.guestFin {
			if borrowed {
				data = append([]byte(nil), data...)
			}
			c.toHost = append(c.toHost, data)
			c.buffered += len(data)
			c.rcvNxt += uint32(len(data))
		}
		if fin && !c.guestFin {
			c.guestFin = true
			c.rcvNxt++
		}
		c.writeCond.Signal()
		needAck = true
	}
	before := c.sndNxt
	c.flush()
	if needAck && c.sndNxt == before {
		c.ack()
	}
	c.finish()
}

// finish forgets a connection both sides have ended, once the guest
// has acknowledged everything and the remote was written everything.
func (c *tcpConn) finish() {
	if c.guestFin && c.finSent && c.sndUna == c.sndNxt && c.buffered == 0 {
		c.close()
	}
}

// readRemote queues what the remote sends for the guest, growing the
// ring up to sendRingMax while the guest is behind. Reading into its
// own buffer ensures a blocked Read never pins a grown ring while the
// connection is idle.
func (c *tcpConn) readRemote() {
	s := c.stack
	buf := make([]byte, readBufSize)
	for {
		n, err := c.conn.Read(buf)
		s.mu.Lock()
		if c.state == tcpClosed {
			s.mu.Unlock()
			return
		}
		for data := buf[:n]; len(data) > 0; {
			for c.sendq.size >= sendRingMax && c.state != tcpClosed {
				c.readCond.Wait()
			}
			if c.state == tcpClosed {
				s.mu.Unlock()
				return
			}
			wrote := c.sendq.write(data)
			data = data[wrote:]
			c.flush()
		}
		if errors.Is(err, io.EOF) {
			// The remote finished sending: the guest reads what came
			// and then the end.
			c.remoteEOF = true
			c.flush()
			s.mu.Unlock()
			return
		}
		if err != nil {
			c.reset()
			s.mu.Unlock()
			return
		}
		for c.sendq.size >= sendRingMax && c.state != tcpClosed {
			c.readCond.Wait()
		}
		s.mu.Unlock()
	}
}

// writeRemote writes the guest's bytes to the remote, and opens the
// guest's window again as they go.
func (c *tcpConn) writeRemote() {
	s := c.stack
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		for len(c.toHost) == 0 && !c.guestFin && c.state != tcpClosed {
			c.writeCond.Wait()
		}
		if c.state == tcpClosed {
			return
		}
		if len(c.toHost) == 0 {
			// The guest finished sending.
			if half, ok := c.conn.(interface{ CloseWrite() error }); ok {
				s.mu.Unlock()
				// A half-close that fails leaves the connection to end
				// as the remote ends it, which the reading sees.
				half.CloseWrite() //nolint:errcheck // see above
				s.mu.Lock()
			}
			return // the reading goes on until the remote ends too
		}
		batch := c.toHost
		c.toHost = nil
		s.mu.Unlock()
		written, failed := 0, false
		for _, b := range batch {
			if _, err := c.conn.Write(b); err != nil {
				failed = true
				break
			}
			written += len(b)
		}
		s.mu.Lock()
		if c.state == tcpClosed {
			return
		}
		if failed {
			c.reset()
			return
		}
		c.buffered -= written
		if c.state == tcpEstablished && c.lastWnd < receiveBuffer/2 {
			c.ack()
		}
		c.finish()
	}
}
