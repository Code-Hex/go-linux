package jit

import (
	"fmt"
	"math/rand"
	"testing"
)

// boundaryBody is a function that makes the access op at offset off
// three times, its address either parameter 0 as is (a parameter base)
// or parameter 0 plus 0 (a value the code tests at the access), and
// returns what the loads read (or 0 after the stores).
func boundaryBody(op byte, off uint64, viaBase bool) []byte {
	_, load, t, _ := memAccess(op)
	g := &gen{}
	for i := range 3 {
		g.op(opLocalGet, 0)
		if !viaBase {
			g.op(opI64Const, 0, opI64Add)
		}
		if !load {
			if t == I32 {
				g.op(opI32Const)
			} else {
				g.op(opI64Const)
			}
			g.sleb(int64(i + 1))
		}
		g.op(op, 0)
		g.uleb(off)
		if load {
			if t == I32 {
				g.op(opI64ExtendI32U)
			}
			if i > 0 {
				g.op(opI64Xor)
			}
		}
	}
	if !load {
		g.op(opI64Const, 0)
	}
	g.op(opEnd)
	return g.b
}

var accessOps = []byte{
	opI32Load, opI64Load, opI32Load8S, opI32Load8U, opI32Load16S, opI32Load16U, opI64Load8S, opI64Load8U,
	opI64Load16S, opI64Load16U, opI64Load32S, opI64Load32U,
	opI32Store, opI64Store, opI32Store8, opI32Store16, opI64Store8, opI64Store16, opI64Store32,
}

// TestAccessBoundaries runs every access, at several offsets, from
// addresses on both sides of the memory's end, through a parameter base
// and through a tested address, against the interpreter: an access is
// out of bounds exactly when one of its bytes is past the end.
func TestAccessBoundaries(t *testing.T) {
	requireNative(t)
	r := rand.New(rand.NewSource(1))
	mem := randomMemory(r, genMemSize)
	for _, op := range accessOps {
		for _, off := range []uint64{0, 1, 8, 4095, 4096, 1<<12 + 8, 40000, genMemSize - 8, genMemSize, 1 << 40, ^uint64(0) - 3} {
			for _, viaBase := range []bool{true, false} {
				mod := assembleModule(nil, boundaryBody(op, off, viaBase), 1, false)
				f, err := Parse(mod, genMemSize)
				if err != nil {
					t.Fatal(err)
				}
				p, err := Compile(f, genMemSize)
				if err != nil {
					t.Fatal(err)
				}
				if viaBase && off <= genMemSize-8 && p.MinMemory == 0 {
					t.Fatalf("%s offset %d: no parameter base", opNames[op], off)
				}
				code, err := Load(p)
				if err != nil {
					t.Fatal(err)
				}
				end := uint64(genMemSize) - off
				for d := int64(-12); d <= 12; d++ {
					x := int64(end) + d
					name := fmt.Sprintf("%s offset %d x %d base %v", opNames[op], off, x, viaBase)
					runBoth(t, name, f, code, mem, [NumParams]int64{x, 0, 0, 0}, 1000, 10)
				}
				for _, x := range []int64{0, -1, -int64(off), 1 << 62} {
					runBoth(t, fmt.Sprintf("%s offset %d x %d base %v", opNames[op], off, x, viaBase), f, code, mem, [NumParams]int64{x, 0, 0, 0}, 1000, 10)
				}
				code.Free()
				if t.Failed() {
					return
				}
			}
		}
	}
}
