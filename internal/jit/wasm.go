// Package jit compiles the wasm modules the guest CPU's JIT (kwemu) hands
// its host into native arm64 code, and runs them.
//
// The bytes come from the guest kernel's memory, so they are treated as
// hostile: Parse accepts only a small subset of wasm, the one kwemu emits
// for a host without SIMD, shared memory or a function table: one function
// (x, cpu, irqp, jl i64) -> i64, importing a 64-bit memory and nothing else,
// with integer locals and integer, memory and structured control
// instructions. Everything else is refused, and the caller then leaves the
// block to kwemu's interpreter.
//
// The compiled code tests every memory access against the memory's size
// (and masks the address when the test fails, against speculation), or,
// for accesses relative to a parameter it never writes (kwemu's register
// file and CPU state), tests the farthest of them once on entry. It
// counts its own loop iterations: it returns to Go within a bounded amount
// of work, and the Go side resumes it where it stopped, so the Go runtime is
// never kept waiting by a loop it cannot preempt. Its code lives in memory
// that is never writable and executable at once, at addresses never used
// for anything else afterwards.
package jit

import (
	"errors"
	"fmt"
	"unicode/utf8"
)

// Limits of the accepted modules. kwemu's emit buffer is 32 KiB and its
// functions declare at most a few hundred locals, so these are far above
// what it produces and low enough to bound the compiler's work and the
// frame the code runs with.
const (
	// MaxModuleBytes is the largest module accepted.
	MaxModuleBytes = 64 << 10
	// MaxLocals bounds the parameters and locals of the function.
	MaxLocals = 1024
	// MaxStackHeight bounds the operand stack.
	MaxStackHeight = 1024
	// MaxControlDepth bounds the nesting of blocks.
	MaxControlDepth = 1024
	// FrameSlots is the size, in 8-byte slots, of the frame a function
	// runs with: its locals, then its operand stack.
	FrameSlots = MaxLocals + MaxStackHeight
)

// ValType is a value type: I32 or I64.
type ValType byte

const (
	I32 ValType = 0x7f
	I64 ValType = 0x7e
	// noType is a block without a result, and an unknown operand in
	// unreachable code.
	noType ValType = 0
)

func (t ValType) String() string {
	switch t {
	case I32:
		return "i32"
	case I64:
		return "i64"
	}
	return "none"
}

// NumParams is the number of parameters of the function: x, cpu, irqp
// and jl, all i64.
const NumParams = 4

// Opcodes of the accepted subset.
const (
	opUnreachable = 0x00
	opNop         = 0x01
	opBlock       = 0x02
	opLoop        = 0x03
	opIf          = 0x04
	opElse        = 0x05
	opEnd         = 0x0b
	opBr          = 0x0c
	opBrIf        = 0x0d
	opBrTable     = 0x0e
	opReturn      = 0x0f
	opDrop        = 0x1a
	opSelect      = 0x1b
	opLocalGet    = 0x20
	opLocalSet    = 0x21
	opLocalTee    = 0x22

	opI32Load    = 0x28
	opI64Load    = 0x29
	opI32Load8S  = 0x2c
	opI32Load8U  = 0x2d
	opI32Load16S = 0x2e
	opI32Load16U = 0x2f
	opI64Load8S  = 0x30
	opI64Load8U  = 0x31
	opI64Load16S = 0x32
	opI64Load16U = 0x33
	opI64Load32S = 0x34
	opI64Load32U = 0x35
	opI32Store   = 0x36
	opI64Store   = 0x37
	opI32Store8  = 0x3a
	opI32Store16 = 0x3b
	opI64Store8  = 0x3c
	opI64Store16 = 0x3d
	opI64Store32 = 0x3e

	opI32Const = 0x41
	opI64Const = 0x42

	opI32Eqz = 0x45
	opI32Eq  = 0x46
	opI32Ne  = 0x47
	opI32LtS = 0x48
	opI32LtU = 0x49
	opI32GtS = 0x4a
	opI32GtU = 0x4b
	opI32LeS = 0x4c
	opI32LeU = 0x4d
	opI32GeS = 0x4e
	opI32GeU = 0x4f
	opI64Eqz = 0x50
	opI64Eq  = 0x51
	opI64Ne  = 0x52
	opI64LtS = 0x53
	opI64LtU = 0x54
	opI64GtS = 0x55
	opI64GtU = 0x56
	opI64LeS = 0x57
	opI64LeU = 0x58
	opI64GeS = 0x59
	opI64GeU = 0x5a

	opI32Clz    = 0x67
	opI32Ctz    = 0x68
	opI32Popcnt = 0x69
	opI32Add    = 0x6a
	opI32Sub    = 0x6b
	opI32Mul    = 0x6c
	opI32DivS   = 0x6d
	opI32DivU   = 0x6e
	opI32RemS   = 0x6f
	opI32RemU   = 0x70
	opI32And    = 0x71
	opI32Or     = 0x72
	opI32Xor    = 0x73
	opI32Shl    = 0x74
	opI32ShrS   = 0x75
	opI32ShrU   = 0x76
	opI32Rotl   = 0x77
	opI32Rotr   = 0x78
	opI64Clz    = 0x79
	opI64Ctz    = 0x7a
	opI64Popcnt = 0x7b
	opI64Add    = 0x7c
	opI64Sub    = 0x7d
	opI64Mul    = 0x7e
	opI64DivS   = 0x7f
	opI64DivU   = 0x80
	opI64RemS   = 0x81
	opI64RemU   = 0x82
	opI64And    = 0x83
	opI64Or     = 0x84
	opI64Xor    = 0x85
	opI64Shl    = 0x86
	opI64ShrS   = 0x87
	opI64ShrU   = 0x88
	opI64Rotl   = 0x89
	opI64Rotr   = 0x8a

	opI32WrapI64     = 0xa7
	opI64ExtendI32S  = 0xac
	opI64ExtendI32U  = 0xad
	opI32Extend8S    = 0xc0
	opI32Extend16S   = 0xc1
	opI64Extend8S    = 0xc2
	opI64Extend16S   = 0xc3
	opI64Extend32S   = 0xc4
	blockTypeEmpty   = 0x40
	sectionType      = 1
	sectionImport    = 2
	sectionFunction  = 3
	sectionExport    = 7
	sectionCode      = 10
	limitsMemory64   = 0x04
	importKindMemory = 0x02
	exportKindFunc   = 0x00
)

// Inst is one decoded instruction.
type Inst struct {
	Op byte
	// Imm is the constant of i32.const (zero-extended) and i64.const,
	// the local of local.*, the depth of br and br_if, the offset of a
	// load or store, and the result type of block, loop and if.
	Imm uint64
	// End is, for block, loop, if and else, the index of the matching
	// end; Else is, for if, the index of its else (or its end).
	End, Else int32
	// Table is, for br_table, the depths of its targets, the default
	// last.
	Table []uint32
}

// Func is a parsed and validated module's function.
type Func struct {
	// Locals are the types of the parameters and locals.
	Locals []ValType
	// Code is the body, ending with the function's end.
	Code []Inst
	// MaxHeight is the highest the operand stack gets.
	MaxHeight int
	// MinMemoryBytes is the size the imported memory must have at
	// least.
	MinMemoryBytes uint64
	// source is the module Parse read (the caller's bytes, not a copy).
	source []byte
}

// ErrRefused wraps every reason a module is refused.
var ErrRefused = errors.New("jit: module refused")

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRefused, fmt.Sprintf(format, args...))
}

// reader reads a module's bytes, never past its end.
type reader struct {
	b   []byte
	pos int
	err error
}

func (r *reader) fail(format string, args ...any) {
	if r.err == nil {
		r.err = refuse("at byte %d: %s", r.pos, fmt.Sprintf(format, args...))
	}
}

func (r *reader) byte() byte {
	if r.err != nil {
		return 0
	}
	if r.pos >= len(r.b) {
		r.fail("unexpected end")
		return 0
	}
	c := r.b[r.pos]
	r.pos++
	return c
}

func (r *reader) bytes(n uint32) []byte {
	if r.err != nil {
		return nil
	}
	if uint64(n) > uint64(len(r.b)-r.pos) {
		r.fail("unexpected end")
		return nil
	}
	s := r.b[r.pos : r.pos+int(n)]
	r.pos += int(n)
	return s
}

// uleb reads an unsigned LEB128 number of at most bits bits, in at most
// ceil(bits/7) bytes, refusing set bits beyond bits.
func (r *reader) uleb(bits uint) uint64 {
	var v uint64
	var shift uint
	for {
		c := r.byte()
		if r.err != nil {
			return 0
		}
		if shift+7 > bits {
			// The last byte allowed: no continuation, and no bits past
			// the width.
			if c&0x80 != 0 || uint64(c)>>(bits-shift) != 0 {
				r.fail("malformed unsigned LEB128")
				return 0
			}
		}
		v |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			return v
		}
		shift += 7
	}
}

// sleb reads a signed LEB128 number of bits bits, refusing a last byte
// whose unused bits are not the sign's.
func (r *reader) sleb(bits uint) int64 {
	var v int64
	var shift uint
	for {
		c := r.byte()
		if r.err != nil {
			return 0
		}
		if shift+7 >= bits {
			// The last byte allowed: no continuation, and the bits
			// past the width (including the sign bit) all equal.
			if c&0x80 != 0 {
				r.fail("malformed signed LEB128")
				return 0
			}
			rest := int8(c<<1) >> (bits - shift) // sign-extended bits from position bits-shift-1
			if rest != 0 && rest != -1 {
				r.fail("malformed signed LEB128")
				return 0
			}
		}
		v |= int64(c&0x7f) << shift
		shift += 7
		if c&0x80 == 0 {
			if shift < 64 && c&0x40 != 0 {
				v |= -1 << shift
			}
			return v
		}
	}
}

func (r *reader) u32() uint32 { return uint32(r.uleb(32)) }

func (r *reader) name() string {
	n := r.u32()
	b := r.bytes(n)
	if r.err == nil && !utf8.Valid(b) {
		r.fail("name is not UTF-8")
	}
	return string(b)
}

// Parse decodes and validates a module. memoryBytes is the current size
// of the memory the module imports: a module that needs more is refused,
// as instantiating it would fail.
func Parse(module []byte, memoryBytes uint64) (*Func, error) {
	if len(module) > MaxModuleBytes {
		return nil, refuse("module of %d bytes, above %d", len(module), MaxModuleBytes)
	}
	r := &reader{b: module}
	if string(r.bytes(4)) != "\x00asm" {
		return nil, refuse("no wasm magic")
	}
	if v := r.bytes(4); r.err == nil && string(v) != "\x01\x00\x00\x00" {
		return nil, refuse("wasm version %x", v)
	}
	f := &Func{}
	var sigs []bool
	want := []byte{sectionType, sectionImport, sectionFunction, sectionExport, sectionCode}
	for _, id := range want {
		got := r.byte()
		if r.err != nil {
			return nil, r.err
		}
		if got != id {
			return nil, refuse("section %d where section %d is expected", got, id)
		}
		size := r.u32()
		body := r.bytes(size)
		if r.err != nil {
			return nil, r.err
		}
		s := &reader{b: body}
		switch id {
		case sectionType:
			sigs = parseTypes(s)
		case sectionImport:
			f.MinMemoryBytes = parseImports(s)
		case sectionFunction:
			if n := s.u32(); n != 1 {
				s.fail("%d functions", n)
			}
			if t := s.u32(); s.err == nil && (uint64(t) >= uint64(len(sigs)) || !sigs[t]) {
				s.fail("function of type %d, which is not (i64, i64, i64, i64) -> i64", t)
			}
		case sectionExport:
			parseExports(s)
		case sectionCode:
			if n := s.u32(); n != 1 {
				s.fail("%d function bodies", n)
			}
			n := s.u32()
			code := s.bytes(n)
			if s.err == nil {
				parseBody(f, code, s)
			}
		}
		if s.err == nil && s.pos != len(s.b) {
			s.fail("%d bytes left in section %d", len(s.b)-s.pos, id)
		}
		if s.err != nil {
			return nil, fmt.Errorf("section %d: %w", id, s.err)
		}
	}
	if r.pos != len(r.b) {
		return nil, refuse("%d bytes after the code section", len(r.b)-r.pos)
	}
	if f.MinMemoryBytes > memoryBytes {
		return nil, refuse("module needs %d bytes of memory, the memory has %d", f.MinMemoryBytes, memoryBytes)
	}
	f.source = module
	return f, nil
}

// maxTypes bounds the type section. kwemu declares two types, the
// function's and an unused (i64, i64, i64) -> i64; no accepted
// instruction refers to a type, so the others only have to be well
// formed.
const maxTypes = 8

// parseTypes reads the function types and returns, for each, whether it
// is the function's signature (x, cpu, irqp, jl i64) -> i64.
func parseTypes(s *reader) []bool {
	n := s.u32()
	if n == 0 || n > maxTypes {
		s.fail("%d types", n)
		return nil
	}
	sigs := make([]bool, 0, n)
	for range n {
		if s.byte() != 0x60 {
			s.fail("type is not a function")
			return nil
		}
		params := s.u32()
		if params > 16 {
			s.fail("%d parameters", params)
			return nil
		}
		match := params == NumParams
		for range params {
			t := ValType(s.byte())
			if t != I32 && t != I64 {
				s.fail("parameter of type %#x", byte(t))
				return nil
			}
			match = match && t == I64
		}
		results := s.u32()
		if results > 1 {
			s.fail("%d results", results)
			return nil
		}
		match = match && results == 1
		for range results {
			t := ValType(s.byte())
			if t != I32 && t != I64 {
				s.fail("result of type %#x", byte(t))
				return nil
			}
			match = match && t == I64
		}
		sigs = append(sigs, match)
	}
	return sigs
}

// parseImports accepts env.memory, a 64-bit memory without a maximum,
// not shared, and nothing else. It returns the memory's minimum size.
func parseImports(s *reader) uint64 {
	if n := s.u32(); n != 1 {
		s.fail("%d imports", n)
		return 0
	}
	if mod, name := s.name(), s.name(); s.err == nil && (mod != "env" || name != "memory") {
		s.fail("import %q.%q", mod, name)
		return 0
	}
	if k := s.byte(); s.err == nil && k != importKindMemory {
		s.fail("import of kind %d", k)
		return 0
	}
	if fl := s.byte(); s.err == nil && fl != limitsMemory64 {
		s.fail("memory limits flags %#x", fl)
		return 0
	}
	pages := s.uleb(64)
	if pages > 1<<32 {
		s.fail("memory of %d pages", pages)
		return 0
	}
	return pages << 16
}

func parseExports(s *reader) {
	if n := s.u32(); n != 1 {
		s.fail("%d exports", n)
		return
	}
	if name := s.name(); s.err == nil && name != "f" {
		s.fail("export %q", name)
		return
	}
	if k := s.byte(); s.err == nil && k != exportKindFunc {
		s.fail("export of kind %d", k)
		return
	}
	if i := s.u32(); s.err == nil && i != 0 {
		s.fail("export of function %d", i)
	}
}

// control is one entry of the validator's control stack.
type control struct {
	op          byte
	result      ValType
	height      int
	unreachable bool
	start       int
}

// labelType is what a branch to c carries: nothing for a loop, the
// result otherwise.
func (c *control) labelType() ValType {
	if c.op == opLoop {
		return noType
	}
	return c.result
}

// validator holds the type state of parseBody.
type validator struct {
	r      *reader
	vals   []ValType
	ctrls  []control
	maxH   int
	locals []ValType
}

func (v *validator) push(t ValType) {
	v.vals = append(v.vals, t)
	if len(v.vals) > v.maxH {
		v.maxH = len(v.vals)
	}
	if len(v.vals) > MaxStackHeight {
		v.r.fail("operand stack above %d", MaxStackHeight)
	}
}

// pop pops a value of type want (noType: any type) and returns its
// type; in unreachable code an empty stack gives an unknown value.
func (v *validator) pop(want ValType) ValType {
	c := &v.ctrls[len(v.ctrls)-1]
	if len(v.vals) == c.height {
		if c.unreachable {
			return want
		}
		v.r.fail("operand stack underflow")
		return want
	}
	t := v.vals[len(v.vals)-1]
	v.vals = v.vals[:len(v.vals)-1]
	if want != noType && t != noType && t != want {
		v.r.fail("operand of type %v where %v is expected", t, want)
	}
	if t == noType {
		return want
	}
	return t
}

func (v *validator) unreachable() {
	c := &v.ctrls[len(v.ctrls)-1]
	v.vals = v.vals[:c.height]
	c.unreachable = true
}

// label is the control entry a branch of depth d goes to.
func (v *validator) label(d uint64) *control {
	if d >= uint64(len(v.ctrls)) {
		v.r.fail("branch depth %d of %d", d, len(v.ctrls))
		return nil
	}
	return &v.ctrls[len(v.ctrls)-1-int(d)]
}

// memSize is the access size of a load or store opcode, and whether it
// loads, and the type of the value.
func memAccess(op byte) (size uint64, load bool, t ValType, ok bool) {
	switch op {
	case opI32Load:
		return 4, true, I32, true
	case opI64Load:
		return 8, true, I64, true
	case opI32Load8S, opI32Load8U:
		return 1, true, I32, true
	case opI32Load16S, opI32Load16U:
		return 2, true, I32, true
	case opI64Load8S, opI64Load8U:
		return 1, true, I64, true
	case opI64Load16S, opI64Load16U:
		return 2, true, I64, true
	case opI64Load32S, opI64Load32U:
		return 4, true, I64, true
	case opI32Store:
		return 4, false, I32, true
	case opI64Store:
		return 8, false, I64, true
	case opI32Store8:
		return 1, false, I32, true
	case opI32Store16:
		return 2, false, I32, true
	case opI64Store8:
		return 1, false, I64, true
	case opI64Store16:
		return 2, false, I64, true
	case opI64Store32:
		return 4, false, I64, true
	}
	return 0, false, noType, false
}

// numericSig gives the operand and result types of a numeric opcode:
// unary ops have one operand (a == noType for constants, which are
// handled elsewhere).
func numericSig(op byte) (a, b, res ValType, ok bool) {
	switch {
	case op == opI32Eqz:
		return I32, noType, I32, true
	case op >= opI32Eq && op <= opI32GeU:
		return I32, I32, I32, true
	case op == opI64Eqz:
		return I64, noType, I32, true
	case op >= opI64Eq && op <= opI64GeU:
		return I64, I64, I32, true
	case op >= opI32Clz && op <= opI32Popcnt:
		return I32, noType, I32, true
	case op >= opI32Add && op <= opI32Rotr:
		return I32, I32, I32, true
	case op >= opI64Clz && op <= opI64Popcnt:
		return I64, noType, I64, true
	case op >= opI64Add && op <= opI64Rotr:
		return I64, I64, I64, true
	case op == opI32WrapI64:
		return I64, noType, I32, true
	case op == opI64ExtendI32S || op == opI64ExtendI32U:
		return I32, noType, I64, true
	case op == opI32Extend8S || op == opI32Extend16S:
		return I32, noType, I32, true
	case op >= opI64Extend8S && op <= opI64Extend32S:
		return I64, noType, I64, true
	}
	return noType, noType, noType, false
}

func blockType(r *reader) ValType {
	switch c := r.byte(); c {
	case blockTypeEmpty:
		return noType
	case byte(I32), byte(I64):
		return ValType(c)
	default:
		r.fail("block type %#x", c)
		return noType
	}
}

// parseBody decodes and validates the function body.
func parseBody(f *Func, code []byte, outer *reader) {
	r := &reader{b: code}
	defer func() {
		if r.err != nil && outer.err == nil {
			outer.err = r.err
		}
	}()
	locals := make([]ValType, NumParams, 64)
	for i := range locals {
		locals[i] = I64
	}
	groups := r.u32()
	for range groups {
		n := r.u32()
		t := ValType(r.byte())
		if r.err != nil {
			return
		}
		if t != I32 && t != I64 {
			r.fail("local of type %#x", byte(t))
			return
		}
		if uint64(n)+uint64(len(locals)) > MaxLocals {
			r.fail("more than %d locals", MaxLocals)
			return
		}
		for range n {
			locals = append(locals, t)
		}
	}
	f.Locals = locals
	v := &validator{r: r, locals: locals}
	v.ctrls = append(v.ctrls, control{op: opBlock, result: I64, start: -1})
	// open holds, for every control entry, the index of its block, loop
	// or if instruction, and of its else, to fill in End and Else.
	type openBlock struct{ at, elseAt int }
	open := []openBlock{{at: -1, elseAt: -1}}
	for r.err == nil {
		if r.pos >= len(r.b) {
			r.fail("body ends inside a block")
			return
		}
		op := r.byte()
		in := Inst{Op: op}
		at := len(f.Code)
		switch op {
		case opUnreachable:
			v.unreachable()
		case opNop:
		case opBlock, opLoop, opIf:
			t := blockType(r)
			in.Imm = uint64(t)
			if op == opIf {
				v.pop(I32)
			}
			if len(v.ctrls) >= MaxControlDepth {
				r.fail("blocks nested deeper than %d", MaxControlDepth)
			}
			v.ctrls = append(v.ctrls, control{op: op, result: t, height: len(v.vals), start: at})
			open = append(open, openBlock{at: at, elseAt: -1})
		case opElse:
			c := &v.ctrls[len(v.ctrls)-1]
			if c.op != opIf {
				r.fail("else outside an if")
				break
			}
			endBlock(v, c)
			v.vals = v.vals[:c.height]
			c.op = opElse
			c.unreachable = false
			open[len(open)-1].elseAt = at
		case opEnd:
			c := v.ctrls[len(v.ctrls)-1]
			if c.op == opIf && c.result != noType {
				r.fail("if with a result and no else")
				break
			}
			endBlock(v, &c)
			v.ctrls = v.ctrls[:len(v.ctrls)-1]
			ob := open[len(open)-1]
			open = open[:len(open)-1]
			if ob.at >= 0 {
				f.Code[ob.at].End = int32(at)
				f.Code[ob.at].Else = int32(at)
				if ob.elseAt >= 0 {
					f.Code[ob.at].Else = int32(ob.elseAt)
					f.Code[ob.elseAt].End = int32(at)
				}
			}
			v.vals = v.vals[:c.height]
			if len(v.ctrls) == 0 {
				// The function's end: it must be the last byte.
				f.Code = append(f.Code, in)
				if r.pos != len(r.b) {
					r.fail("%d bytes after the function's end", len(r.b)-r.pos)
				}
				f.MaxHeight = v.maxH
				return
			}
			if c.result != noType {
				v.push(c.result)
			}
		case opBr:
			d := r.u32()
			in.Imm = uint64(d)
			if l := v.label(uint64(d)); l != nil {
				if t := l.labelType(); t != noType {
					v.pop(t)
				}
			}
			v.unreachable()
		case opBrIf:
			d := r.u32()
			in.Imm = uint64(d)
			v.pop(I32)
			if l := v.label(uint64(d)); l != nil {
				if t := l.labelType(); t != noType {
					v.push(v.pop(t))
				}
			}
		case opBrTable:
			n := r.u32()
			if uint64(n) > uint64(len(r.b)) {
				r.fail("br_table of %d targets", n)
				break
			}
			in.Table = make([]uint32, 0, n+1)
			for range n + 1 {
				in.Table = append(in.Table, r.u32())
			}
			if r.err != nil {
				break
			}
			v.pop(I32)
			def := v.label(uint64(in.Table[n]))
			if def == nil {
				break
			}
			for _, d := range in.Table[:n] {
				l := v.label(uint64(d))
				if l != nil && l.labelType() != def.labelType() {
					r.fail("br_table targets of different types")
				}
			}
			if t := def.labelType(); t != noType {
				v.pop(t)
			}
			v.unreachable()
		case opReturn:
			v.pop(I64)
			v.unreachable()
		case opDrop:
			v.pop(noType)
		case opSelect:
			v.pop(I32)
			t1 := v.pop(noType)
			t2 := v.pop(t1)
			if t1 == noType {
				t1 = t2
			}
			v.push(t1)
		case opLocalGet, opLocalSet, opLocalTee:
			i := r.u32()
			in.Imm = uint64(i)
			if uint64(i) >= uint64(len(locals)) {
				r.fail("local %d of %d", i, len(locals))
				break
			}
			t := locals[i]
			switch op {
			case opLocalGet:
				v.push(t)
			case opLocalSet:
				v.pop(t)
			case opLocalTee:
				v.pop(t)
				v.push(t)
			}
		case opI32Const:
			in.Imm = uint64(uint32(int32(r.sleb(32))))
			v.push(I32)
		case opI64Const:
			in.Imm = uint64(r.sleb(64))
			v.push(I64)
		default:
			if size, load, t, ok := memAccess(op); ok {
				align := r.u32()
				// Bit 6 of the alignment field would name a memory
				// (multi-memory); the alignment may not exceed the
				// access's natural one.
				if r.err == nil && (align >= 64 || uint64(1)<<align > size) {
					r.fail("alignment 2^%d for an access of %d bytes", align, size)
					break
				}
				in.Imm = r.uleb(64)
				if load {
					v.pop(I64)
					v.push(t)
				} else {
					v.pop(t)
					v.pop(I64)
				}
				break
			}
			a, b, res, ok := numericSig(op)
			if !ok {
				r.fail("opcode %#x is not accepted", op)
				break
			}
			if b != noType {
				v.pop(b)
			}
			v.pop(a)
			v.push(res)
		}
		f.Code = append(f.Code, in)
	}
}

// endBlock validates the stack at the end of c's code (an end, or an
// else): exactly its result.
func endBlock(v *validator, c *control) {
	if c.result != noType {
		v.pop(c.result)
	}
	if len(v.vals) != c.height {
		v.r.fail("%d values left at the end of a block", len(v.vals)-c.height)
	}
}
