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
	// sendRingCap is the fixed power-of-2 capacity of a connection's
	// send ring buffer.
	sendRingCap  = 2 << 20
	sendRingMask = sendRingCap - 1
	// sendBufferHigh is how many bytes from the remote wait for the
	// guest before the remote is no longer read.
	sendBufferHigh = sendRingCap
	// sendBufferLow is the watermark at which a paused reader resumes,
	// avoiding wake-up storms on every ACK.
	sendBufferLow = sendRingCap / 2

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
	tcpSynSent                     // host-initiated SYN sent to guest
	tcpSynReceived                 // SYN-ACK sent
	tcpEstablished
	tcpClosed
)

// Sequence numbers wrap: they are compared by their signed difference.
func seqDiff(a, b uint32) int32 { return int32(a - b) }

var sendBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, sendRingCap)
		return &b
	},
}

// sendRing is a single-producer (readRemote), single-consumer (stack mu)
// ring buffer of fixed power-of-2 capacity.
type sendRing struct {
	buf  []byte
	head int
	size int
}

func (r *sendRing) freeContiguous() []byte {
	free := len(r.buf) - r.size
	if free <= 0 {
		return nil
	}
	tail := (r.head + r.size) & sendRingMask
	end := min(len(r.buf), tail+free)
	return r.buf[tail:end]
}

func (r *sendRing) discard(n int) {
	r.head = (r.head + n) & sendRingMask
	r.size -= n
}

func (r *sendRing) copyAt(dst []byte, off int) {
	pos := (r.head + off) & sendRingMask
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
	readCond     *sync.Cond
	writeCond    *sync.Cond
	readWaiting  bool
	writeWaiting bool
	cancel       context.CancelFunc
	conn         Conn
	dialDone     chan error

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
	sendBufPtr          *[]byte
	reading             bool // true while readRemote is inside conn.Read
	remoteEOF           bool // the remote ended: FIN follows the data
	finSent             bool

	rto           time.Duration
	retries       int
	timer         *time.Timer
	timerActive   bool
	timerArmedAt  time.Time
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
			s.sendTCP(key, 0, c.rcvNxt, flagRST|flagACK, 0, nil, nil)
			return
		}
		s.tcp[key] = c
		ctx, cancel := context.WithCancel(s.ctx)
		c.cancel = cancel
		go c.dial(ctx, netip.AddrPortFrom(addr, dstPort))
		return
	}
	if c != nil {
		if c.state == tcpSynSent {
			c.inputSynSent(flags, seq, ack, window, seg[20:headerLen])
			return
		}
		c.input(flags, seq, ack, window, payload, borrowed)
		return
	}
	if flags&flagRST != 0 {
		return
	}
	// No such connection: reset.
	if flags&flagACK != 0 {
		s.sendTCP(key, ack, 0, flagRST, 0, nil, nil)
		return
	}
	next := seq + uint32(len(payload))
	if flags&flagFIN != 0 {
		next++
	}
	s.sendTCP(key, 0, next, flagRST|flagACK, 0, nil, nil)
}

// sendTCP sends the guest one segment of the connection key names.
// s.mu is held.
func (s *Stack) sendTCP(key flowKey, seq, ack uint32, flags byte, window uint16, opts, data []byte) {
	headerLen := 20 + len(opts)
	f, p := s.frame(s.guestMAC, key.ip, guestIP, protoTCP, headerLen+len(data))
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
	copy(p[headerLen:], data)
	binary.BigEndian.PutUint16(p[16:], transportSum(p, key.ip, guestIP, protoTCP))
	s.emit(f)
}

// sendTCPFromRing sends a segment whose payload is copied directly from
// ring starting at logical offset off. s.mu is held.
func (s *Stack) sendTCPFromRing(key flowKey, seq, ack uint32, flags byte, window uint16, opts []byte, ring *sendRing, off, size int) {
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
		s.sendTCP(c.key, 0, c.rcvNxt, flagRST|flagACK, 0, nil, nil)
		c.close()
		return
	}
	if tc, ok := conn.(interface{ SetReadBuffer(int) error }); ok {
		tc.SetReadBuffer(sendRingCap) //nolint:errcheck // best-effort hint to enlarge the host socket receive buffer
	}
	c.conn = conn
	c.sendBufPtr = sendBufPool.Get().(*[]byte)
	c.sendq.buf = *c.sendBufPtr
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
	if size > 0 {
		off := int(seqDiff(seq, c.sndUna))
		c.stack.sendTCPFromRing(c.key, seq, c.rcvNxt, flags, wnd, opts, &c.sendq, off, size)
		return
	}
	c.stack.sendTCP(c.key, seq, c.rcvNxt, flags, wnd, opts, nil)
}

func (c *tcpConn) ack() { c.send(flagACK, c.sndNxt, 0, nil) }

func (c *tcpConn) syn() {
	opts := []byte{2, 4, ownMSS >> 8, ownMSS & 0xff, 1, 3, 3, c.rcvWS}
	c.send(flagSYN, c.iss, 0, opts)
	c.sndNxt = c.iss + 1
	c.armTimer()
}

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
	now := time.Now()
	c.timerActive = true
	c.timerArmedAt = now
	c.timerDeadline = now.Add(c.rto)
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

func (c *tcpConn) resetTimer() {
	if c.timerActive && time.Since(c.timerArmedAt) < c.rto/4 {
		return
	}
	c.timerActive = false
	c.armTimer()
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
	case c.state == tcpSynSent:
		c.sndNxt = c.iss
		c.syn()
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

// releaseSendBuf returns the pooled ring buffer once the connection is
// closed and readRemote is not writing into it. s.mu is held.
func (c *tcpConn) releaseSendBuf() {
	if c.state == tcpClosed && !c.reading && c.sendBufPtr != nil {
		bp := c.sendBufPtr
		c.sendBufPtr = nil
		c.sendq.buf = nil
		c.sendq.head = 0
		c.sendq.size = 0
		sendBufPool.Put(bp)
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
	if c.readWaiting {
		c.readCond.Signal()
	}
	if c.writeWaiting {
		c.writeCond.Signal()
	}
	if c.dialDone != nil {
		select {
		case c.dialDone <- ErrClosed:
		default:
		}
		c.dialDone = nil
	}
	c.releaseSendBuf()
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
			if c.readWaiting && c.sendq.size <= sendBufferLow {
				c.readCond.Signal()
			}
		}
		c.sndUna = ack
		c.retries = 0
		c.rto = retransmitTimeout
		if c.sndUna != c.sndNxt {
			c.resetTimer()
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
		if c.writeWaiting {
			c.writeCond.Signal()
		}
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

// readRemote queues what the remote sends for the guest, and stops
// reading while the queue is full.
func (c *tcpConn) readRemote() {
	s := c.stack
	for {
		s.mu.Lock()
		for c.sendq.size >= sendBufferHigh && c.state != tcpClosed {
			c.readWaiting = true
			c.readCond.Wait()
			c.readWaiting = false
		}
		if c.state == tcpClosed {
			c.releaseSendBuf()
			s.mu.Unlock()
			return
		}
		dst := c.sendq.freeContiguous()
		c.reading = true
		s.mu.Unlock()

		n, err := c.conn.Read(dst)
		s.mu.Lock()
		c.reading = false
		if c.state == tcpClosed {
			c.releaseSendBuf()
			s.mu.Unlock()
			return
		}
		if n > 0 {
			c.sendq.size += n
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
			c.writeWaiting = true
			c.writeCond.Wait()
			c.writeWaiting = false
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
