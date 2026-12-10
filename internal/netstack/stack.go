// Package netstack is the host's end of the guest's network device: a
// user-mode network stack that terminates the guest's Ethernet frames.
// It answers ARP for a virtual subnet, runs a small DHCP and DNS
// server, answers pings to the gateway, terminates the guest's TCP
// connections and forwards its UDP flows, handing each one to a
// Backend, which decides what may leave and makes the real connection.
//
//	10.0.2.0/24   virtual subnet
//	10.0.2.2      gateway
//	10.0.2.3      DNS server (A queries, resolved by the Backend)
//	10.0.2.15     the guest (handed out by DHCP)
//
// Nothing reaches the guest from outside on its own: there are no
// inbound connections or datagrams, only answers. Not implemented:
// IPv6, IP fragments, ICMP other than echo to the gateway, TCP options
// beyond MSS and window scale.
//
// The design follows the unkernel project's stack (js/core/net.ts, MIT,
// Copyright (C) 2026 Pooya Parsa).
package netstack

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/netip"
	"sync"
	"syscall"
	"time"
)

// Errors a Backend answers with.
var (
	// ErrDenied reports a destination the Backend does not let the
	// guest reach.
	ErrDenied = errors.New("netstack: destination denied")
	// ErrNotFound reports a name that does not exist (or that the guest
	// may not ask for): the guest's resolver gets NXDOMAIN.
	ErrNotFound = errors.New("netstack: no such name")
)

// Conn is the host side of one TCP connection or UDP flow.
type Conn interface {
	io.Reader
	io.Writer
	io.Closer
}

// Backend carries what leaves the guest.
type Backend interface {
	// Lookup resolves a name to IPv4 addresses. ErrNotFound is
	// answered as NXDOMAIN, any other error as a server failure.
	Lookup(ctx context.Context, name string) ([]netip.Addr, error)
	// DialTCP connects to addr. A Conn with a CloseWrite method has it
	// called when the guest finishes sending.
	DialTCP(ctx context.Context, addr netip.AddrPort) (Conn, error)
	// DialUDP opens a flow to addr: Write sends one datagram, Read
	// takes one from addr. It may wait (on the machine's Permit, say):
	// the stack keeps the flow's first datagrams meanwhile. ctx ends
	// when the stack closes.
	DialUDP(ctx context.Context, addr netip.AddrPort) (Conn, error)
}

const (
	etherARP  = 0x0806
	etherIPv4 = 0x0800

	protoICMP = 1
	protoTCP  = 6
	protoUDP  = 17

	subnet    = 0x0a000200 // 10.0.2.0
	netmask   = 0xffffff00
	gatewayIP = 0x0a000202 // 10.0.2.2
	dnsIP     = 0x0a000203 // 10.0.2.3
	guestIP   = 0x0a00020f // 10.0.2.15
	broadcast = 0xffffffff

	// maxPayload is the most a frame for the guest carries above its
	// IPv4 header: the guest's MTU is 1500.
	maxPayload = 1500 - 20
	// maxFrameSize is Ethernet header (14) + MTU (1500).
	maxFrameSize = 14 + 1500

	icmpPortUnreachable = 3
	icmpProhibited      = 13

	lookupTimeout = 10 * time.Second
	// maxLookups bounds the DNS queries in flight; more are dropped,
	// and the guest's resolver asks again.
	maxLookups = 64
)

// guestHardwareAddr is the hardware address the guest's device gets.
var guestHardwareAddr = [6]byte{0x52, 0x54, 0x00, 0x12, 0x34, 0x56}

var gatewayMAC = [6]byte{0x52, 0x55, 0x0a, 0x00, 0x02, 0x02}

// flowKey names a connection or flow as the guest sees it.
type flowKey struct {
	guestPort uint16
	ip        uint32
	port      uint16
}

// Stack is the host's end of one guest's network. Its methods may be
// called from any goroutine.
type Stack struct {
	backend Backend
	// output queues a frame for the guest. It must not block and must
	// not call back into the Stack.
	output      func(frame []byte)
	outputBatch func(frames [][]byte)
	txBatch     [][]byte
	batching    bool

	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	closed   bool
	guestMAC [6]byte // where frames for the guest go, as it last showed it
	ipID     uint16
	tcp      map[flowKey]*tcpConn
	udp      map[flowKey]*udpFlow
	udpSweep *time.Timer
	lookups  int
}

// New makes a stack that hands the frames for the guest to output.
func New(backend Backend, output func(frame []byte)) *Stack {
	ctx, cancel := context.WithCancel(context.Background())
	return &Stack{
		backend: backend, output: output, ctx: ctx, cancel: cancel,
		guestMAC: guestHardwareAddr,
		tcp:      map[flowKey]*tcpConn{},
		udp:      map[flowKey]*udpFlow{},
	}
}

// Close resets every connection and drops every flow.
func (s *Stack) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	s.cancel()
	for _, c := range s.tcp {
		c.close()
	}
	for _, f := range s.udp {
		s.closeFlow(f)
	}
}

var framePool = sync.Pool{
	New: func() any {
		return new([maxFrameSize]byte)
	},
}

// SetBatchOutput registers a batch frame sink. When set, TCP flushes
// enqueue all generated frames in a single call to reduce locking and
// guest IRQ wake-ups.
func (s *Stack) SetBatchOutput(fn func(frames [][]byte)) {
	s.mu.Lock()
	s.outputBatch = fn
	s.mu.Unlock()
}

func (s *Stack) emit(frame []byte) {
	if s.batching && s.outputBatch != nil {
		s.txBatch = append(s.txBatch, frame)
		return
	}
	s.output(frame)
}

func (s *Stack) flushBatch() {
	if len(s.txBatch) == 0 {
		return
	}
	s.outputBatch(s.txBatch)
	clear(s.txBatch)
	s.txBatch = s.txBatch[:0]
}

// Recycle returns a frame buffer previously passed to output so the
// stack can reuse it without allocating.
func (s *Stack) Recycle(frame []byte) {
	if cap(frame) != maxFrameSize {
		return
	}
	framePool.Put((*[maxFrameSize]byte)(frame[:maxFrameSize]))
}

// Input takes one Ethernet frame the guest sent. It does not block and
// keeps frame.
func (s *Stack) Input(frame []byte) {
	s.input(frame, false)
}

// InputBorrowed takes one Ethernet frame whose backing array is only
// valid for the duration of the call; the stack copies any bytes it
// must retain.
func (s *Stack) InputBorrowed(frame []byte) {
	s.input(frame, true)
}

func (s *Stack) input(frame []byte, borrowed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || len(frame) < 14 {
		return
	}
	switch binary.BigEndian.Uint16(frame[12:]) {
	case etherARP:
		s.arp(frame)
	case etherIPv4:
		s.ipv4(frame, borrowed)
	}
}

// remote is the address a guest packet for ip really goes to, or false
// for an address that is the stack's own or never remote: the subnet,
// 0/8, loopback, multicast and above.
func remote(ip uint32) (netip.Addr, bool) {
	if ip&netmask == subnet || ip>>24 == 0 || ip>>24 == 127 || ip>>28 >= 14 {
		return netip.Addr{}, false
	}
	return netip.AddrFrom4([4]byte{byte(ip >> 24), byte(ip >> 16), byte(ip >> 8), byte(ip)}), true
}

func (s *Stack) arp(f []byte) {
	if len(f) < 42 || binary.BigEndian.Uint16(f[20:]) != 1 { // requests only
		return
	}
	senderIP := binary.BigEndian.Uint32(f[28:])
	targetIP := binary.BigEndian.Uint32(f[38:])
	if targetIP == senderIP || targetIP == guestIP || targetIP&netmask != subnet {
		return
	}
	copy(s.guestMAC[:], f[22:28])
	r := make([]byte, 42)
	copy(r[0:], s.guestMAC[:])
	copy(r[6:], gatewayMAC[:])
	binary.BigEndian.PutUint16(r[12:], etherARP)
	binary.BigEndian.PutUint16(r[14:], 1) // Ethernet
	binary.BigEndian.PutUint16(r[16:], etherIPv4)
	r[18], r[19] = 6, 4
	binary.BigEndian.PutUint16(r[20:], 2) // reply
	copy(r[22:], gatewayMAC[:])
	binary.BigEndian.PutUint32(r[28:], targetIP)
	copy(r[32:], f[22:28])
	binary.BigEndian.PutUint32(r[38:], senderIP)
	s.output(r)
}

func (s *Stack) ipv4(f []byte, borrowed bool) {
	if len(f) < 34 || f[14]>>4 != 4 {
		return
	}
	headerLen := int(f[14]&15) * 4
	total := int(binary.BigEndian.Uint16(f[16:]))
	l4 := 14 + headerLen
	end := len(f)
	if total != 0 {
		end = min(end, 14+total)
	}
	if headerLen < 20 || end < l4 {
		return
	}
	if binary.BigEndian.Uint16(f[20:])&0x3fff != 0 { // fragments: not supported
		return
	}
	copy(s.guestMAC[:], f[6:12])
	src := binary.BigEndian.Uint32(f[26:])
	dst := binary.BigEndian.Uint32(f[30:])
	// What an ICMP error quotes: the IP header and 8 bytes beyond it.
	quote := f[14:min(end, l4+8)]
	switch f[23] {
	case protoTCP:
		s.tcpInput(f[l4:end], dst, borrowed)
	case protoUDP:
		s.udpInput(f[l4:end], src, dst, quote)
	case protoICMP:
		s.icmpInput(f[l4:end], src, dst, quote)
	}
}

// --- Frames for the guest ---------------------------------------------------------

func fold(sum uint32) uint16 {
	for sum > 0xffff {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

// transportSum is the checksum of a TCP segment or UDP datagram with
// its pseudo header.
func transportSum(segment []byte, src, dst uint32, proto byte) uint16 {
	pseudo := src>>16 + src&0xffff + dst>>16 + dst&0xffff + uint32(proto) + uint32(len(segment))
	return fold(sum16(segment, pseudo))
}

// frame makes an Ethernet and IPv4 header for size bytes above them,
// and returns the whole frame and those bytes.
func (s *Stack) frame(dstMAC [6]byte, src, dst uint32, proto byte, size int) (frame, payload []byte) {
	total := 34 + size
	var f []byte
	if total <= maxFrameSize {
		bp := framePool.Get().(*[maxFrameSize]byte)
		f = bp[:total]
	} else {
		f = make([]byte, total)
	}
	copy(f[0:6], dstMAC[:])
	copy(f[6:12], gatewayMAC[:])
	binary.BigEndian.PutUint16(f[12:], etherIPv4)
	f[14], f[15] = 0x45, 0
	binary.BigEndian.PutUint16(f[16:], uint16(20+size))
	s.ipID++
	binary.BigEndian.PutUint16(f[18:], s.ipID)
	binary.BigEndian.PutUint16(f[20:], 0x4000) // don't fragment
	f[22], f[23] = 64, proto
	binary.BigEndian.PutUint32(f[26:], src)
	binary.BigEndian.PutUint32(f[30:], dst)
	ipSum := uint32(0x4500) + uint32(20+size) + uint32(s.ipID) + 0x4000 + (64<<8 | uint32(proto)) +
		src>>16 + src&0xffff + dst>>16 + dst&0xffff
	binary.BigEndian.PutUint16(f[24:], fold(ipSum))
	return f, f[34:]
}

func (s *Stack) sendUDP(dstMAC [6]byte, src uint32, srcPort uint16, dst uint32, dstPort uint16, data []byte) {
	if 8+len(data) > maxPayload {
		return // no fragments: a datagram beyond the guest's MTU is lost
	}
	f, p := s.frame(dstMAC, src, dst, protoUDP, 8+len(data))
	binary.BigEndian.PutUint16(p[0:], srcPort)
	binary.BigEndian.PutUint16(p[2:], dstPort)
	binary.BigEndian.PutUint16(p[4:], uint16(8+len(data)))
	p[6], p[7] = 0, 0
	copy(p[8:], data)
	sum := transportSum(p, src, dst, protoUDP)
	if sum == 0 {
		sum = 0xffff
	}
	binary.BigEndian.PutUint16(p[6:], sum)
	s.output(f)
}

// --- ICMP ---------------------------------------------------------------------------

func (s *Stack) icmpInput(msg []byte, src, dst uint32, quote []byte) {
	if len(msg) < 8 || msg[0] != 8 { // echo requests only
		return
	}
	if dst == gatewayIP || dst == dnsIP {
		f, p := s.frame(s.guestMAC, dst, src, protoICMP, len(msg))
		copy(p, msg)
		p[0], p[2], p[3] = 0, 0, 0
		binary.BigEndian.PutUint16(p[2:], fold(sum16(p, 0)))
		s.output(f)
		return
	}
	if _, ok := remote(dst); ok {
		// Echo requests do not leave the host.
		s.icmpUnreachable(quote, src, gatewayIP, icmpProhibited)
	}
}

// icmpUnreachable tells the guest at to that its packet (quote: the IP
// header and 8 bytes beyond) reached nothing, in the name of from.
func (s *Stack) icmpUnreachable(quote []byte, to, from uint32, code byte) {
	f, p := s.frame(s.guestMAC, from, to, protoICMP, 8+len(quote))
	p[0], p[1] = 3, code
	clear(p[2:8])
	copy(p[8:], quote)
	binary.BigEndian.PutUint16(p[2:], fold(sum16(p, 0)))
	s.output(f)
}

// --- UDP: DHCP, DNS and flows ---------------------------------------------------------

const (
	// udpIdle is how long a flow lives without a datagram either way.
	udpIdle = 60 * time.Second
	// maxFlows bounds the flows; a new one closes the least recently
	// used.
	maxFlows = 256
	// maxWaiting bounds the datagrams a flow keeps until it is open;
	// more are dropped, as a network may.
	maxWaiting = 16
)

// udpFlow is one guest port talking to one remote address and port.
type udpFlow struct {
	key flowKey
	// conn is the backend's end, nil until DialUDP has returned it.
	conn Conn
	// waiting holds the guest's datagrams until then: DialUDP may wait
	// (on the machine's Permit), and the first datagram of a flow is
	// often its only one (a query), which a drop would leave to the
	// guest's retry, seconds later.
	waiting [][]byte
	quote   []byte // the last datagram's IP header and 8 bytes, for an ICMP error
	// lastActive is when a datagram last passed either way.
	lastActive time.Time
	closed     bool
}

func (s *Stack) udpInput(dgram []byte, src, dst uint32, quote []byte) {
	if len(dgram) < 8 {
		return
	}
	srcPort := binary.BigEndian.Uint16(dgram[0:])
	dstPort := binary.BigEndian.Uint16(dgram[2:])
	payload := dgram[8:min(len(dgram), max(8, int(binary.BigEndian.Uint16(dgram[4:]))))]
	switch {
	case dstPort == 67:
		s.dhcp(payload)
		return
	case dstPort == 53 && (dst == dnsIP || dst == gatewayIP):
		s.dnsQuery(payload, src, srcPort, dst)
		return
	case dst == broadcast || dst>>28 == 14:
		return
	}
	key := flowKey{guestPort: srcPort, ip: dst, port: dstPort}
	flow := s.udp[key]
	if flow == nil {
		addr, ok := remote(dst)
		if !ok {
			s.icmpUnreachable(quote, src, dst, icmpPortUnreachable)
			return
		}
		flow = s.openFlow(key)
		go s.dialFlow(flow, netip.AddrPortFrom(addr, dstPort))
	}
	flow.quote = append(flow.quote[:0], quote...)
	flow.lastActive = time.Now()
	if flow.conn == nil {
		if len(flow.waiting) < maxWaiting {
			flow.waiting = append(flow.waiting, append([]byte(nil), payload...))
		}
		return
	}
	// A datagram socket's write does not wait for the network.
	if _, err := flow.conn.Write(payload); err != nil {
		s.flowFailed(flow, err)
	}
}

// openFlow makes a flow, whose backend end dialFlow opens.
func (s *Stack) openFlow(key flowKey) *udpFlow {
	if len(s.udp) >= maxFlows {
		var oldest *udpFlow
		for _, f := range s.udp {
			if oldest == nil || f.lastActive.Before(oldest.lastActive) {
				oldest = f
			}
		}
		s.closeFlow(oldest)
	}
	flow := &udpFlow{key: key}
	s.udp[key] = flow
	if s.udpSweep == nil {
		s.udpSweep = time.AfterFunc(udpIdle/4, s.expireFlows)
	}
	return flow
}

// dialFlow opens a new flow's backend end, which may wait, then sends
// what the guest sent meanwhile and passes the remote's datagrams on. A
// refusal reaches the guest as ICMP: prohibited when the machine's
// rules deny the flow, port unreachable otherwise.
func (s *Stack) dialFlow(flow *udpFlow, addr netip.AddrPort) {
	conn, err := s.backend.DialUDP(s.ctx, addr)
	s.mu.Lock()
	defer s.mu.Unlock()
	if flow.closed {
		if err == nil {
			conn.Close() //nolint:errcheck // the flow ended while dialing: no one is left to tell
		}
		return
	}
	if err != nil {
		code := byte(icmpPortUnreachable)
		if errors.Is(err, ErrDenied) {
			code = icmpProhibited
		}
		s.closeFlow(flow)
		if len(flow.quote) > 0 {
			s.icmpUnreachable(flow.quote, guestIP, flow.key.ip, code)
		}
		return
	}
	flow.conn = conn
	for _, payload := range flow.waiting {
		if _, err := conn.Write(payload); err != nil {
			s.flowFailed(flow, err)
			return
		}
	}
	flow.waiting = nil
	go s.readFlow(flow)
}

// readFlow passes the remote's datagrams to the guest until the flow
// ends.
func (s *Stack) readFlow(flow *udpFlow) {
	buf := make([]byte, 64<<10)
	for {
		n, err := flow.conn.Read(buf)
		s.mu.Lock()
		if flow.closed {
			s.mu.Unlock()
			return
		}
		if err != nil {
			s.flowFailed(flow, err)
			s.mu.Unlock()
			return
		}
		flow.lastActive = time.Now()
		s.sendUDP(s.guestMAC, flow.key.ip, flow.key.port, guestIP, flow.key.guestPort, buf[:n])
		s.mu.Unlock()
	}
}

// flowFailed ends a flow whose socket failed. A refusal by the remote
// (its port is closed) reaches the guest as ICMP port unreachable.
// s.mu is held.
func (s *Stack) flowFailed(flow *udpFlow, err error) {
	if flow.closed {
		return
	}
	s.closeFlow(flow)
	if errors.Is(err, syscall.ECONNREFUSED) && len(flow.quote) > 0 {
		s.icmpUnreachable(flow.quote, guestIP, flow.key.ip, icmpPortUnreachable)
	}
}

// closeFlow drops a flow. s.mu is held.
func (s *Stack) closeFlow(flow *udpFlow) {
	if flow.closed {
		return
	}
	flow.closed = true
	if s.udp[flow.key] == flow {
		delete(s.udp, flow.key)
	}
	flow.waiting = nil
	if flow.conn != nil {
		flow.conn.Close() //nolint:errcheck // the flow has ended; nothing is left to tell
	}
}

func (s *Stack) expireFlows() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.udpSweep = nil
	old := time.Now().Add(-udpIdle)
	for _, f := range s.udp {
		if f.lastActive.Before(old) {
			s.closeFlow(f)
		}
	}
	if len(s.udp) > 0 && !s.closed {
		s.udpSweep = time.AfterFunc(udpIdle/4, s.expireFlows)
	}
}

func (s *Stack) dhcp(p []byte) {
	const magic = 0x63825363
	if len(p) < 240 || p[0] != 1 || binary.BigEndian.Uint32(p[236:]) != magic {
		return
	}
	var kind byte
	for i := 240; i < len(p) && p[i] != 255; {
		if p[i] == 0 {
			i++
			continue
		}
		if i+1 >= len(p) {
			break
		}
		if p[i] == 53 && i+2 < len(p) {
			kind = p[i+2]
		}
		i += 2 + int(p[i+1])
	}
	const (
		discover, offer, request, ack, inform = 1, 2, 3, 5, 8
	)
	var reply byte
	switch kind {
	case discover:
		reply = offer
	case request, inform:
		reply = ack
	default:
		return
	}
	be := binary.BigEndian
	opts := []byte{53, 1, reply}
	opts = be.AppendUint32(append(opts, 54, 4), gatewayIP) // server
	if kind != inform {
		opts = be.AppendUint32(append(opts, 51, 4), 86400) // lease
	}
	opts = be.AppendUint32(append(opts, 1, 4), netmask)
	opts = be.AppendUint32(append(opts, 3, 4), gatewayIP) // router
	opts = be.AppendUint32(append(opts, 6, 4), dnsIP)
	opts = be.AppendUint32(append(opts, 28, 4), subnet|^uint32(netmask))
	opts = append(opts, 255)

	r := make([]byte, 240+len(opts))
	r[0], r[1], r[2] = 2, 1, 6
	copy(r[4:8], p[4:8])     // transaction id
	copy(r[10:12], p[10:12]) // flags
	copy(r[12:16], p[12:16]) // the client's address
	if kind != inform {
		be.PutUint32(r[16:], guestIP)
	}
	be.PutUint32(r[20:], gatewayIP)
	copy(r[28:44], p[28:44]) // the client's hardware address
	be.PutUint32(r[236:], magic)
	copy(r[240:], opts)
	s.sendUDP([6]byte{255, 255, 255, 255, 255, 255}, gatewayIP, 67, broadcast, 68, r)
	if reply == ack {
		copy(s.guestMAC[:], p[28:34])
	}
}

// dnsQuery answers one query of the guest's resolver: an A query by the
// Backend, any other type with no records.
func (s *Stack) dnsQuery(q []byte, src uint32, srcPort uint16, dst uint32) {
	if len(q) < 12 || q[2]&0x80 != 0 || binary.BigEndian.Uint16(q[4:]) != 1 { // one question, queries only
		return
	}
	var name []byte
	i := 12
	for i < len(q) && q[i] != 0 {
		n := int(q[i])
		if n&0xc0 != 0 || i+1+n > len(q) {
			return
		}
		if len(name) > 0 {
			name = append(name, '.')
		}
		name = append(name, q[i+1:i+1+n]...)
		i += 1 + n
	}
	if i+5 > len(q) {
		return
	}
	const typeA, classIN = 1, 1
	question := q[:i+5]
	if binary.BigEndian.Uint16(q[i+1:]) != typeA || binary.BigEndian.Uint16(q[i+3:]) != classIN {
		s.dnsReply(question, nil, 0, src, srcPort, dst)
		return
	}
	if s.lookups >= maxLookups {
		return
	}
	s.lookups++
	question = append([]byte(nil), question...)
	go func() {
		ctx, cancel := context.WithTimeout(s.ctx, lookupTimeout)
		addrs, err := s.backend.Lookup(ctx, string(name))
		cancel()
		const nameError, serverFailure = 3, 2
		var rcode byte
		switch {
		case errors.Is(err, ErrNotFound) || (err == nil && len(addrs) == 0):
			rcode = nameError
		case err != nil:
			rcode = serverFailure
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.lookups--
		if !s.closed {
			s.dnsReply(question, addrs, rcode, src, srcPort, dst)
		}
	}()
}

// dnsReply answers question (the query up to the end of its question)
// with addrs. s.mu is held.
func (s *Stack) dnsReply(question []byte, addrs []netip.Addr, rcode byte, src uint32, srcPort uint16, dst uint32) {
	r := append([]byte(nil), question...)
	answers := 0
	for _, a := range addrs {
		if !a.Is4() {
			continue
		}
		ip := a.As4()
		r = append(r, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4) // the name again, A, IN, 60 s, 4 bytes
		r = append(r, ip[:]...)
		answers++
	}
	// A response, recursion desired as asked, recursion available.
	binary.BigEndian.PutUint16(r[2:], 0x8000|uint16(question[2]&1)<<8|0x80|uint16(rcode))
	binary.BigEndian.PutUint16(r[6:], uint16(answers))
	binary.BigEndian.PutUint16(r[8:], 0)
	binary.BigEndian.PutUint16(r[10:], 0)
	s.sendUDP(s.guestMAC, dst, 53, src, srcPort, r)
}

// MAC is the guest's hardware address.
func (s *Stack) MAC() [6]byte { return guestHardwareAddr }
