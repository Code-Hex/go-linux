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

// frameRecycler is an optional interface a Network may implement to
// reuse frame buffers after the kernel copies them into guest memory.
type frameRecycler interface {
	Recycle(frame []byte)
}

// borrowedInput is an optional interface a Network may implement when
// it can inspect a borrowed guest frame slice without the caller
// copying it first.
type borrowedInput interface {
	InputBorrowed(frame []byte)
}

// batchOutputter is an optional interface a Network may implement to
// receive a batch frame sink (like gVisor's WritePackets).
type batchOutputter interface {
	SetBatchOutput(func(frames [][]byte))
}

// netDevice is the kernel's end of the network device: a frame pipe
// between the kernel's driver and the Network.
type netDevice struct {
	k        *Kernel
	host     Network
	recycler frameRecycler
	borrowed borrowedInput

	mu sync.Mutex
	// toGuest is a ring buffer of frames the kernel has not taken yet.
	toGuest [maxQueuedFrames][]byte
	head    int
	count   int
}

// maxQueuedFrames bounds the frames waiting for the guest. A guest
// that does not take its frames loses the ones beyond it, as on a real
// link; TCP sends them again. Must be a power of two.
const (
	maxQueuedFrames     = 4096
	maxQueuedFramesMask = maxQueuedFrames - 1
)

func (n *netDevice) attach(host Network) {
	n.host = host
	n.recycler, _ = host.(frameRecycler)
	n.borrowed, _ = host.(borrowedInput)
	if b, ok := host.(batchOutputter); ok {
		b.SetBatchOutput(n.deliverBatch)
	}
}

// deliver queues a frame for the guest and raises the interrupt. Any
// goroutine may call it.
func (n *netDevice) deliver(frame []byte) {
	n.mu.Lock()
	if n.count >= maxQueuedFrames {
		n.mu.Unlock()
		if n.recycler != nil {
			n.recycler.Recycle(frame)
		}
		return
	}
	wasEmpty := n.count == 0
	n.toGuest[(n.head+n.count)&maxQueuedFramesMask] = frame
	n.count++
	n.mu.Unlock()
	if wasEmpty {
		n.k.raiseIRQ(irqNet)
	}
}

// deliverBatch queues a slice of frames under one lock and raises a
// single guest interrupt when the queue transitions from empty.
func (n *netDevice) deliverBatch(frames [][]byte) {
	if len(frames) == 0 {
		return
	}
	n.mu.Lock()
	wasEmpty := n.count == 0
	queued := 0
	var dropped [][]byte
	for i, frame := range frames {
		if n.count >= maxQueuedFrames {
			dropped = frames[i:]
			break
		}
		n.toGuest[(n.head+n.count)&maxQueuedFramesMask] = frame
		n.count++
		queued++
	}
	n.mu.Unlock()
	if wasEmpty && queued > 0 {
		n.k.raiseIRQ(irqNet)
	}
	if n.recycler != nil {
		for _, frame := range dropped {
			n.recycler.Recycle(frame)
		}
	}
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
// out before the call returns unless the host supports borrowed input.
func (d *devices) Wasm_driver_net_send(m *base.Module, buf, size int64) int64 {
	n := d.k.net
	if n == nil {
		return size
	}
	src, ok := guestBytes(m.Memory, uint64(buf), uint64(size))
	if !ok {
		return size
	}
	if n.borrowed != nil {
		n.borrowed.InputBorrowed(src)
	} else {
		n.host.Input(append([]byte(nil), src...))
	}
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
	if n.count == 0 {
		return 0
	}
	return int64(len(n.toGuest[n.head]))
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
	if n.count == 0 {
		n.mu.Unlock()
		return 0
	}
	frame := n.toGuest[n.head]
	n.toGuest[n.head] = nil
	n.head = (n.head + 1) & maxQueuedFramesMask
	n.count--
	n.mu.Unlock()
	if buf != 0 {
		size := min(uint64(len(frame)), uint64(max))
		if dst, ok := guestBytes(m.Memory, uint64(buf), size); ok {
			copy(dst, frame)
		}
	}
	frameLen := int64(len(frame))
	if n.recycler != nil {
		n.recycler.Recycle(frame)
	}
	return frameLen
}
