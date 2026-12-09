//go:build !((darwin || linux) && arm64)

package jit

// Code is a compiled function in executable memory; there is none on
// this platform.
type Code struct{}

// Load fails: the code generator targets arm64 only.
func Load(*Program) (*Code, error) { return nil, ErrUnavailable }

// Free does nothing.
func (c *Code) Free() {}

// Call is never reached: Load gives no Code.
func (c *Code) Call(*Frame, []byte, [NumParams]int64, func()) (int64, error) {
	return 0, ErrUnavailable
}

func selfTest() error { return ErrUnavailable }

// ranChecked is never true: no code runs here.
func (c *Code) ranChecked() bool { return false }
