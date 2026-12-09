package kernel

import (
	"sync"

	"github.com/goccy/linuxwasm2go/base"
)

// Network is the host's end of the guest's network device: it takes
// the guest's Ethernet frames and queues its own through the function
// Config.Network gave it.
type Network interface {
	// MAC is the guest's hardware address.
	MAC() [6]byte
	// Input takes one frame the guest sent. It must not block; the
	// frame is the Network's to keep.
	Input(frame []byte)
	// Close ends everything the Network holds for the guest.
	Close()
}

// netDevice is the kernel's end of the network device: a frame pipe
// between the kernel's driver and the Network.
type netDevice struct {
	k    *Kernel
	host Network

	mu sync.Mutex
	// toGuest are the frames the kernel has not taken yet, oldest
	// first.
	toGuest [][]byte
}

// maxQueuedFrames bounds the frames waiting for the guest. A guest
// that does not take its frames loses the ones beyond it, as on a real
// link; TCP sends them again.
const maxQueuedFrames = 4096

// deliver queues a frame for the guest and raises the interrupt. Any
// goroutine may call it.
func (n *netDevice) deliver(frame []byte) {
	n.mu.Lock()
	if len(n.toGuest) >= maxQueuedFrames {
		n.mu.Unlock()
		return
	}
	n.toGuest = append(n.toGuest, frame)
	n.mu.Unlock()
	n.k.raiseIRQ(irqNet)
}

// Wasm_driver_net_init is the driver's probe: it is given where to put
// the device's hardware address. A negative answer means no device.
func (d *devices) Wasm_driver_net_init(m *base.Module, mac int64) int64 {
	n := d.k.net
	if n == nil {
		return -1
	}
	dst, ok := guestBytes(m.Memory, uint64(mac), 6)
	if !ok {
		return -1
	}
	addr := n.host.MAC()
	copy(dst, addr[:])
	return 0
}

// Wasm_driver_net_send takes one frame from the guest; it is copied
// out before the call returns.
func (d *devices) Wasm_driver_net_send(m *base.Module, buf, size int64) int64 {
	n := d.k.net
	if n == nil {
		return size
	}
	src, ok := guestBytes(m.Memory, uint64(buf), uint64(size))
	if !ok {
		return size
	}
	n.host.Input(append([]byte(nil), src...))
	return size
}

// Wasm_driver_net_rx_len is the length of the next frame for the
// guest, or 0 when none waits.
func (d *devices) Wasm_driver_net_rx_len(*base.Module) int64 {
	n := d.k.net
	if n == nil {
		return 0
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.toGuest) == 0 {
		return 0
	}
	return int64(len(n.toGuest[0]))
}

// Wasm_driver_net_recv hands the next frame to the guest: at most max
// bytes of it are copied to buf (none when buf is 0), and its length
// is returned (0 when none waits).
func (d *devices) Wasm_driver_net_recv(m *base.Module, buf, max int64) int64 {
	n := d.k.net
	if n == nil {
		return 0
	}
	n.mu.Lock()
	if len(n.toGuest) == 0 {
		n.mu.Unlock()
		return 0
	}
	frame := n.toGuest[0]
	n.toGuest[0] = nil
	n.toGuest = n.toGuest[1:]
	n.mu.Unlock()
	if buf != 0 {
		size := min(uint64(len(frame)), uint64(max))
		if dst, ok := guestBytes(m.Memory, uint64(buf), size); ok {
			copy(dst, frame)
		}
	}
	return int64(len(frame))
}
