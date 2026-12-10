package kernel

import (
	"bytes"
	"sync"
	"testing"
)

// wire is a Network that keeps the guest's frames and hands the
// guest's device the frames the test delivers.
type wire struct {
	mu      sync.Mutex
	sent    [][]byte
	deliver func(frame []byte)
}

var wireMAC = [6]byte{0x52, 0x54, 0, 0xab, 0xcd, 0xef}

func (w *wire) MAC() [6]byte { return wireMAC }

func (w *wire) Input(frame []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.sent = append(w.sent, frame)
}

func (w *wire) Close() {}

func (w *wire) frames() [][]byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sent
}

// A kernel without a network has no device: the probe says so, a frame
// the driver sends anyway is taken and goes nowhere, and none comes.
func TestNetworkDriverWithoutADevice(t *testing.T) {
	k := newKernel(t, Config{})
	d, s := &devices{k: k}, newScratch(k)
	frame := s.put(make([]byte, 60))
	if got := d.Wasm_driver_net_init(k.mod, int64(s.alloc(6))); got >= 0 {
		t.Errorf("probe: %d, want no device", got)
	}
	if got := d.Wasm_driver_net_send(k.mod, int64(frame), 60); got != 60 {
		t.Errorf("send: %d, want the frame taken", got)
	}
	if got := d.Wasm_driver_net_rx_len(k.mod); got != 0 {
		t.Errorf("rx_len: %d, want none", got)
	}
	if got := d.Wasm_driver_net_recv(k.mod, int64(frame), 60); got != 0 {
		t.Errorf("recv: %d, want none", got)
	}
}

// The device gives the driver its hardware address, passes the guest's
// frames to the Network as copies, and hands the guest the Network's
// frames in order, each as much as its buffer holds; a frame or
// address the guest puts outside its memory is dropped.
func TestNetworkDeviceCarriesFramesBothWays(t *testing.T) {
	w := &wire{}
	k := newKernel(t, Config{Network: func(deliver func([]byte)) Network {
		w.deliver = deliver
		return w
	}})
	d, s := &devices{k: k}, newScratch(k)
	end := int64(len(s.mem))

	mac := s.alloc(6)
	if got := d.Wasm_driver_net_init(k.mod, int64(mac)); got != 0 || !bytes.Equal(s.mem[mac:mac+6], wireMAC[:]) {
		t.Fatalf("probe: %d, address %x; want %x", got, s.mem[mac:mac+6], wireMAC)
	}
	if got := d.Wasm_driver_net_init(k.mod, end-3); got >= 0 {
		t.Errorf("probe with the address outside the memory: %d, want a failure", got)
	}

	frame := s.put([]byte("a frame of the guest"))
	if got := d.Wasm_driver_net_send(k.mod, int64(frame), 20); got != 20 {
		t.Fatalf("send: %d", got)
	}
	copy(s.mem[frame:], "overwritten afterward")
	if got := d.Wasm_driver_net_send(k.mod, end-10, 20); got != 20 {
		t.Errorf("send of a frame outside the memory: %d, want it taken", got)
	}
	if sent := w.frames(); len(sent) != 1 || string(sent[0]) != "a frame of the guest" {
		t.Errorf("the network got %q, want the one frame as it was sent", sent)
	}

	w.deliver([]byte("first frame"))
	w.deliver([]byte("second"))
	if got := d.Wasm_driver_net_rx_len(k.mod); got != 11 {
		t.Errorf("rx_len: %d, want the first frame's 11 bytes", got)
	}
	buf := s.alloc(16)
	if got := d.Wasm_driver_net_recv(k.mod, int64(buf), 5); got != 11 || string(s.mem[buf:buf+6]) != "first\x00" {
		t.Errorf("recv into 5 bytes: %d, buffer %q; want 11 and %q", got, s.mem[buf:buf+6], "first")
	}
	if got := d.Wasm_driver_net_recv(k.mod, 0, 0); got != 6 {
		t.Errorf("recv without a buffer: %d, want the second frame's 6 bytes", got)
	}
	if got := d.Wasm_driver_net_recv(k.mod, int64(buf), 16); got != 0 {
		t.Errorf("recv with nothing queued: %d, want none", got)
	}

	// A guest that does not take its frames loses those beyond the
	// queue's bound.
	for range maxQueuedFrames + 10 {
		w.deliver([]byte("x"))
	}
	taken := 0
	for d.Wasm_driver_net_recv(k.mod, 0, 0) != 0 {
		taken++
	}
	if taken != maxQueuedFrames {
		t.Errorf("the guest got %d of %d frames, want the %d the queue holds", taken, maxQueuedFrames+10, maxQueuedFrames)
	}
}

// fastWire implements the optional batchOutputter, frameRecycler, and
// borrowedInput hooks on netDevice.
type fastWire struct {
	mu           sync.Mutex
	deliverBatch func([][]byte)
	recycled     int
	borrowed     [][]byte
}

func (w *fastWire) MAC() [6]byte                     { return wireMAC }
func (w *fastWire) Input([]byte)                     {}
func (w *fastWire) Close()                           {}
func (w *fastWire) SetBatchOutput(fn func([][]byte)) { w.deliverBatch = fn }
func (w *fastWire) Recycle([]byte) {
	w.mu.Lock()
	w.recycled++
	w.mu.Unlock()
}
func (w *fastWire) InputBorrowed(frame []byte) {
	w.mu.Lock()
	w.borrowed = append(w.borrowed, append([]byte(nil), frame...))
	w.mu.Unlock()
}

// deliverBatch queues frames under one lock, recycles received and
// overflow-dropped frames, InputBorrowed avoids extra copies, and
// irqNet is raised only when the queue transitions from empty.
func TestNetworkDeviceBatchRecycleAndIRQCoalescing(t *testing.T) {
	w := &fastWire{}
	k := newKernel(t, Config{Network: func(func([]byte)) Network { return w }})
	d, s := &devices{k: k}, newScratch(k)

	if w.deliverBatch == nil {
		t.Fatal("SetBatchOutput was not wired by netDevice.attach")
	}

	// InputBorrowed is preferred over Input when implemented.
	frame := s.put([]byte("borrowed"))
	d.Wasm_driver_net_send(k.mod, int64(frame), 8)
	if len(w.borrowed) != 1 || string(w.borrowed[0]) != "borrowed" {
		t.Fatalf("borrowed = %q, want [\"borrowed\"]", w.borrowed)
	}

	// Clear any initial IRQ state, then deliver a batch to an empty queue.
	k.pendingIRQs.Store(0)
	w.deliverBatch([][]byte{[]byte("one"), []byte("two")})
	if k.pendingIRQs.Swap(0)&(1<<irqNet) == 0 {
		t.Fatal("expected irqNet when queue transitioned from empty to non-empty")
	}

	// Delivering another batch while the queue is already non-empty must
	// not raise irqNet again.
	w.deliverBatch([][]byte{[]byte("three")})
	if got := k.pendingIRQs.Swap(0); got&(1<<irqNet) != 0 {
		t.Fatalf("unexpected irqNet while queue was non-empty: %#x", got)
	}

	// Drain all 3 frames and verify Recycle is called for each.
	buf := s.alloc(16)
	var got []string
	for {
		n := d.Wasm_driver_net_recv(k.mod, int64(buf), 16)
		if n == 0 {
			break
		}
		got = append(got, string(s.mem[buf:buf+uint32(n)]))
	}
	if len(got) != 3 || got[0] != "one" || got[1] != "two" || got[2] != "three" {
		t.Fatalf("received %q, want [one two three]", got)
	}
	if w.recycled != 3 {
		t.Fatalf("recycled = %d, want 3", w.recycled)
	}

	// Delivering after the queue is empty raises irqNet again.
	w.deliverBatch([][]byte{[]byte("four")})
	if k.pendingIRQs.Swap(0)&(1<<irqNet) == 0 {
		t.Fatal("expected irqNet after queue was drained and refilled")
	}
	d.Wasm_driver_net_recv(k.mod, 0, 0)

	// Overflow frames in deliverBatch are recycled.
	w.recycled = 0
	overflow := make([][]byte, maxQueuedFrames+5)
	for i := range overflow {
		overflow[i] = []byte("x")
	}
	w.deliverBatch(overflow)
	if w.recycled != 5 {
		t.Fatalf("overflow recycled = %d, want 5", w.recycled)
	}
	for d.Wasm_driver_net_recv(k.mod, 0, 0) != 0 {
	}
	if w.recycled != maxQueuedFrames+5 {
		t.Fatalf("total recycled = %d, want %d", w.recycled, maxQueuedFrames+5)
	}
}

// The AF_VSOCK driver's packets must lie in the guest's memory; a
// packet for the guest whose buffer does not is lost, and with nothing
// queued the driver gets nothing.
func TestVsockDeviceRefusesBuffersOutsideTheMemory(t *testing.T) {
	k := newKernel(t, Config{})
	d, s := &devices{k: k}, newScratch(k)
	end := int64(len(s.mem))
	header := s.alloc(64)
	if got := d.Wasm_driver_vsock_send(k.mod, end-10, int64(header), 0); got != eio {
		t.Errorf("send with the header outside the memory: %d, want EIO", got)
	}
	if got := d.Wasm_driver_vsock_send(k.mod, int64(header), end-2, 100); got != eio {
		t.Errorf("send with the payload outside the memory: %d, want EIO", got)
	}
	buf := s.alloc(64)
	if got := d.Wasm_driver_vsock_recv(k.mod, int64(buf), 64); got != 0 {
		t.Errorf("recv with nothing queued: %d, want none", got)
	}
	k.vsock.deliver([]byte("a packet"))
	if got := d.Wasm_driver_vsock_recv(k.mod, end-2, 64); got != eio {
		t.Errorf("recv into a buffer outside the memory: %d, want EIO", got)
	}
	if got := d.Wasm_driver_vsock_rx_len(k.mod); got != 0 {
		t.Errorf("rx_len after the lost packet: %d, want none", got)
	}
}
