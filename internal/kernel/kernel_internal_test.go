package kernel

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/goccy/linuxwasm2go/base"
)

// New refuses disks the kernel cannot take: more than it has device
// names for, one without content, one of no size or a size that is not
// whole sectors.
func TestNewRefusesDisksTheKernelCannotTake(t *testing.T) {
	disk := Disk{Reader: bytes.NewReader(make([]byte, 1024)), Size: 1024}
	for name, disks := range map[string][]Disk{
		"too many disks":      make([]Disk, maxDisks+1),
		"a disk without data": {{Size: 1024}},
		"a disk of no size":   {{Reader: disk.Reader}},
		"a partial sector":    {disk, {Reader: disk.Reader, Size: 1000}},
	} {
		if k, err := New(Config{MemoryBytes: 128 << 20, Disks: disks}); err == nil {
			if err := k.Close(); err != nil {
				t.Error(err)
			}
			t.Errorf("New accepted %s", name)
		}
	}
}

// A trap in the kernel's code, which the generated code raises as a
// panic, ends Run with the trap as its error.
func TestTrapEndsRunWithAnError(t *testing.T) {
	k := newKernel(t, Config{})
	trap := errors.New("integer divide by zero")
	k.entry = func(*base.Module) { panic(trap) }
	_, err := k.Run(context.Background())
	if !errors.Is(err, errTrap) || !errors.Is(err, trap) {
		t.Fatalf("Run = %v, want the trap", err)
	}
}

// A switch to a task the host has no stack for is a trap: the stacks
// that wait are unwound, and the kernel ends with the fault.
func TestSwitchToAnUnknownTaskIsATrap(t *testing.T) {
	k := newKernel(t, Config{})
	unwound := false
	k.tasks.spawn(func() {
		defer func() {
			if r := recover(); r != nil {
				_, unwound = r.(stackDropped)
				panic(r)
			}
		}()
		k.tasks.switchTo(k.mod, 0x1000, 0x2000, false, false)
	})
	k.tasks.running.Wait()
	if !errors.Is(k.fault, errTrap) {
		t.Errorf("fault %v, want a trap naming the task", k.fault)
	}
	if !unwound {
		t.Error("the stack that switched away was not unwound")
	}
}

// A task that switches after the kernel has ended unwinds its stack
// there, and the kernel's end stays an orderly one.
func TestSwitchAfterTheEndUnwinds(t *testing.T) {
	k := newKernel(t, Config{})
	k.exit(Result{Kind: ExitHalt})
	k.tasks.spawn(func() {
		k.tasks.switchTo(k.mod, 0x1000, 0x2000, false, false)
		panic("switchTo returned in an ended kernel")
	})
	k.tasks.running.Wait()
	if k.fault != nil || k.result.Kind != ExitHalt {
		t.Errorf("fault %v, result %+v; want no fault and the halt", k.fault, k.result)
	}
}
