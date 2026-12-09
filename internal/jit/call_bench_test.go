package jit

import "testing"

// BenchmarkCall measures the fixed cost of calling compiled code: a
// function that returns at once (kwemu's "cpu == 0" entry), with the
// four parameters stored and nothing else.
func BenchmarkCall(b *testing.B) {
	requireNative(b)
	body := []byte{opLocalGet, 1, opI64Eqz, opIf, blockTypeEmpty, opI64Const, 0, opReturn, opEnd, opLocalGet, 3, opEnd}
	f, err := Parse(assembleModule(nil, body, 1, false), genMemSize)
	if err != nil {
		b.Fatal(err)
	}
	p, err := Compile(f, genMemSize)
	if err != nil {
		b.Fatal(err)
	}
	code, err := Load(p)
	if err != nil {
		b.Fatal(err)
	}
	defer code.Free()
	mem := make([]byte, genMemSize)
	var fr Frame
	for b.Loop() {
		if _, err := code.Call(&fr, mem, [NumParams]int64{8, 0, 0, 5}, nil); err != nil {
			b.Fatal(err)
		}
	}
}
