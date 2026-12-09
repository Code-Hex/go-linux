package kernel

import (
	"errors"
	"testing"

	"github.com/goccy/linuxwasm2go"
	"github.com/goccy/linuxwasm2go/base"
)

// A stack that the step budget stops after Close (base.ErrInterrupted,
// from Close's Interrupt) ends the kernel's run without a fault; the
// same stop while the kernel runs is a fault, since nothing but Close
// interrupts the kernel.
func TestInterruptedStack(t *testing.T) {
	for _, c := range []struct {
		name      string
		closed    bool
		wantFault bool
	}{
		{name: "after Close", closed: true, wantFault: false},
		{name: "while running", closed: false, wantFault: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			k, err := New(Config{MemoryBytes: 128 << 20})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				k.exit(Result{Kind: ExitStopped})
				k.tasks.running.Wait()
				linuxwasm2go.ReleaseMemory(k.mod)
			}()
			if c.closed {
				k.exit(Result{Kind: ExitStopped})
			}
			k.tasks.spawn(func() { panic(base.ErrInterrupted) })
			k.tasks.running.Wait()
			if got := k.fault != nil && errors.Is(k.fault, errTrap); got != c.wantFault {
				t.Errorf("fault %v, want one: %v", k.fault, c.wantFault)
			}
		})
	}
}
