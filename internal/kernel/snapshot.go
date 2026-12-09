package kernel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/goccy/linuxwasm2go"
	"github.com/goccy/linuxwasm2go/base"
)

// guestPageSize is the size of a page of the guest's memory, the unit
// of a snapshot's contents.
const guestPageSize = 4096

// ebusy is what the kernel is answered at a snapshot point nothing
// waits for.
const ebusy = -16

// Snapshot is a kernel saved at a point where every task's whole state
// was in its memory: the memory and the few values the host held for
// it. Restore continues it in a new instance.
//
// It does not hold what lies outside the kernel. The disks are not
// copied: a restore needs disks with the content they had. Connections
// do not survive: the restored kernel resets its AF_VSOCK connections
// (its listeners stay), and the network's connections find no peer.
// Console input the guest had not read is not kept.
type Snapshot struct {
	// Kernel names the kernel build the memory belongs to
	// (linuxwasm2go.KernelDigest); no other build can resume it.
	Kernel string
	// MemoryBytes is the size of the guest's memory.
	MemoryBytes uint64
	// Pages are the parts of the memory that are not zero, in
	// ascending order, each a whole number of guest pages.
	Pages []PageRun
	// MonotonicNs is the guest's monotonic clock at the snapshot; a
	// restored kernel's clock goes on from it.
	MonotonicNs uint64
	// Vsock is what the kernel's AF_VSOCK driver told the host when it
	// started, which a restored kernel does not tell again.
	Vsock VsockState
	// Network says whether the kernel had a network device. A restore
	// needs the same: the kernel keeps the drivers it booted with.
	Network bool
}

// PageRun is a run of consecutive guest pages of a Snapshot.
type PageRun struct {
	// Offset is where the run starts in the guest's memory.
	Offset uint64
	// Data is the run's content.
	Data []byte
}

// VsockState is what the kernel's AF_VSOCK driver announced.
type VsockState struct {
	// Ready says the driver had started; the other fields are its
	// announcement.
	Ready     bool   `json:"ready"`
	GuestCID  uint64 `json:"guestCID"`
	MaxPacket int    `json:"maxPacket"`
}

// ErrNotParked reports a snapshot the kernel gave up: one of its tasks
// did not come to rest in time (it is stopped or traced, or waits
// inside the kernel for something that does not come). The kernel runs
// on as before.
var ErrNotParked = errors.New("kernel: a task did not come to rest for the snapshot")

// errNotRunning reports a snapshot asked of a kernel that has ended.
var errNotRunning = errors.New("kernel: not running")

// snapshotRequest is one Snapshot call waiting for the kernel's
// snapshot point.
type snapshotRequest struct {
	// done receives the outcome; it has room for it, so the kernel
	// never waits for a caller that gave up.
	done chan snapshotOutcome
}

type snapshotOutcome struct {
	snapshot *Snapshot
	err      error
}

// Snapshot saves the kernel and lets it run on. The kernel brings every
// task to rest, which takes about a millisecond on an idle guest and up
// to two seconds when a task does not come to rest (ErrNotParked);
// nothing runs in the guest while its memory is copied. Programs see
// the pause as a signal-less interruption: a few system calls that
// cannot be restarted (epoll_wait, sigtimedwait, a socket call with a
// timeout) return EINTR once.
//
// The guest first writes its dirty file data back and drops its clean
// file cache, so the snapshot does not hold what the disks hold; the
// guest reads those files again when it next needs them.
func (k *Kernel) Snapshot(ctx context.Context) (*Snapshot, error) {
	req := &snapshotRequest{done: make(chan snapshotOutcome, 1)}
	// One request waits at a time: the next caller waits here for the
	// kernel to take it.
	select {
	case k.snapshots <- req:
	case <-k.done:
		return nil, errNotRunning
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	k.raiseIRQs(1<<irqSnapshot | 1<<irqDropCaches)
	select {
	case out := <-req.done:
		return out.snapshot, out.err
	case <-k.done:
		k.withdraw(req)
		return nil, errNotRunning
	case <-ctx.Done():
		k.withdraw(req)
		return nil, ctx.Err()
	}
}

// withdraw takes back a request its caller no longer waits for, unless
// the kernel already took it. The cycle the request started still
// ends at a snapshot point, which then serves the next request or is
// answered that nothing waits.
func (k *Kernel) withdraw(req *snapshotRequest) {
	select {
	case waiting := <-k.snapshots:
		if waiting != req {
			// The kernel took req, and another caller's request
			// followed it.
			k.snapshots <- waiting
		}
	default:
	}
}

// Wasm_snapshot_point ends a snapshot cycle. With result 0 the kernel
// stands at its consistent point: every task is at rest and nothing of
// their state is on a stack, so the memory, copied during this call, is
// the whole kernel. Otherwise the cycle failed, and blocker names the
// task that did not come to rest. freeMap has one bit per guest page,
// least significant first, for the first freeBits pages: a set bit is a
// page the kernel has free, whose content nothing reads.
func (d *devices) Wasm_snapshot_point(m *base.Module, result int32, blocker, freeMap, freeBits int64) int32 {
	k := d.k
	var req *snapshotRequest
	select {
	case req = <-k.snapshots:
	default:
		return ebusy
	}
	if result != 0 {
		// The task's name is for a person to read: "?" when the kernel's
		// pointer to it is outside the guest's memory.
		task, named := guestString(m.Memory, uint64(blocker), 64)
		if !named {
			task = "?"
		}
		req.done <- snapshotOutcome{err: fmt.Errorf("%w (errno %d, task %s)", ErrNotParked, -result, task)}
		return 0
	}
	mem := m.Memory
	var free []byte
	if bits := uint64(freeBits); bits > 0 {
		var ok bool
		if free, ok = guestBytes(mem, uint64(freeMap), (bits+7)/8); !ok {
			req.done <- snapshotOutcome{err: errors.New("kernel: the snapshot's map of free pages lies outside the guest's memory")}
			return 0
		}
	}
	snap := &Snapshot{
		Kernel:      linuxwasm2go.KernelDigest,
		MemoryBytes: uint64(len(mem)),
		Pages:       copyPages(mem, free, uint64(freeBits)),
		MonotonicNs: k.monotonicNs(),
		Network:     k.net != nil,
	}
	snap.Vsock.GuestCID, snap.Vsock.MaxPacket, snap.Vsock.Ready = k.vsock.host.Announced()
	req.done <- snapshotOutcome{snapshot: snap}
	return 0
}

// guestString reads the NUL-terminated string of at most max bytes at
// addr of the guest's memory, and says whether addr is in it. (A task's
// name may be empty: an empty string is not the absence of one.)
func guestString(mem []byte, addr, max uint64) (string, bool) {
	if addr >= uint64(len(mem)) {
		return "", false
	}
	text := mem[addr:min(addr+max, uint64(len(mem)))]
	if end := bytes.IndexByte(text, 0); end >= 0 {
		text = text[:end]
	}
	return string(text), true
}

var zeroPage [guestPageSize]byte

// copyPages copies the pages of mem that hold something: not the ones
// free marks (bit i of free is page i, for the first bits pages), and
// not the ones that are all zero. A restore gives both zeros.
func copyPages(mem, free []byte, bits uint64) []PageRun {
	pages := uint64(len(mem)) / guestPageSize
	held := func(page uint64) bool {
		if page < bits && free[page/8]&(1<<(page%8)) != 0 {
			return false
		}
		return !bytes.Equal(mem[page*guestPageSize:(page+1)*guestPageSize], zeroPage[:])
	}
	// The runs share one buffer, grown as pages are found: most of a
	// machine's memory is free or zero.
	type span struct{ first, count uint64 }
	var spans []span
	var total uint64
	for page := uint64(0); page < pages; page++ {
		if !held(page) {
			continue
		}
		if n := len(spans); n > 0 && spans[n-1].first+spans[n-1].count == page {
			spans[n-1].count++
		} else {
			spans = append(spans, span{first: page, count: 1})
		}
		total++
	}
	buf := make([]byte, 0, total*guestPageSize)
	runs := make([]PageRun, len(spans))
	for i, s := range spans {
		start := len(buf)
		buf = append(buf, mem[s.first*guestPageSize:(s.first+s.count)*guestPageSize]...)
		runs[i] = PageRun{Offset: s.first * guestPageSize, Data: buf[start:len(buf):len(buf)]}
	}
	return runs
}

// Validate reports what keeps the snapshot from being a memory of this
// kernel build: a snapshot may come from a file anyone wrote.
func (s *Snapshot) Validate() error {
	if s.Kernel != linuxwasm2go.KernelDigest {
		return fmt.Errorf("kernel: the snapshot was saved by another kernel build (%.12s, this one is %.12s)", s.Kernel, linuxwasm2go.KernelDigest)
	}
	if s.MemoryBytes < linuxwasm2go.InitialMemoryBytes || s.MemoryBytes%pageSize != 0 {
		return fmt.Errorf("kernel: the snapshot's memory size %d is not one of this kernel", s.MemoryBytes)
	}
	end := uint64(0)
	for _, run := range s.Pages {
		size := uint64(len(run.Data))
		if run.Offset%guestPageSize != 0 || size == 0 || size%guestPageSize != 0 {
			return errors.New("kernel: the snapshot's memory is not made of whole pages")
		}
		if run.Offset < end || run.Offset > s.MemoryBytes || size > s.MemoryBytes-run.Offset {
			return errors.New("kernel: the snapshot's memory runs are out of order or outside the memory")
		}
		end = run.Offset + size
	}
	return nil
}

// Restore instantiates the kernel a snapshot saved, ready to Run on
// from the snapshot. cfg is what New takes, with these differences:
// MemoryBytes must be the snapshot's size or zero, Cmdline and Initrd
// are not used (the kernel has booted), Disks must hold what they held
// at the snapshot, and Network must be set exactly when the snapshot
// had a network device.
//
// The restored kernel sets its wall clock to the host's, continues its
// monotonic clock from the snapshot, reseeds its random number
// generator, and resets every AF_VSOCK connection the saved kernel had.
func Restore(cfg Config, s *Snapshot) (*Kernel, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if cfg.MemoryBytes == 0 {
		cfg.MemoryBytes = s.MemoryBytes
	}
	if cfg.MemoryBytes != s.MemoryBytes {
		return nil, fmt.Errorf("kernel: the snapshot has %d bytes of memory, the configuration asks for %d", s.MemoryBytes, cfg.MemoryBytes)
	}
	if had := s.Network; had != (cfg.Network != nil) {
		if had {
			return nil, errors.New("kernel: the snapshot has a network device, the configuration has none")
		}
		return nil, errors.New("kernel: the snapshot has no network device, the configuration has one")
	}
	k, err := New(cfg)
	if err != nil {
		return nil, err
	}
	mem := k.mod.Memory
	// The new instance's memory holds the kernel image as it is before
	// boot; beyond it the memory is zero.
	clear(mem[:linuxwasm2go.InitialMemoryBytes])
	for _, run := range s.Pages {
		copy(mem[run.Offset:], run.Data)
	}
	// Interrupts raised for the saved kernel are gone with their host.
	clear(mem[uint32(linuxwasm2go.WasmHostIrqs(k.mod)):][:4])
	if s.Vsock.Ready {
		k.vsock.host.GuestReady(s.Vsock.GuestCID, s.Vsock.MaxPacket)
	}
	k.start = time.Now().Add(-time.Duration(s.MonotonicNs))
	k.entry = linuxwasm2go.KwResume
	return k, nil
}
