package jit

import (
	"fmt"
	"math/rand"
	"testing"
)

// Each body below sets local 4 to parameter 1 plus a masked index (an
// offset of a parameter base the compiler knows of), then changes local
// 4 on some path in a way the compiler must notice, and reads memory
// through local 4. Parameter 2 picks the path. Each function reads
// through parameter 1 three times first, so that it is a base.
func offsetBodies() map[string][]byte {
	bases := func(g *gen) {
		for i := range 3 {
			g.op(opLocalGet, 1, opI64Load, 3, byte(8*i), opDrop)
		}
	}
	known := func(g *gen) { // local 4 = p1 + (p0 & 255)
		g.op(opLocalGet, 1, opLocalGet, 0, opI64Const)
		g.sleb(255)
		g.op(opI64And, opI64Add, opLocalSet, 4)
	}
	other := func(g *gen) { // local 4 = 20000
		g.op(opI64Const)
		g.sleb(20000)
		g.op(opLocalSet, 4)
	}
	cond := func(g *gen) { g.op(opLocalGet, 2, opI32WrapI64) }
	readAndReturn := func(g *gen) { g.op(opLocalGet, 4, opI64Load, 3, 0, opReturn) }
	bodies := map[string]func(g *gen){
		"set by a select": func(g *gen) {
			known(g)
			g.op(opI64Const)
			g.sleb(20000)
			g.op(opI64Const)
			g.sleb(30000)
			cond(g)
			g.op(opSelect, opLocalSet, 4)
			readAndReturn(g)
		},
		"set by a load": func(g *gen) {
			known(g)
			g.op(opLocalGet, 1, opI64Load, 3, 0, opI64Const)
			g.sleb(16383)
			g.op(opI64And, opLocalSet, 4)
			readAndReturn(g)
		},
		"then sets it": func(g *gen) {
			known(g)
			cond(g)
			g.op(opIf, blockTypeEmpty)
			other(g)
			g.op(opElse, opNop, opEnd)
			readAndReturn(g)
		},
		"else sets it": func(g *gen) {
			known(g)
			cond(g)
			g.op(opIf, blockTypeEmpty, opNop, opElse)
			other(g)
			g.op(opEnd)
			readAndReturn(g)
		},
		"if without else sets it": func(g *gen) {
			known(g)
			cond(g)
			g.op(opIf, blockTypeEmpty)
			other(g)
			g.op(opEnd)
			readAndReturn(g)
		},
		"then knows, else reads": func(g *gen) {
			other(g)
			cond(g)
			g.op(opIf, blockTypeEmpty)
			known(g)
			g.op(opElse)
			readAndReturn(g)
			g.op(opEnd)
			readAndReturn(g)
		},
		"loop changes it": func(g *gen) {
			known(g)
			g.op(opI64Const, 3, opLocalSet, 5, opLoop, blockTypeEmpty)
			g.op(opLocalGet, 4, opI64Load, 3, 0, opLocalGet, 6, opI64Add, opLocalSet, 6)
			other(g)
			g.op(opLocalGet, 5, opI64Const, 1, opI64Sub, opLocalTee, 5, opI64Const, 0, opI64Ne, opBrIf, 0, opEnd)
			g.op(opLocalGet, 6, opReturn)
		},
		"branch past the knowing": func(g *gen) {
			other(g)
			g.op(opBlock, blockTypeEmpty)
			cond(g)
			g.op(opBrIf, 0)
			known(g)
			g.op(opEnd)
			readAndReturn(g)
		},
		"br_table past the knowing": func(g *gen) {
			other(g)
			g.op(opBlock, blockTypeEmpty, opBlock, blockTypeEmpty)
			cond(g)
			g.op(opBrTable, 1, 1, 0)
			g.op(opEnd)
			known(g)
			g.op(opEnd)
			readAndReturn(g)
		},
		"copied from another local": func(g *gen) {
			known(g)
			g.op(opLocalGet, 4, opLocalSet, 5)
			other(g)
			g.op(opLocalGet, 5, opLocalSet, 4)
			cond(g)
			g.op(opIf, blockTypeEmpty)
			other(g)
			g.op(opEnd)
			readAndReturn(g)
		},
		"tee then a store": func(g *gen) {
			g.op(opLocalGet, 1, opLocalGet, 0, opI64Const)
			g.sleb(255)
			g.op(opI64And, opI64Add, opLocalTee, 4, opI64Const, 7, opI64Store, 3, 16)
			cond(g)
			g.op(opIf, blockTypeEmpty)
			other(g)
			g.op(opEnd)
			g.op(opLocalGet, 4, opI64Const, 9, opI64Store, 3, 0)
			readAndReturn(g)
		},
	}
	out := map[string][]byte{}
	for name, body := range bodies {
		g := &gen{}
		bases(g)
		body(g)
		g.op(opI64Const, 0, opEnd)
		out[name] = g.b
	}
	return out
}

func TestOffsetKnowledgeForgotten(t *testing.T) {
	requireNative(t)
	r := rand.New(rand.NewSource(3))
	mem := randomMemory(r, genMemSize)
	for name, body := range offsetBodies() {
		f, err := Parse(assembleModule([]ValType{I64, I64, I64}, body, 1, false), genMemSize)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		p, err := Compile(f, genMemSize)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if p.MinMemory == 0 {
			t.Fatalf("%s: no parameter base", name)
		}
		code, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []int64{0, 1} {
			for range 4 {
				args := [NumParams]int64{r.Int63(), 1000 + r.Int63n(1000), c, 0}
				runBoth(t, fmt.Sprintf("%s (condition %d)", name, c), f, code, mem, args, 10000, 10)
			}
		}
		if code.ranChecked() {
			t.Errorf("%s: ran the fully tested form", name)
		}
		code.Free()
	}
}
