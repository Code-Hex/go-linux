package kernel

import (
	"encoding/binary"

	"github.com/goccy/linuxwasm2go"
)

// Host interrupt lines: bits of the kernel's wasm_host_irqs word.
const (
	irqNet   = 2
	irqVsock = 6
	// irqSnapshot asks the kernel to bring every task to rest and call
	// wasm_snapshot_point; irqDropCaches, set with it, to write back
	// and drop its file caches first.
	irqSnapshot   = 8
	irqDropCaches = 11
)

// raiseIRQ asks for the interrupt and ends an idle wait. It may be
// called from any goroutine.
//
// Guest memory belongs to the goroutine that runs kernel code, so the
// bit is not written here: it is kept in pendingIRQs and written by
// deliverIRQs, which the kernel's goroutine calls from the imports the
// kernel makes right before it looks at the word (the clock read at the
// end of every slice and at its reschedule points, the idle wait, the
// yield).
func (k *Kernel) raiseIRQ(line uint) { k.raiseIRQs(1 << line) }

// raiseIRQs raises several interrupts so that the kernel sees them
// together.
func (k *Kernel) raiseIRQs(bits uint32) {
	k.pendingIRQs.Or(bits)
	k.wakeIdle()
}

// deliverIRQs writes the pending interrupt bits into the kernel's word.
// Only the goroutine that runs kernel code calls it.
func (k *Kernel) deliverIRQs() {
	bits := k.pendingIRQs.Swap(0)
	if bits == 0 {
		return
	}
	word := k.mod.Memory[uint32(linuxwasm2go.WasmHostIrqs(k.mod)):]
	binary.LittleEndian.PutUint32(word, binary.LittleEndian.Uint32(word)|bits)
}
