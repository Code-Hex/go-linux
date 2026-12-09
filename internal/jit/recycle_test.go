//go:build (darwin || linux) && arm64

package jit

import "testing"

// Past the fresh address space for code, code goes to addresses freed
// code held, and runs with an instruction barrier first; it runs as any
// other.
func TestCodeAtRecycledAddresses(t *testing.T) {
	requireNative(t)
	compileReturning := func(v byte) *Program {
		f, err := Parse(assembleModule(nil, []byte{opI64Const, v, opEnd}, 1, false), genMemSize)
		if err != nil {
			t.Fatal(err)
		}
		p, err := Compile(f, genMemSize)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	first, err := Load(compileReturning(1))
	if err != nil {
		t.Fatal(err)
	}
	first.Free()
	arena.Lock()
	old := maxCodeAddressSpace
	maxCodeAddressSpace = arena.reserved
	arena.rest = nil
	arena.Unlock()
	defer func() {
		arena.Lock()
		maxCodeAddressSpace = old
		arena.Unlock()
	}()
	mem := make([]byte, genMemSize)
	var fr Frame
	for v := range byte(20) {
		c, err := Load(compileReturning(v + 2))
		if err != nil {
			t.Fatal(err)
		}
		if !c.recycled {
			t.Fatal("code at fresh addresses past their limit")
		}
		got, err := c.Call(&fr, mem, [NumParams]int64{}, nil)
		if err != nil || got != int64(v+2) {
			t.Fatalf("recycled code returned %d, %v; want %d", got, err, v+2)
		}
		c.Free()
	}
}
