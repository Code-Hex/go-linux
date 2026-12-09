package kernel

import (
	"context"
	"sync"

	"github.com/goccy/go-linux/internal/vsock"
	"github.com/goccy/linuxwasm2go/base"
)

// vsockDevice is the kernel's end of AF_VSOCK: a packet pipe between
// the kernel's driver and the host's end of the protocol (vsock.Host).
type vsockDevice struct {
	k    *Kernel
	host *vsock.Host

	mu sync.Mutex
	// toGuest are the packets the kernel has not taken yet, oldest
	// first.
	toGuest [][]byte
}

func newVsockDevice(k *Kernel) *vsockDevice {
	v := &vsockDevice{k: k}
	v.host = vsock.NewHost(v.deliver)
	return v
}

// deliver queues a packet for the guest and raises the interrupt. Any
// goroutine may call it.
func (v *vsockDevice) deliver(pkt []byte) {
	v.mu.Lock()
	v.toGuest = append(v.toGuest, pkt)
	v.mu.Unlock()
	v.k.raiseIRQ(irqVsock)
}

// DialVsock connects to an AF_VSOCK port the guest listens on.
func (k *Kernel) DialVsock(ctx context.Context, port uint32) (*vsock.Conn, error) {
	return k.vsock.host.Dial(ctx, port)
}

// ListenVsock takes the guest's connections to an AF_VSOCK port of the
// host: accept runs with each one, on its own goroutine.
func (k *Kernel) ListenVsock(port uint32, accept func(*vsock.Conn)) error {
	_, err := k.vsock.host.Listen(port, accept)
	return err
}

// Wasm_driver_vsock_init is the driver's probe: the guest's CID and the
// largest packet the driver takes.
func (d *devices) Wasm_driver_vsock_init(_ *base.Module, guestCID, maxPacket int32) int32 {
	d.k.vsock.host.GuestReady(uint64(uint32(guestCID)), int(uint32(maxPacket)))
	return 0
}

// Wasm_driver_vsock_send takes one packet from the guest: its header
// and payload are copied out before the call returns.
func (d *devices) Wasm_driver_vsock_send(m *base.Module, hdr, data int64, length int32) int32 {
	mem := m.Memory
	head, ok := guestBytes(mem, uint64(hdr), vsock.HeaderSize)
	if !ok {
		return eio
	}
	payload, ok := guestBytes(mem, uint64(data), uint64(uint32(length)))
	if !ok {
		return eio
	}
	pkt := make([]byte, 0, len(head)+len(payload))
	pkt = append(append(pkt, head...), payload...)
	d.k.vsock.host.HandlePacket(pkt)
	return 0
}

// Wasm_driver_vsock_rx_len is the length of the next packet for the
// guest, or 0 when none waits.
func (d *devices) Wasm_driver_vsock_rx_len(*base.Module) int32 {
	v := d.k.vsock
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.toGuest) == 0 {
		return 0
	}
	return int32(len(v.toGuest[0]))
}

// Wasm_driver_vsock_recv hands the next packet to the guest: at most
// max bytes of it are copied to buf, and its length is returned (0 when
// none waits).
func (d *devices) Wasm_driver_vsock_recv(m *base.Module, buf int64, max int32) int32 {
	v := d.k.vsock
	v.mu.Lock()
	if len(v.toGuest) == 0 {
		v.mu.Unlock()
		return 0
	}
	pkt := v.toGuest[0]
	v.toGuest[0] = nil
	v.toGuest = v.toGuest[1:]
	v.mu.Unlock()
	n := min(len(pkt), int(uint32(max)))
	dst, ok := guestBytes(m.Memory, uint64(buf), uint64(n))
	if !ok {
		return eio
	}
	copy(dst, pkt)
	return int32(len(pkt))
}

// Wasm_driver_vsock_keep says whether a connection survives a snapshot
// restore. None does: the kernel resets every connected socket.
func (d *devices) Wasm_driver_vsock_keep(*base.Module, int32, int32) int32 { return 0 }
