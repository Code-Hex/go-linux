package jit

import (
	"errors"
	"fmt"
	"sync"
)

// Frame is the memory a function runs with: its locals, then the
// canonical places of its operand stack. It holds only wasm values.
type Frame [FrameSlots]uint64

// Trap is a wasm trap the code stopped at.
type Trap uint64

const (
	TrapOutOfBounds     = Trap(statusTrapOutOfBounds)
	TrapDivideByZero    = Trap(statusTrapDivideByZero)
	TrapIntegerOverflow = Trap(statusTrapIntegerOverflow)
	TrapUnreachable     = Trap(statusTrapUnreachable)
)

func (t Trap) Error() string {
	switch t {
	case TrapOutOfBounds:
		return "wasm: memory access out of bounds"
	case TrapDivideByZero:
		return "wasm: integer divide by zero"
	case TrapIntegerOverflow:
		return "wasm: integer overflow"
	case TrapUnreachable:
		return "wasm: unreachable"
	}
	return fmt.Sprintf("wasm: trap %d", uint64(t))
}

// defaultBudget is how much code (in instructions, roughly) a function
// runs before it returns to Go and is resumed: a few milliseconds at
// most, which bounds how long it can keep a stop of the world waiting.
const defaultBudget = 1 << 22

// budget is defaultBudget, lowered by tests to suspend often.
var budget int64 = defaultBudget

// ErrUnavailable is returned by Available on a platform where the JIT
// cannot run: not arm64, no executable memory without cgo, or a process
// that may not map memory executable.
var ErrUnavailable = errors.New("jit: native code is not available here")

var availability struct {
	once sync.Once
	err  error
}

// Available reports whether compiled code can run in this process,
// nil when it can. It runs a small function once to find out.
func Available() error {
	availability.once.Do(func() { availability.err = selfTest() })
	return availability.err
}
