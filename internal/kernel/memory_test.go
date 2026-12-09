package kernel

import (
	"errors"
	"runtime/debug"
	"testing"
	"time"
	"unsafe"

	"github.com/goccy/linuxwasm2go"
	"github.com/goccy/linuxwasm2go/base"
)

// faults reports whether reading the byte at offset from the start of
// the guest memory faults.
func faults(mem []byte, offset uint64) (faulted bool) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer func() {
		if recover() != nil {
			faulted = true
		}
	}()
	sink = *(*byte)(unsafe.Add(unsafe.Pointer(unsafe.SliceData(mem)), uintptr(offset)))
	return false
}

// sink keeps the probe read of faults from being optimized away.
var sink byte

// The kernel addresses its memory with 32-bit addresses and static
// offsets and no bounds checks, so the sandbox relies on every address
// they can form, up to 2^33 - 2 from the start of the memory, being either
// guest RAM or an inaccessible page.
func TestAddressesPastGuestMemoryAreInaccessible(t *testing.T) {
	if !base.GuardedLinearMemory {
		t.Skip("on this host the guest memory is no guarded reservation")
	}
	const size = 64 << 20
	k, err := New(Config{MemoryBytes: size})
	if err != nil {
		t.Fatal(err)
	}
	mem := k.mod.Memory
	if len(mem) != size {
		t.Fatalf("guest memory is %d bytes, want %d", len(mem), size)
	}
	for _, offset := range []uint64{0, size - 1} {
		if faults(mem, offset) {
			t.Errorf("reading guest memory at offset %#x faulted", offset)
		}
	}
	for _, offset := range []uint64{size, size + pageSize, 1 << 30, 1 << 31, 1<<32 - 1, 1 << 32, 1<<33 - 2} {
		if !faults(mem, offset) {
			t.Errorf("reading past guest memory at offset %#x did not fault", offset)
		}
	}
}

// Guest code that reaches past guest memory ends the run with an error
// instead of touching host memory or ending the process. The task is
// entered here with a task pointer far outside the guest's RAM, which
// the kernel dereferences at once.
func TestAccessPastGuestMemoryInGuestCodeIsATrap(t *testing.T) {
	if !base.GuardedLinearMemory {
		t.Skip("on this host the guest memory is no guarded reservation")
	}
	k, err := New(Config{MemoryBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}
	const outside = 0xf000_0000
	k.tasks.spawn(func() { linuxwasm2go.RetFromFork(k.mod, outside, outside) })
	select {
	case <-k.done:
	case <-time.After(time.Minute):
		t.Fatal("the task neither trapped nor ended")
	}
	if !errors.Is(k.fault, errTrap) {
		t.Fatalf("fault = %v, want a trap", k.fault)
	}
	if err := k.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}
