package jit

import (
	"bytes"
	"errors"
	"math/rand"
	"testing"
)

// validBody returns 0 after a few instructions of the subset.
var validBody = []byte{opLocalGet, 0, opI64Load, 3, 0, opDrop, opI64Const, 0, opEnd}

func TestParseAcceptsKwemuShape(t *testing.T) {
	for _, second := range []bool{false, true} {
		if _, err := Parse(assembleModule([]ValType{I64, I32}, validBody, 1, second), 1<<16); err != nil {
			t.Errorf("second type %v: %v", second, err)
		}
	}
}

// module builds a module from raw sections, for the cases the
// generator's assembleModule cannot express.
func module(sections ...[]byte) []byte {
	m := []byte{0, 'a', 's', 'm', 1, 0, 0, 0}
	for _, s := range sections {
		m = append(m, s...)
	}
	return m
}

func section(id byte, content ...byte) []byte {
	g := &gen{}
	g.uleb(uint64(len(content)))
	return append(append([]byte{id}, g.b...), content...)
}

var (
	typesOK    = section(sectionType, 1, 0x60, 4, 0x7e, 0x7e, 0x7e, 0x7e, 1, 0x7e)
	importOK   = section(sectionImport, 1, 3, 'e', 'n', 'v', 6, 'm', 'e', 'm', 'o', 'r', 'y', importKindMemory, limitsMemory64, 1)
	functionOK = section(sectionFunction, 1, 0)
	exportOK   = section(sectionExport, 1, 1, 'f', exportKindFunc, 0)
)

// codeOf is a code section of one body with the given local groups
// (raw) and instructions.
func codeOf(locals []byte, instrs ...byte) []byte {
	if locals == nil {
		locals = []byte{0}
	}
	body := append(append([]byte{}, locals...), instrs...)
	g := &gen{}
	g.uleb(1)
	g.uleb(uint64(len(body)))
	return section(sectionCode, append(g.b, body...)...)
}

// bodyModule is a well-formed module around the instructions instrs
// (without the function's final end), with one i64 and one i32 local.
func bodyModule(instrs ...byte) []byte {
	return module(typesOK, importOK, functionOK, exportOK, codeOf([]byte{2, 1, 0x7e, 1, 0x7f}, append(instrs, opEnd)...))
}

func TestParseRefuses(t *testing.T) {
	big := bytes.Repeat([]byte{opNop}, MaxModuleBytes)
	deep := append(bytes.Repeat([]byte{opBlock, blockTypeEmpty}, MaxControlDepth+1), bytes.Repeat([]byte{opEnd}, MaxControlDepth+1)...)
	tall := bytes.Repeat([]byte{opI64Const, 0}, MaxStackHeight+1)
	cases := map[string][]byte{
		"empty":            nil,
		"no magic":         []byte("\x00ASM\x01\x00\x00\x00"),
		"version 2":        {0, 'a', 's', 'm', 2, 0, 0, 0},
		"no sections":      module(),
		"too large":        bodyModule(append(big, opI64Const, 0)...),
		"custom section":   module(section(0, 1, 'x'), typesOK, importOK, functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"table section":    module(typesOK, importOK, functionOK, section(4, 1, 0x70, 0, 1), exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"memory section":   module(typesOK, importOK, functionOK, section(5, 1, 0, 1), exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"global section":   module(typesOK, importOK, functionOK, section(6, 1, 0x7e, 0, opI64Const, 0, opEnd), exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"start section":    module(typesOK, importOK, functionOK, exportOK, section(8, 0), codeOf(nil, opI64Const, 0, opEnd)),
		"data section":     module(typesOK, importOK, functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd), section(11, 0)),
		"sections swapped": module(importOK, typesOK, functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"section twice":    module(typesOK, typesOK, importOK, functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"no code":          module(typesOK, importOK, functionOK, exportOK),
		"bytes after":      append(bodyModule(opI64Const, 0), 0),
		"section too long": module(typesOK, importOK, functionOK, exportOK, []byte{sectionCode, 100, 1, 2, 0, opEnd}),

		"no types":                    module(section(sectionType, 0), importOK, functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"9 types":                     module(section(sectionType, append([]byte{9}, bytes.Repeat([]byte{0x60, 0, 0}, 9)...)...), importOK, section(sectionFunction, 1, 0), exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"other signature":             module(section(sectionType, 1, 0x60, 4, 0x7e, 0x7e, 0x7e, 0x7f, 1, 0x7e), importOK, functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"i32 result":                  module(section(sectionType, 1, 0x60, 4, 0x7e, 0x7e, 0x7e, 0x7e, 1, 0x7f), importOK, functionOK, exportOK, codeOf(nil, opI32Const, 0, opEnd)),
		"two results":                 module(section(sectionType, 1, 0x60, 4, 0x7e, 0x7e, 0x7e, 0x7e, 2, 0x7e, 0x7e), importOK, functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"f64 parameter":               module(section(sectionType, 2, 0x60, 4, 0x7e, 0x7e, 0x7e, 0x7e, 1, 0x7e, 0x60, 1, 0x7c, 0), importOK, functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"not a function type":         module(section(sectionType, 1, 0x5f, 0), importOK, functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"function of the second type": module(section(sectionType, 2, 0x60, 4, 0x7e, 0x7e, 0x7e, 0x7e, 1, 0x7e, 0x60, 3, 0x7e, 0x7e, 0x7e, 1, 0x7e), importOK, section(sectionFunction, 1, 1), exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"type out of range":           module(typesOK, importOK, section(sectionFunction, 1, 1), exportOK, codeOf(nil, opI64Const, 0, opEnd)),

		"no import":        module(typesOK, section(sectionImport, 0), functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"two imports":      module(typesOK, section(sectionImport, append([]byte{2}, append(importOK[2:], importOK[3:]...)...)...), functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"other module":     module(typesOK, section(sectionImport, 1, 3, 'e', 'n', 'x', 6, 'm', 'e', 'm', 'o', 'r', 'y', importKindMemory, limitsMemory64, 1), functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"table import":     module(typesOK, section(sectionImport, 1, 3, 'e', 'n', 'v', 5, 't', 'a', 'b', 'l', 'e', 1, 0x70, 0, 1), functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"function import":  module(typesOK, section(sectionImport, 1, 3, 'e', 'n', 'v', 6, 'm', 'e', 'm', 'o', 'r', 'y', 0, 0), functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"32-bit memory":    module(typesOK, section(sectionImport, 1, 3, 'e', 'n', 'v', 6, 'm', 'e', 'm', 'o', 'r', 'y', importKindMemory, 0, 1), functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"memory maximum":   module(typesOK, section(sectionImport, 1, 3, 'e', 'n', 'v', 6, 'm', 'e', 'm', 'o', 'r', 'y', importKindMemory, 5, 1, 2), functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"shared memory":    module(typesOK, section(sectionImport, 1, 3, 'e', 'n', 'v', 6, 'm', 'e', 'm', 'o', 'r', 'y', importKindMemory, 7, 1, 2), functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"memory too small": module(typesOK, section(sectionImport, 1, 3, 'e', 'n', 'v', 6, 'm', 'e', 'm', 'o', 'r', 'y', importKindMemory, limitsMemory64, 2), functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"bad UTF-8 name":   module(typesOK, section(sectionImport, 1, 3, 'e', 'n', 0xff, 6, 'm', 'e', 'm', 'o', 'r', 'y', importKindMemory, limitsMemory64, 1), functionOK, exportOK, codeOf(nil, opI64Const, 0, opEnd)),

		"two functions":   module(typesOK, importOK, section(sectionFunction, 2, 0, 0), exportOK, codeOf(nil, opI64Const, 0, opEnd)),
		"other export":    module(typesOK, importOK, functionOK, section(sectionExport, 1, 1, 'g', exportKindFunc, 0), codeOf(nil, opI64Const, 0, opEnd)),
		"memory export":   module(typesOK, importOK, functionOK, section(sectionExport, 1, 1, 'f', 2, 0), codeOf(nil, opI64Const, 0, opEnd)),
		"export index 1":  module(typesOK, importOK, functionOK, section(sectionExport, 1, 1, 'f', exportKindFunc, 1), codeOf(nil, opI64Const, 0, opEnd)),
		"two bodies":      module(typesOK, importOK, functionOK, exportOK, section(sectionCode, 2, 3, 0, opI64Const, 0, opEnd)),
		"too many locals": module(typesOK, importOK, functionOK, exportOK, codeOf([]byte{1, 0xfd, 0x07, 0x7e}, opI64Const, 0, opEnd)),
		"f32 local":       module(typesOK, importOK, functionOK, exportOK, codeOf([]byte{1, 1, 0x7d}, opI64Const, 0, opEnd)),
		"v128 local":      module(typesOK, importOK, functionOK, exportOK, codeOf([]byte{1, 1, 0x7b}, opI64Const, 0, opEnd)),

		"call":             bodyModule(0x10, 0, opI64Const, 0),
		"call_indirect":    bodyModule(opI32Const, 0, 0x11, 0, 0, opI64Const, 0),
		"global.get":       bodyModule(0x23, 0),
		"memory.size":      bodyModule(0x3f, 0, opDrop, opI64Const, 0),
		"memory.grow":      bodyModule(opI64Const, 1, 0x40, 0, opDrop, opI64Const, 0),
		"f64.const":        bodyModule(0x44, 0, 0, 0, 0, 0, 0, 0, 0, opDrop, opI64Const, 0),
		"f64 load":         bodyModule(opLocalGet, 0, 0x2b, 3, 0, opDrop, opI64Const, 0),
		"f64.convert":      bodyModule(opLocalGet, 0, 0xba, opDrop, opI64Const, 0),
		"reinterpret":      bodyModule(opLocalGet, 0, 0xbf, opDrop, opI64Const, 0),
		"typed select":     bodyModule(opI64Const, 0, opI64Const, 1, opI32Const, 0, 0x1c, 1, 0x7e),
		"memory.copy":      bodyModule(opI64Const, 0, opI64Const, 0, opI64Const, 0, 0xfc, 10, 0, 0, opI64Const, 0),
		"saturating trunc": bodyModule(opLocalGet, 0, 0xfc, 0, opI64Const, 0),
		"simd":             bodyModule(0xfd, 12, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, opDrop, opI64Const, 0),
		"atomic load":      bodyModule(opLocalGet, 0, 0xfe, 0x11, 3, 0, opDrop, opI64Const, 0),
		"ref.null":         bodyModule(0xd0, 0x70, opDrop, opI64Const, 0),
		"table.get":        bodyModule(opI32Const, 0, 0x25, 0, opDrop, opI64Const, 0),
		"try":              bodyModule(0x06, blockTypeEmpty, opEnd, opI64Const, 0),
		"unknown opcode":   bodyModule(0xff, opI64Const, 0),

		"i32.add of i64":      bodyModule(opI64Const, 1, opI64Const, 2, opI32Add, opDrop, opI64Const, 0),
		"set of other type":   bodyModule(opI64Const, 1, opLocalSet, 5, opI64Const, 0),
		"local out of range":  bodyModule(opLocalGet, 6),
		"local index LEB":     bodyModule(opLocalGet, 0x80, 0x80, 0x80, 0x80, 0x10),
		"result of i32":       bodyModule(opI32Const, 0),
		"no result":           bodyModule(),
		"two results left":    bodyModule(opI64Const, 0, opI64Const, 0),
		"underflow":           bodyModule(opI64Add, opI64Const, 0),
		"block result":        bodyModule(opBlock, 0x7e, opI32Const, 0, opEnd),
		"block leaves value":  bodyModule(opBlock, blockTypeEmpty, opI64Const, 0, opEnd, opI64Const, 0),
		"block type index":    bodyModule(opBlock, 0, opEnd, opI64Const, 0),
		"if result no else":   bodyModule(opI32Const, 1, opIf, 0x7e, opI64Const, 0, opEnd),
		"if of i64":           bodyModule(opI64Const, 1, opIf, blockTypeEmpty, opEnd, opI64Const, 0),
		"else outside if":     bodyModule(opBlock, blockTypeEmpty, opElse, opEnd, opI64Const, 0),
		"br too deep":         bodyModule(opBlock, blockTypeEmpty, opBr, 2, opEnd, opI64Const, 0),
		"br_if too deep":      bodyModule(opI32Const, 0, opBrIf, 1, opI64Const, 0),
		"br without value":    bodyModule(opBlock, 0x7e, opBr, 0, opEnd),
		"br_table types":      bodyModule(opBlock, 0x7e, opBlock, blockTypeEmpty, opI64Const, 0, opI32Const, 0, opBrTable, 1, 0, 1, opEnd, opI64Const, 0, opEnd),
		"br_table huge":       bodyModule(opI32Const, 0, opBrTable, 0xff, 0xff, 0xff, 0xff, 0x0f),
		"return of i32":       bodyModule(opI32Const, 0, opReturn),
		"select mixed":        bodyModule(opI64Const, 0, opI32Const, 0, opI32Const, 0, opSelect),
		"store of i32 as i64": bodyModule(opLocalGet, 0, opI32Const, 0, opI64Store, 3, 0, opI64Const, 0),
		"load from i32":       bodyModule(opI32Const, 0, opI64Load, 3, 0),
		"over-aligned":        bodyModule(opLocalGet, 0, opI64Load, 4, 0),
		"multi-memory flag":   bodyModule(opLocalGet, 0, opI64Load, 0x40, 0, 0),
		"no memarg":           module(typesOK, importOK, functionOK, exportOK, codeOf([]byte{0}, opLocalGet, 0, opI64Load)),
		"ends inside block":   module(typesOK, importOK, functionOK, exportOK, codeOf([]byte{0}, opBlock, blockTypeEmpty, opI64Const, 0, opEnd)),
		"after the end":       module(typesOK, importOK, functionOK, exportOK, codeOf([]byte{0}, opI64Const, 0, opEnd, opNop)),
		"stack too high":      bodyModule(append(tall, bytes.Repeat([]byte{opDrop}, MaxStackHeight)...)...),
		"blocks too deep":     bodyModule(append(deep, opI64Const, 0)...),

		"overlong LEB":        bodyModule(opLocalGet, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00, opI64Const, 0),
		"LEB high bits":       bodyModule(opLocalGet, 0x80, 0x80, 0x80, 0x80, 0x70, opI64Const, 0),
		"i32.const sign bits": bodyModule(opI32Const, 0x80, 0x80, 0x80, 0x80, 0x40, opDrop, opI64Const, 0),
		"i64.const too long":  bodyModule(opI64Const, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00),
		"i64.const last byte": bodyModule(opI64Const, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x02),
		"offset LEB too long": bodyModule(opLocalGet, 0, opI64Load, 3, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00),
	}
	for name, m := range cases {
		f, err := Parse(m, 1<<16)
		if err == nil {
			t.Errorf("%s: accepted (%d instructions)", name, len(f.Code))
			continue
		}
		if !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v, which is not ErrRefused", name, err)
		}
		t.Logf("%s: %v", name, err)
	}
}

// FuzzParse feeds the parser arbitrary bytes and the compiler whatever
// the parser accepts: neither may panic, and the compiler may not fail
// on its own invariants.
func FuzzParse(f *testing.F) {
	f.Add(bodyModule(opLocalGet, 0, opI64Load, 3, 0))
	f.Add(genModule(1, genMemSize))
	f.Add(genModule(2, genMemSize))
	f.Fuzz(func(t *testing.T, m []byte) {
		fn, err := Parse(m, genMemSize)
		if err != nil {
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("error that is not ErrRefused: %v", err)
			}
			return
		}
		if _, err := Compile(fn, genMemSize); err != nil {
			t.Fatalf("parsed but not compiled: %v", err)
		}
	})
}

// TestMutatedModules flips bytes of random and captured modules: every
// mutant the parser accepts must compile, and run as the interpreter
// does.
func TestMutatedModules(t *testing.T) {
	requireNative(t)
	var seeds [][]byte
	for s := int64(1); s <= 40; s++ {
		seeds = append(seeds, genModule(s, genMemSize))
	}
	if dir := capturedDir(); dir != "" {
		mods := capturedModules(t)
		for _, n := range sortedNames(mods)[:40] {
			seeds = append(seeds, mods[n])
		}
	}
	r := rand.New(rand.NewSource(7))
	mem := randomMemory(r, genMemSize)
	accepted, refused := 0, 0
	for i := range 2000 {
		m := bytes.Clone(seeds[i%len(seeds)])
		for range 1 + r.Intn(3) {
			switch r.Intn(3) {
			case 0:
				m[8+r.Intn(len(m)-8)] = byte(r.Intn(256))
			case 1:
				m[8+r.Intn(len(m)-8)] ^= 1 << r.Intn(8)
			default:
				j := 8 + r.Intn(len(m)-8)
				m[j] = []byte{opBr, opBrIf, opEnd, opLoop, opI64Load, opI32Eqz, opReturn, opSelect, opDrop}[r.Intn(9)]
			}
		}
		fn, err := Parse(m, genMemSize)
		if err != nil {
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("mutant %d: error that is not ErrRefused: %v", i, err)
			}
			refused++
			continue
		}
		accepted++
		p, err := Compile(fn, genMemSize)
		if err != nil {
			if errors.Is(err, errCompilerFailure) {
				t.Fatalf("mutant %d: %v\n%s", i, err, listing(fn))
			}
			continue
		}
		code, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		args := [NumParams]int64{randomParam(r), randomParam(r), randomParam(r), int64(r.Intn(1000))}
		runBoth(t, "mutant", fn, code, mem, args, 1<<20, 1<<16)
		code.Free()
		if t.Failed() {
			t.Logf("mutant %d:\n%s", i, listing(fn))
			return
		}
	}
	t.Logf("%d mutants accepted, %d refused", accepted, refused)
}
