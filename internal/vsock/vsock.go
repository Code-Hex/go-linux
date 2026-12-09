// Package vsock is the host's end of AF_VSOCK between the host and the
// guest: connections, credit flow control, shutdown and reset, over the
// packets of virtio-vsock (a 44-byte header, then the payload). It knows
// nothing about the kernel: it is given the guest's packets and a
// function that queues a packet for the guest.
//
// Only stream sockets exist. The host is CID 2; the guest's CID is what
// the kernel announces.
package vsock

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// HostCID is the host's address (VMADDR_CID_HOST).
const HostCID = 2

// HeaderSize is the size of a packet's header (struct virtio_vsock_hdr).
const HeaderSize = 44

const (
	typeStream = 1

	opRequest       = 1
	opResponse      = 2
	opReset         = 3
	opShutdown      = 4
	opReadWrite     = 5
	opCreditUpdate  = 6
	opCreditRequest = 7

	shutdownReceive = 1
	shutdownSend    = 2

	// receiveWindow is how many bytes of a connection the host buffers
	// for its reader: the credit the guest is given.
	receiveWindow = 256 << 10
	// defaultMaxPayload bounds a packet's payload until the kernel has
	// said how large a packet it takes.
	defaultMaxPayload = 4096
	maxPayloadLimit   = 64 << 10
	// firstHostPort is where the host's own ports for Dial start.
	firstHostPort = 49152
	// closeTimeout is how long the guest gets to answer a full shutdown
	// with a reset before the host forgets the connection (Linux's
	// VSOCK_CLOSE_TIMEOUT).
	closeTimeout = 8 * time.Second
	// creditRetry is how often a writer without credit asks the guest
	// for its counters again.
	creditRetry = 500 * time.Millisecond
)

// Errors of a connection.
var (
	// ErrRefused reports a Dial the guest answered with a reset: nothing
	// listens on the port.
	ErrRefused = errors.New("vsock: connection refused")
	// ErrReset reports a connection the guest reset.
	ErrReset = errors.New("vsock: connection reset")
	// ErrClosed reports use of a connection or host that was closed.
	ErrClosed = errors.New("vsock: closed")
	// ErrPeerClosedReceive reports a write to a connection whose peer
	// receives no more.
	ErrPeerClosedReceive = errors.New("vsock: peer closed its receiving side")
)

// header is a decoded packet header.
type header struct {
	srcCID, dstCID   uint64
	srcPort, dstPort uint32
	length           uint32
	typ, op          uint16
	flags            uint32
	bufAlloc, fwdCnt uint32
}

func decodeHeader(pkt []byte) header {
	return header{
		srcCID:   binary.LittleEndian.Uint64(pkt[0:]),
		dstCID:   binary.LittleEndian.Uint64(pkt[8:]),
		srcPort:  binary.LittleEndian.Uint32(pkt[16:]),
		dstPort:  binary.LittleEndian.Uint32(pkt[20:]),
		length:   binary.LittleEndian.Uint32(pkt[24:]),
		typ:      binary.LittleEndian.Uint16(pkt[28:]),
		op:       binary.LittleEndian.Uint16(pkt[30:]),
		flags:    binary.LittleEndian.Uint32(pkt[32:]),
		bufAlloc: binary.LittleEndian.Uint32(pkt[36:]),
		fwdCnt:   binary.LittleEndian.Uint32(pkt[40:]),
	}
}

func encodePacket(h header, payload []byte) []byte {
	pkt := make([]byte, HeaderSize+len(payload))
	binary.LittleEndian.PutUint64(pkt[0:], h.srcCID)
	binary.LittleEndian.PutUint64(pkt[8:], h.dstCID)
	binary.LittleEndian.PutUint32(pkt[16:], h.srcPort)
	binary.LittleEndian.PutUint32(pkt[20:], h.dstPort)
	binary.LittleEndian.PutUint32(pkt[24:], uint32(len(payload)))
	binary.LittleEndian.PutUint16(pkt[28:], h.typ)
	binary.LittleEndian.PutUint16(pkt[30:], h.op)
	binary.LittleEndian.PutUint32(pkt[32:], h.flags)
	binary.LittleEndian.PutUint32(pkt[36:], h.bufAlloc)
	binary.LittleEndian.PutUint32(pkt[40:], h.fwdCnt)
	copy(pkt[HeaderSize:], payload)
	return pkt
}

// connKey names a connection by its two ports.
type connKey struct {
	hostPort, guestPort uint32
}

// Host is the host's end of the protocol. Its methods may be called
// from any goroutine.
type Host struct {
	// deliver queues a packet for the guest. It must not block and must
	// not call back into the Host.
	deliver func(pkt []byte)

	mu       sync.Mutex
	guestCID uint64
	ready    bool // the kernel's driver has announced itself
	// readyCh is closed once the driver has announced itself, or the
	// host has closed before it did: what Dial waits for.
	readyCh    chan struct{}
	maxPayload int
	conns      map[connKey]*Conn
	listeners  map[uint32]func(*Conn)
	nextPort   uint32
	closed     bool
}

// NewHost makes a host that hands its packets for the guest to deliver.
func NewHost(deliver func(pkt []byte)) *Host {
	return &Host{
		deliver:    deliver,
		readyCh:    make(chan struct{}),
		maxPayload: defaultMaxPayload,
		conns:      map[connKey]*Conn{},
		listeners:  map[uint32]func(*Conn){},
		nextPort:   firstHostPort,
	}
}

// GuestReady records what the kernel's driver announced at its start:
// the guest's CID and the largest packet (header included) it takes.
func (h *Host) GuestReady(guestCID uint64, maxPacket int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.guestCID = guestCID
	if payload := maxPacket - HeaderSize; payload > 0 {
		h.maxPayload = min(payload, maxPayloadLimit)
	}
	if !h.ready {
		h.ready = true
		if !h.closed {
			close(h.readyCh)
		}
	}
}

// Announced returns what GuestReady recorded, in its terms, and whether
// it was called.
func (h *Host) Announced() (guestCID uint64, maxPacket int, ready bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.guestCID, h.maxPayload + HeaderSize, h.ready
}

// Close resets every connection and refuses new ones.
func (h *Host) Close() {
	h.mu.Lock()
	conns := make([]*Conn, 0, len(h.conns))
	for _, c := range h.conns {
		conns = append(conns, c)
	}
	h.conns = map[connKey]*Conn{}
	h.listeners = map[uint32]func(*Conn){}
	if !h.ready && !h.closed {
		// A Dial that waits for the driver learns of the close.
		close(h.readyCh)
	}
	h.closed = true
	h.mu.Unlock()
	for _, c := range conns {
		c.mu.Lock()
		c.fail(ErrClosed)
		c.mu.Unlock()
	}
}

// Dial connects to a port the guest listens on. It waits for the
// kernel's driver to come up, for the guest's answer, or for ctx. A
// host that is closed, before the driver came up or after, refuses it.
func (h *Host) Dial(ctx context.Context, guestPort uint32) (*Conn, error) {
	select {
	case <-h.readyCh:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, ErrClosed
	}
	c := &Conn{host: h, guestCID: h.guestCID, maxPayload: h.maxPayload}
	c.cond = sync.NewCond(&c.mu)
	c.established = make(chan struct{})
	for {
		c.key = connKey{hostPort: h.nextPort, guestPort: guestPort}
		h.nextPort++
		if h.nextPort < firstHostPort {
			h.nextPort = firstHostPort
		}
		if _, taken := h.conns[c.key]; !taken {
			break
		}
	}
	h.conns[c.key] = c
	h.mu.Unlock()

	c.mu.Lock()
	c.send(opRequest, 0, nil)
	c.mu.Unlock()

	select {
	case <-c.established:
		c.mu.Lock()
		err := c.err
		c.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return c, nil
	case <-ctx.Done():
		c.mu.Lock()
		c.send(opReset, 0, nil)
		c.fail(ctx.Err())
		c.mu.Unlock()
		h.forget(c)
		return nil, ctx.Err()
	}
}

// ErrPortInUse reports a Listen on a port that is listened on already.
var ErrPortInUse = errors.New("vsock: port in use")

// Listen takes the guest's connections to a host port: accept is called
// with each one, on its own goroutine. The returned function stops
// listening; connections already accepted stay.
func (h *Host) Listen(port uint32, accept func(*Conn)) (stop func(), err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, ErrClosed
	}
	if _, taken := h.listeners[port]; taken {
		return nil, ErrPortInUse
	}
	h.listeners[port] = accept
	return func() {
		h.mu.Lock()
		delete(h.listeners, port)
		h.mu.Unlock()
	}, nil
}

func (h *Host) forget(c *Conn) {
	h.mu.Lock()
	if h.conns[c.key] == c {
		delete(h.conns, c.key)
	}
	h.mu.Unlock()
}

// HandlePacket takes one packet the guest sent. It does not block and
// does not keep pkt.
func (h *Host) HandlePacket(pkt []byte) {
	if len(pkt) < HeaderSize {
		return
	}
	hdr := decodeHeader(pkt)
	payload := pkt[HeaderSize:]
	if uint64(hdr.length) > uint64(len(payload)) {
		return
	}
	payload = payload[:hdr.length]

	h.mu.Lock()
	key := connKey{hostPort: hdr.dstPort, guestPort: hdr.srcPort}
	c := h.conns[key]
	guestCID := h.guestCID
	if accept := h.listeners[hdr.dstPort]; c == nil && accept != nil && hdr.typ == typeStream && hdr.op == opRequest {
		// The guest connects to a port the host listens on.
		c = &Conn{
			host: h, key: key, guestCID: hdr.srcCID, maxPayload: h.maxPayload,
			established: make(chan struct{}), connected: true,
			peerBufAlloc: hdr.bufAlloc, peerFwdCnt: hdr.fwdCnt,
		}
		c.cond = sync.NewCond(&c.mu)
		close(c.established)
		h.conns[key] = c
		h.mu.Unlock()
		c.mu.Lock()
		c.send(opResponse, 0, nil)
		c.mu.Unlock()
		go accept(c)
		return
	}
	h.mu.Unlock()

	if c == nil || hdr.typ != typeStream {
		// Nothing here has that connection: a reset tells the guest,
		// unless its packet was one.
		if hdr.op != opReset {
			h.deliver(encodePacket(header{
				srcCID: HostCID, dstCID: guestCID,
				srcPort: hdr.dstPort, dstPort: hdr.srcPort,
				typ: hdr.typ, op: opReset,
			}, nil))
		}
		return
	}
	if c.handle(hdr, payload) {
		h.forget(c)
	}
}

// Conn is one stream connection with the guest. Read, Write and the
// closing methods may be called from different goroutines.
type Conn struct {
	host       *Host
	key        connKey
	guestCID   uint64
	maxPayload int

	mu   sync.Mutex
	cond *sync.Cond
	// established is closed when the guest answered the request, with
	// err set when it refused.
	established chan struct{}
	connected   bool
	err         error // why the connection ended; nil while it lives

	// Receiving: rx holds what the guest sent and Read has not taken.
	rx           []byte
	fwdCnt       uint32 // bytes Read has taken
	fwdCntSent   uint32 // fwdCnt as the guest last saw it
	peerSendDone bool   // the guest sends no more

	// Sending: the guest's credit.
	txCnt        uint32
	peerBufAlloc uint32
	peerFwdCnt   uint32
	peerRecvDone bool // the guest receives no more
	sendDone     bool // CloseWrite was called
	closed       bool // Close was called

	// The times after which Read and Write give up waiting, zero for
	// never, each with the timer that wakes the waiting at its time.
	readDeadline, writeDeadline deadline
}

// deadline is a time after which an operation of a connection gives up
// waiting.
type deadline struct {
	at    time.Time
	timer *time.Timer
}

// passed reports whether the deadline is set and over.
func (d *deadline) passed() bool { return !d.at.IsZero() && !time.Now().Before(d.at) }

// set changes the deadline of a connection, whose mu is held, and has
// those that wait look at it again when it comes.
func (d *deadline) set(c *Conn, at time.Time) {
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	d.at = at
	if !at.IsZero() {
		d.timer = time.AfterFunc(time.Until(at), func() {
			c.mu.Lock()
			c.cond.Broadcast()
			c.mu.Unlock()
		})
	}
	c.cond.Broadcast()
}

// SetReadDeadline sets the time after which a Read that waits for the
// guest fails with os.ErrDeadlineExceeded. The zero time is never.
func (c *Conn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readDeadline.set(c, t)
	return nil
}

// SetWriteDeadline sets the time after which a Write that waits for
// the guest fails with os.ErrDeadlineExceeded. The zero time is never.
func (c *Conn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writeDeadline.set(c, t)
	return nil
}

// SetDeadline sets both deadlines.
func (c *Conn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readDeadline.set(c, t)
	c.writeDeadline.set(c, t)
	return nil
}

// send queues one packet of the connection for the guest. c.mu is held.
func (c *Conn) send(op uint16, flags uint32, payload []byte) {
	c.fwdCntSent = c.fwdCnt
	c.host.deliver(encodePacket(header{
		srcCID: HostCID, dstCID: c.guestCID,
		srcPort: c.key.hostPort, dstPort: c.key.guestPort,
		typ: typeStream, op: op, flags: flags,
		bufAlloc: receiveWindow, fwdCnt: c.fwdCnt,
	}, payload))
}

// fail ends the connection with err and wakes everything waiting on
// it. c.mu is held. The first reason is kept.
func (c *Conn) fail(err error) {
	if c.err == nil {
		c.err = err
	}
	if !c.connected {
		c.connected = true
		close(c.established)
	}
	c.cond.Broadcast()
}

// handle takes one packet of the connection and reports whether the
// connection is over and can be forgotten.
func (c *Conn) handle(hdr header, payload []byte) (over bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.peerBufAlloc = hdr.bufAlloc
	c.peerFwdCnt = hdr.fwdCnt

	switch hdr.op {
	case opResponse:
		if !c.connected {
			c.connected = true
			close(c.established)
		}
	case opReset:
		if !c.connected {
			c.fail(ErrRefused)
		} else {
			c.fail(ErrReset)
		}
		return true
	case opReadWrite:
		// The guest keeps to the credit it was given; data beyond the
		// window is a protocol error and ends the connection.
		if len(c.rx)+len(payload) > receiveWindow {
			c.send(opReset, 0, nil)
			c.fail(ErrReset)
			return true
		}
		c.rx = append(c.rx, payload...)
	case opShutdown:
		if hdr.flags&shutdownSend != 0 {
			c.peerSendDone = true
		}
		if hdr.flags&shutdownReceive != 0 {
			c.peerRecvDone = true
		}
		if c.peerSendDone && c.peerRecvDone {
			// The guest closed its socket: the reset completes the
			// close on its side. What it sent stays readable here.
			c.send(opReset, 0, nil)
			c.fail(io.EOF)
			return true
		}
	case opCreditRequest:
		c.send(opCreditUpdate, 0, nil)
	case opCreditUpdate:
	}
	c.cond.Broadcast()
	return false
}

// Read takes bytes the guest sent. It returns io.EOF once the guest has
// shut down its sending side or closed, and everything was read.
func (c *Conn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.rx) == 0 {
		switch {
		case c.closed:
			return 0, ErrClosed
		case c.err != nil:
			return 0, c.err
		case c.peerSendDone:
			return 0, io.EOF
		case c.readDeadline.passed():
			return 0, os.ErrDeadlineExceeded
		}
		c.cond.Wait()
	}
	n := copy(p, c.rx)
	c.rx = c.rx[n:]
	if len(c.rx) == 0 {
		c.rx = nil
	}
	c.fwdCnt += uint32(n)
	// Tell the guest about the room once a quarter of the window was
	// taken since it last heard, so a stream costs few updates.
	if c.err == nil && c.fwdCnt-c.fwdCntSent >= receiveWindow/4 {
		c.send(opCreditUpdate, 0, nil)
	}
	return n, nil
}

// Write sends p to the guest, waiting for the guest's credit as needed.
func (c *Conn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	written := 0
	for len(p) > 0 {
		switch {
		case c.closed || c.sendDone:
			return written, ErrClosed
		case c.err != nil:
			if errors.Is(c.err, io.EOF) {
				return written, ErrPeerClosedReceive
			}
			return written, c.err
		case c.peerRecvDone:
			return written, ErrPeerClosedReceive
		case c.writeDeadline.passed():
			return written, os.ErrDeadlineExceeded
		}
		credit := c.peerBufAlloc - (c.txCnt - c.peerFwdCnt)
		if int32(credit) <= 0 {
			c.waitForCredit()
			continue
		}
		n := min(len(p), c.maxPayload, int(credit))
		c.txCnt += uint32(n)
		c.send(opReadWrite, 0, p[:n])
		p = p[n:]
		written += n
	}
	return written, nil
}

// waitForCredit waits until a packet of the guest arrives, asking for
// its counters again every creditRetry. c.mu is held.
func (c *Conn) waitForCredit() {
	c.send(opCreditRequest, 0, nil)
	retry := time.AfterFunc(creditRetry, func() {
		c.mu.Lock()
		c.cond.Broadcast()
		c.mu.Unlock()
	})
	c.cond.Wait()
	retry.Stop()
}

// CloseWrite tells the guest that the host sends no more: the guest's
// reader sees end of file. Reading goes on.
func (c *Conn) CloseWrite() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.sendDone {
		return ErrClosed
	}
	c.sendDone = true
	if c.err == nil {
		c.send(opShutdown, shutdownSend, nil)
	}
	c.cond.Broadcast()
	return nil
}

// Close ends the connection in both directions. The guest answers a
// full shutdown with a reset; one that does not within closeTimeout is
// reset by the host.
func (c *Conn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	c.closed = true
	alive := c.err == nil
	if alive {
		c.send(opShutdown, shutdownReceive|shutdownSend, nil)
	}
	c.cond.Broadcast()
	c.mu.Unlock()
	if !alive {
		c.host.forget(c)
		return nil
	}
	time.AfterFunc(closeTimeout, func() {
		c.mu.Lock()
		if c.err == nil {
			c.send(opReset, 0, nil)
			c.fail(ErrClosed)
		}
		c.mu.Unlock()
		c.host.forget(c)
	})
	return nil
}

// Reset ends the connection at once, without the guest's consent: its
// reads and writes fail with a reset.
func (c *Conn) Reset() {
	c.mu.Lock()
	if c.err == nil {
		c.send(opReset, 0, nil)
		c.fail(ErrClosed)
	}
	c.closed = true
	c.mu.Unlock()
	c.host.forget(c)
}

// String names the connection for messages.
func (c *Conn) String() string {
	return fmt.Sprintf("vsock host:%d <-> guest:%d", c.key.hostPort, c.key.guestPort)
}
