package kernel

import (
	"time"

	"github.com/goccy/go-linux/internal/jit"
	"github.com/goccy/linuxwasm2go/base"
)

// The guest CPU's JIT (kwemu) translates hot guest code into small wasm
// modules and asks its host to compile and install them in its function
// table (unkernel's .agents/kwemu.md, "Host contract"). With Config.JIT
// this host compiles them to native code (package jit); without it, or
// where native code cannot run, it offers no JIT and the guest CPU stays
// on its interpreter.

// kw_host_jit_caps bits.
const (
	// jitCapAvailable: the host compiles. The other bits stay clear: a
	// 64-bit memory, not eager, not shared, no function table (kwemu
	// then hands the ops it would call the interpreter for back
	// instead), no SIMD.
	jitCapAvailable = 1
)

// jitSlots is the size of kwemu's slot pool: the last entries of the
// function table, stubs of the compiled functions' type.
const jitSlots = 1024

// jitFunc is the type of a compiled function in the kernel's table.
type jitFunc = func(*base.Module, int64, int64, int64, int64) int64

// JITStats counts what the JIT host did.
type JITStats struct {
	// Enabled: Config.JIT is set and native code runs here.
	Enabled bool
	// Compiled modules, and those of them installed now.
	Compiled, Live int
	// Freed modules: replaced, evicted or dropped by kwemu.
	Freed int
	// Refused modules (kwemu interprets those blocks), and refused
	// calls.
	Refused int
	// WasmBytes and CodeBytes are the sizes of the compiled modules and
	// of their machine code.
	WasmBytes, CodeBytes int
	// CompileTime is the time spent compiling and loading.
	CompileTime time.Duration
}

// jitHost is the host side of kwemu's JIT for one kernel.
type jitHost struct {
	k *Kernel
	// frame is the memory compiled code runs with. The kernel has one
	// CPU and compiled code calls nothing, so at most one call runs at
	// a time and they share it.
	frame *jit.Frame
	// slots holds the slots that have a compiled function, with what
	// the slot held before the first compile into it.
	slots map[int32]*jitSlot
	stats JITStats
}

type jitSlot struct {
	stub any
	code *jit.Code
}

func newJITHost(k *Kernel) *jitHost {
	h := &jitHost{k: k, slots: map[int32]*jitSlot{}}
	h.stats.Enabled = k.cfg.JIT && jit.Available() == nil
	if h.stats.Enabled {
		h.frame = new(jit.Frame)
	}
	return h
}

func (h *jitHost) caps() int32 {
	if !h.stats.Enabled {
		return 0
	}
	return jitCapAvailable
}

// memory is the kernel's memory, as long as its current size.
func memory(m *base.Module) []byte {
	mem := m.Memory
	if n := m.MemSize.Load(); uint64(len(mem)) > n {
		mem = mem[:n]
	}
	return mem
}

// compile compiles the module at [ptr, ptr+n) of the kernel's memory
// into slot. The bytes are the guest's and may be anything: whatever
// fails refuses the module (-1), and kwemu interprets that block.
func (h *jitHost) compile(m *base.Module, ptr, n int64, slot int32) int32 {
	if !h.stats.Enabled {
		h.stats.Refused++
		return -1
	}
	start := time.Now()
	mem := memory(m)
	if ptr < 0 || n <= 0 || n > jit.MaxModuleBytes || uint64(ptr) > uint64(len(mem)) || uint64(n) > uint64(len(mem))-uint64(ptr) {
		h.stats.Refused++
		return -1
	}
	if !h.slotUsable(m, slot) {
		h.stats.Refused++
		return -1
	}
	// A copy: what is compiled is what was validated.
	module := append([]byte(nil), mem[ptr:ptr+n]...)
	f, err := jit.Parse(module, uint64(len(mem)))
	if err != nil {
		h.stats.Refused++
		return -1
	}
	p, err := jit.Compile(f, uint64(len(mem)))
	if err != nil {
		h.stats.Refused++
		return -1
	}
	code, err := jit.Load(p)
	if err != nil {
		h.stats.Refused++
		return -1
	}
	s := h.slots[slot]
	if s == nil {
		s = &jitSlot{stub: m.T0[slot]}
		h.slots[slot] = s
	} else {
		// kw_cpu_init forgets slots without freeing them: a compile
		// into an installed slot replaces its code.
		s.code.Free()
		h.stats.Freed++
	}
	s.code = code
	m.T0[slot] = jitFunc(func(m *base.Module, x, cpu, irqp, jl int64) int64 {
		return h.call(code, m, x, cpu, irqp, jl)
	})
	h.stats.Compiled++
	h.stats.Live = len(h.slots)
	h.stats.WasmBytes += len(module)
	h.stats.CodeBytes += 4 * len(p.Code)
	h.stats.CompileTime += time.Since(start)
	return 0
}

// slotUsable says whether slot is one of kwemu's: among the last
// jitSlots entries of the table, holding a stub of the compiled
// functions' type or code of ours.
func (h *jitHost) slotUsable(m *base.Module, slot int32) bool {
	if slot <= 0 || int(slot) >= len(m.T0) || int(slot) < len(m.T0)-jitSlots {
		return false
	}
	if _, ok := h.slots[slot]; ok {
		return true
	}
	_, ok := m.T0[slot].(jitFunc)
	return ok
}

// free puts back the stub of a slot that has a compiled function.
// kwemu frees only between calls of compiled code, which calls nothing,
// so the code is not running.
func (h *jitHost) free(m *base.Module, slot int32) {
	s, ok := h.slots[slot]
	if !ok {
		h.stats.Refused++
		return
	}
	m.T0[slot] = s.stub
	s.code.Free()
	delete(h.slots, slot)
	h.stats.Freed++
	h.stats.Live = len(h.slots)
}

// call runs a compiled function. A trap in it ends the kernel as a trap
// in the kernel's own code does.
func (h *jitHost) call(code *jit.Code, m *base.Module, x, cpu, irqp, jl int64) int64 {
	r, err := code.Call(h.frame, memory(m), [jit.NumParams]int64{x, cpu, irqp, jl}, h.yield)
	if err != nil {
		panic(err)
	}
	return r
}

// yield runs each time compiled code has spent its budget, between two
// stretches of it: a kernel that has ended (Close) unwinds the stack
// here, even if its code never leaves a loop.
func (h *jitHost) yield() {
	if h.k.exited() {
		panic(stackDropped{})
	}
}

// release frees every compiled function; the kernel no longer runs.
func (h *jitHost) release() {
	for slot, s := range h.slots {
		s.code.Free()
		delete(h.slots, slot)
	}
}

// JITStats reports what the JIT host has done. Call it after Close, or
// from the kernel's own goroutines.
func (k *Kernel) JITStats() JITStats {
	return k.jit.stats
}
