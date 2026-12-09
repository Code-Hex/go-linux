package netstack

import (
	"context"
	"errors"
	"sync"
)

// ErrClosed is returned by operations on a closed Device, LinkEndpoint,
// or Stack.
var ErrClosed = errors.New("netstack: closed")

// Device is the host side of a guest's Ethernet interface. Any external
// network stack (such as gVisor's tcpip/stack, gvproxy, or a custom L2
// switch) can implement Device and attach it to a linux.Machine via
// NetworkConfig.Device.
type Device interface {
	// MAC is the guest's hardware address.
	MAC() [6]byte
	// Input takes one Ethernet frame the guest sent. It must not block;
	// the frame is the Device's to keep.
	Input(frame []byte)
	// Close ends everything the Device holds for the guest.
	Close()
}

// DefaultGuestMAC returns the default hardware address assigned to a
// guest network interface.
func DefaultGuestMAC() [6]byte { return guestHardwareAddr }

// LinkEndpoint is a channel-backed L2 Ethernet bridge between a guest
// machine and an external network library, modeled after gVisor's
// pkg/tcpip/link/channel.Endpoint.
type LinkEndpoint struct {
	mac     [6]byte
	deliver func(frame []byte)

	mu     sync.RWMutex
	closed bool
	ch     chan []byte
	done   chan struct{}
}

// NewLinkEndpoint creates a LinkEndpoint that forwards frames written by
// an external library to deliver (toward the guest) and queues frames
// sent by the guest for Read or TryRead. If mac is zero,
// DefaultGuestMAC is used. If queueSize <= 0, 1024 is used.
func NewLinkEndpoint(mac [6]byte, queueSize int, deliver func(frame []byte)) *LinkEndpoint {
	if mac == ([6]byte{}) {
		mac = guestHardwareAddr
	}
	if queueSize <= 0 {
		queueSize = 1024
	}
	return &LinkEndpoint{
		mac:     mac,
		deliver: deliver,
		ch:      make(chan []byte, queueSize),
		done:    make(chan struct{}),
	}
}

// MAC returns the guest's hardware address.
func (e *LinkEndpoint) MAC() [6]byte { return e.mac }

// Input queues one Ethernet frame from the guest for the external
// library. It never blocks; if the queue is full or closed, the frame
// is dropped.
func (e *LinkEndpoint) Input(frame []byte) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return
	}
	select {
	case e.ch <- frame:
	default:
	}
}

// Read waits for and returns the next Ethernet frame sent by the guest.
func (e *LinkEndpoint) Read(ctx context.Context) ([]byte, error) {
	select {
	case frame := <-e.ch:
		return frame, nil
	case <-e.done:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TryRead returns the next queued Ethernet frame from the guest without
// blocking.
func (e *LinkEndpoint) TryRead() ([]byte, bool) {
	select {
	case frame := <-e.ch:
		return frame, true
	default:
		return nil, false
	}
}

// Write injects one Ethernet frame from the external library into the
// guest.
func (e *LinkEndpoint) Write(frame []byte) error {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return ErrClosed
	}
	if e.deliver != nil {
		e.deliver(frame)
	}
	return nil
}

// Close stops the endpoint and unblocks any waiting Read calls.
func (e *LinkEndpoint) Close() {
	e.mu.Lock()
	if !e.closed {
		e.closed = true
		close(e.done)
	}
	e.mu.Unlock()
}
