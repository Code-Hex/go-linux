package kernel

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/goccy/linuxwasm2go"
)

// snapshotCall is a Snapshot call running on its own goroutine.
type snapshotCall struct {
	done chan struct{}
	snap *Snapshot
	err  error
}

func callSnapshot(ctx context.Context, k *Kernel) *snapshotCall {
	c := &snapshotCall{done: make(chan struct{})}
	go func() {
		defer close(c.done)
		c.snap, c.err = k.Snapshot(ctx)
	}()
	return c
}

func (c *snapshotCall) wait(t *testing.T) (*Snapshot, error) {
	t.Helper()
	received(t, c.done)
	return c.snap, c.err
}

// received is the next value of ch, which a minute at most is waited
// for: what does not come is a failure, not a wait for the test's
// timeout.
func received[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(time.Minute):
		t.Fatal("nothing came in a minute")
		var none T
		return none
	}
}

// waiting returns once a Snapshot call's request is in the kernel's
// slot, and leaves it there: the request is taken and put back, as only
// the test takes requests of a kernel that does not run.
func waiting(t *testing.T, k *Kernel) *snapshotRequest {
	t.Helper()
	req := received(t, k.snapshots)
	k.snapshots <- req
	return req
}

// A Snapshot call that finds another's request waiting gives up when
// its context ends; one whose request waits gives up when the kernel
// ends. Neither has a snapshot.
func TestSnapshotCallsGiveUp(t *testing.T) {
	k := newKernel(t, Config{})
	first := callSnapshot(context.Background(), k)
	waiting(t, k)

	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if snap, err := k.Snapshot(ended); !errors.Is(err, context.Canceled) || snap != nil {
		t.Errorf("a call behind a waiting request, its context ended: %v, %v; want context.Canceled", snap, err)
	}

	if err := k.Close(); err != nil {
		t.Fatal(err)
	}
	if snap, err := first.wait(t); !errors.Is(err, errNotRunning) || snap != nil {
		t.Errorf("the waiting call, the kernel closed: %v, %v; want errNotRunning", snap, err)
	}
	if len(k.snapshots) != 0 {
		t.Error("the call that gave up left its request behind")
	}
}

// A caller that gives up after the kernel took its request leaves the
// next caller's request waiting: the next snapshot point answers that
// one.
func TestGivingUpLeavesTheNextCallersRequest(t *testing.T) {
	k := newKernel(t, Config{})
	d := &devices{k: k}
	ctx, cancel := context.WithCancel(context.Background())
	first := callSnapshot(ctx, k)
	// The kernel takes the first request, and its snapshot cycle runs.
	taken := received(t, k.snapshots)
	second := callSnapshot(context.Background(), k)
	waiting(t, k)

	cancel()
	if _, err := first.wait(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("the first call: %v, want context.Canceled", err)
	}
	// The cycle of the first request ends: its answer goes nowhere.
	taken.done <- snapshotOutcome{err: ErrNotParked}

	s := newScratch(k)
	blocker := s.put([]byte("kworker/0:1\x00"))
	if got := d.Wasm_snapshot_point(k.mod, -16, int64(blocker), 0, 0); got != 0 {
		t.Fatalf("snapshot point: %d", got)
	}
	_, err := second.wait(t)
	if !errors.Is(err, ErrNotParked) {
		t.Errorf("the second call: %v, want ErrNotParked", err)
	}
}

// A snapshot point answers the request that waits: a failed cycle with
// the task that did not come to rest ("?" when its name is not in the
// guest's memory), a map of free pages outside the memory with an
// error, and a cycle that succeeded with the memory.
func TestSnapshotPointAnswersTheWaitingRequest(t *testing.T) {
	k := newKernel(t, Config{})
	d, s := &devices{k: k}, newScratch(k)
	end := int64(len(s.mem))

	call := callSnapshot(context.Background(), k)
	waiting(t, k)
	if got := d.Wasm_snapshot_point(k.mod, -16, end+100, 0, 0); got != 0 {
		t.Fatalf("snapshot point: %d", got)
	}
	if _, err := call.wait(t); !errors.Is(err, ErrNotParked) {
		t.Errorf("a failed cycle with the task's name outside the memory: %v, want ErrNotParked for task ?", err)
	}

	call = callSnapshot(context.Background(), k)
	waiting(t, k)
	if got := d.Wasm_snapshot_point(k.mod, 0, 0, end-2, 1<<20); got != 0 {
		t.Fatalf("snapshot point: %d", got)
	}
	if snap, err := call.wait(t); err == nil || snap != nil {
		t.Errorf("a cycle whose free page map lies outside the memory: %v, %v; want an error", snap, err)
	}

	call = callSnapshot(context.Background(), k)
	waiting(t, k)
	if got := d.Wasm_snapshot_point(k.mod, 0, 0, 0, 0); got != 0 {
		t.Fatalf("snapshot point: %d", got)
	}
	snap, err := call.wait(t)
	if err != nil {
		t.Fatal(err)
	}
	if err := snap.Validate(); err != nil || snap.MemoryBytes != uint64(len(s.mem)) || snap.Network || len(snap.Pages) == 0 {
		t.Errorf("snapshot of %d bytes in %d runs, network %v, valid: %v; want the %d bytes of a kernel without a network",
			snap.MemoryBytes, len(snap.Pages), snap.Network, err, len(s.mem))
	}
	if got := d.Wasm_snapshot_point(k.mod, 0, 0, 0, 0); got != ebusy {
		t.Errorf("a snapshot point nothing waits for: %d, want EBUSY", got)
	}
}

// A snapshot restores only with the devices it was saved with: a
// network device exactly when it had one, disks New accepts.
func TestRestoreNeedsTheSnapshotsDevices(t *testing.T) {
	network := func(func([]byte)) Network { return &wire{} }
	withNetwork := &Snapshot{Kernel: linuxwasm2go.KernelDigest, MemoryBytes: 128 << 20, Network: true}
	without := &Snapshot{Kernel: linuxwasm2go.KernelDigest, MemoryBytes: 128 << 20}
	for name, c := range map[string]struct {
		cfg  Config
		snap *Snapshot
	}{
		"a network the configuration lacks": {Config{}, withNetwork},
		"a network the snapshot lacks":      {Config{Network: network}, without},
		"a disk without content":            {Config{Disks: []Disk{{Size: 512}}}, without},
	} {
		if k, err := Restore(c.cfg, c.snap); err == nil {
			if err := k.Close(); err != nil {
				t.Error(err)
			}
			t.Errorf("Restore accepted %s", name)
		}
	}
	k, err := Restore(Config{Network: network}, withNetwork)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.Close(); err != nil {
		t.Error(err)
	}
}
