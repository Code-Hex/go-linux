package jit

import "math/bits"

// This file compiles the numeric instructions: comparisons, arithmetic,
// bit operations and conversions. An i32 value is kept zero-extended in
// its 64-bit register; the 32-bit instruction forms keep it so.

// compareCond is the condition a comparison opcode tests, and whether
// it compares 64-bit values.
func compareCond(op byte) (cond, bool) {
	var cc = [...]cond{condEQ, condNE, condLT, condLO, condGT, condHI, condLE, condLS, condGE, condHS}
	switch {
	case op >= opI32Eq && op <= opI32GeU:
		return cc[op-opI32Eq], false
	case op >= opI64Eq && op <= opI64GeU:
		return cc[op-opI64Eq], true
	}
	panic("not a comparison")
}

// swapped is the condition with its operands exchanged.
func (c cond) swapped() cond {
	switch c {
	case condLT:
		return condGT
	case condGT:
		return condLT
	case condLE:
		return condGE
	case condGE:
		return condLE
	case condLO:
		return condHI
	case condHI:
		return condLO
	case condLS:
		return condHS
	case condHS:
		return condLS
	}
	return c
}

// tested says whether the next instruction takes a test as is: an if,
// br_if or select, or an i32.eqz that inverts it.
func (c *compiler) tested() bool {
	n := c.next()
	if n == nil {
		return false
	}
	switch n.Op {
	case opIf, opBrIf, opSelect, opI32Eqz:
		return true
	}
	return false
}

// pushCond leaves the test cd for the next instruction, or writes its
// result into a register when the next instruction is no test.
func (c *compiler) pushCond(cd condition) {
	if c.tested() {
		c.push(operand{kind: kCond, typ: I32, c: cd})
		return
	}
	if !cd.flags {
		// The register is read by the materialization: hold it until
		// the destination is chosen.
		c.emit(rri(encSUBSi, cd.is64, xzr, cd.r, 0))
		cc := condNE
		if cd.zero {
			cc = condEQ
		}
		d := c.dest(I32)
		c.emit(cset(d, cc))
		c.doneCondition(cd)
		return
	}
	d := c.dest(I32)
	c.emit(cset(d, cd.cc))
}

// numeric compiles a numeric instruction.
func (c *compiler) numeric(op byte) {
	switch {
	case op == opI32Eqz || op == opI64Eqz:
		o, pos := c.pop()
		if o.kind == kCond {
			c.pushCond(o.c.inverted())
			return
		}
		v := c.read(o, pos, false)
		c.pushCond(condition{r: v.r, owned: v.owned, is64: op == opI64Eqz, zero: true})
	case op >= opI32Eq && op <= opI32GeU, op >= opI64Eq && op <= opI64GeU:
		c.compare(op)
	case op == opI32Clz || op == opI64Clz || op == opI32Ctz || op == opI64Ctz:
		is64 := op == opI64Clz || op == opI64Ctz
		v := c.popValue(true)
		d := c.dest(typeOf(is64))
		if op == opI32Ctz || op == opI64Ctz {
			c.emit(rr(encRBIT, is64, regS0, v.r))
			c.emit(rr(encCLZ, is64, d, regS0))
		} else {
			c.emit(rr(encCLZ, is64, d, v.r))
		}
		c.done(v)
	case op == opI32Popcnt || op == opI64Popcnt:
		c.popcnt(op == opI64Popcnt)
	case op == opI32WrapI64:
		o, pos := c.pop()
		if o.kind == kConst {
			c.push(operand{kind: kConst, typ: I32, val: o.val & 0xffffffff})
			return
		}
		v := c.read(o, pos, true)
		d := c.dest(I32)
		c.emit(movr(false, d, v.r))
		c.done(v)
	case op == opI64ExtendI32U:
		// The i32 is already zero-extended, wherever it is: the operand
		// only changes type.
		c.stack[len(c.stack)-1].typ = I64
	case op == opI64ExtendI32S || op == opI32Extend8S || op == opI32Extend16S ||
		op == opI64Extend8S || op == opI64Extend16S || op == opI64Extend32S:
		is64, from := op != opI32Extend8S && op != opI32Extend16S, uint32(32)
		switch op {
		case opI32Extend8S, opI64Extend8S:
			from = 8
		case opI32Extend16S, opI64Extend16S:
			from = 16
		}
		v := c.popValue(true)
		d := c.dest(typeOf(is64))
		c.emit(sxt(is64, d, v.r, from))
		c.done(v)
	default:
		c.binary(op)
	}
}

func typeOf(is64 bool) ValType {
	if is64 {
		return I64
	}
	return I32
}

// compare compiles a comparison: cmp, then a test left for the next
// instruction or a cset.
func (c *compiler) compare(op byte) {
	cc, is64 := compareCond(op)
	ob, posB := c.pop()
	oa, posA := c.pop()
	if oa.kind == kConst && ob.kind != kConst {
		oa, ob, posA, posB = ob, oa, posB, posA
		cc = cc.swapped()
	}
	a := c.read(oa, posA, false)
	if ob.kind == kConst {
		k := ob.val
		neg := -k
		if !is64 {
			neg &= 0xffffffff
		}
		if f, ok := addImm(k); ok {
			c.emit(rri(encSUBSi, is64, xzr, a.r, f))
			c.done(a)
			c.pushCond(condition{flags: true, cc: cc})
			return
		}
		if f, ok := addImm(neg); ok && neg != 0 {
			c.emit(rri(encADDSi, is64, xzr, a.r, f))
			c.done(a)
			c.pushCond(condition{flags: true, cc: cc})
			return
		}
	}
	b := c.read(ob, posB, true)
	c.emit(rrr(encSUBS, is64, xzr, a.r, b.r))
	c.done(a)
	c.done(b)
	c.pushCond(condition{flags: true, cc: cc})
}

// binary compiles the two-operand arithmetic and bit instructions.
func (c *compiler) binary(op byte) {
	is64 := op >= opI64Clz
	base := op
	if is64 {
		base = op - (opI64Clz - opI32Clz)
	}
	t := typeOf(is64)
	width := uint64(32)
	if is64 {
		width = 64
	}
	ob, posB := c.pop()
	oa, posA := c.pop()
	commutative := base == opI32Add || base == opI32Mul || base == opI32And || base == opI32Or || base == opI32Xor
	if commutative && oa.kind == kConst && ob.kind != kConst {
		oa, ob, posA, posB = ob, oa, posB, posA
	}
	// What is known of the result: an and with a constant bounds it,
	// and a parameter base plus a bounded value is an offset of the
	// base (see offsetOf).
	pos0 := c.pos
	var bounded bool
	var bound uint64
	var from offsetOf
	switch {
	case base == opI32And && ob.kind == kConst:
		bounded, bound = true, ob.val
	case base == opI32Add && is64:
		from = c.indexedBase(oa, ob)
	}
	defer func() {
		if c.pos != pos0 {
			// dest wrote a local, the one the next instruction sets.
			c.remember(int(c.f.Code[c.pos].Imm), from)
			return
		}
		top := &c.stack[len(c.stack)-1]
		top.bounded, top.bound, top.from = bounded, bound, from
	}()
	// Immediate forms.
	if ob.kind == kConst {
		k := ob.val
		if !is64 {
			k &= 0xffffffff
		}
		neg := -k
		if !is64 {
			neg &= 0xffffffff
		}
		switch base {
		case opI32Add, opI32Sub:
			enc, encNeg := uint32(encADDi), uint32(encSUBi)
			if base == opI32Sub {
				enc, encNeg = encSUBi, encADDi
			}
			if f, ok := addImm(k); ok {
				a := c.read(oa, posA, false)
				d := c.dest(t)
				c.emit(rri(enc, is64, d, a.r, f))
				c.done(a)
				return
			}
			if f, ok := addImm(neg); ok {
				a := c.read(oa, posA, false)
				d := c.dest(t)
				c.emit(rri(encNeg, is64, d, a.r, f))
				c.done(a)
				return
			}
		case opI32And, opI32Or, opI32Xor:
			enc := map[byte]uint32{opI32And: encANDi, opI32Or: encORRi, opI32Xor: encEORi}[base]
			if f, ok := logicalImm(k, is64); ok {
				a := c.read(oa, posA, false)
				d := c.dest(t)
				c.emit(rri(enc, is64, d, a.r, f))
				c.done(a)
				return
			}
		case opI32Shl, opI32ShrS, opI32ShrU, opI32Rotl, opI32Rotr:
			s := uint32(k % width)
			if base == opI32Rotl {
				s = uint32((width - uint64(s)) % width)
			}
			a := c.read(oa, posA, true)
			d := c.dest(t)
			switch {
			case s == 0:
				c.emit(movr(is64, d, a.r))
			case base == opI32Shl:
				c.emit(lslImm(is64, d, a.r, s))
			case base == opI32ShrS:
				c.emit(asrImm(is64, d, a.r, s))
			case base == opI32ShrU:
				c.emit(lsrImm(is64, d, a.r, s))
			default:
				c.emit(rorImm(is64, d, a.r, s))
			}
			c.done(a)
			return
		}
	}
	a := c.read(oa, posA, true)
	b := c.read(ob, posB, true)
	switch base {
	case opI32Add, opI32Sub, opI32And, opI32Or, opI32Xor, opI32Shl, opI32ShrS, opI32ShrU, opI32Rotr:
		enc := map[byte]uint32{
			opI32Add: encADD, opI32Sub: encSUB, opI32And: encAND, opI32Or: encORR, opI32Xor: encEOR,
			opI32Shl: encLSLV, opI32ShrS: encASRV, opI32ShrU: encLSRV, opI32Rotr: encRORV,
		}[base]
		d := c.dest(t)
		c.emit(rrr(enc, is64, d, a.r, b.r))
	case opI32Rotl:
		c.emit(rrr(encSUB, is64, regS0, xzr, b.r))
		d := c.dest(t)
		c.emit(rrr(encRORV, is64, d, a.r, regS0))
	case opI32Mul:
		d := c.dest(t)
		c.emit(madd(encMADD, is64, d, a.r, b.r, xzr))
	case opI32DivU, opI32DivS, opI32RemU, opI32RemS:
		c.divide(base, is64, a, b, ob)
	default:
		panic("not a binary operator")
	}
	c.done(a)
	c.done(b)
}

// indexedBase says whether a + b is a parameter base plus a bounded
// value, and which.
func (c *compiler) indexedBase(a, b operand) offsetOf {
	for _, pair := range [2][2]operand{{a, b}, {b, a}} {
		p, idx := pair[0], pair[1]
		if p.kind != kLocal || p.n >= NumParams || c.base[p.n] == noReg {
			continue
		}
		var bound uint64
		switch {
		case idx.kind == kConst:
			bound = idx.val
		case idx.kind == kReg && idx.bounded:
			bound = idx.bound
		default:
			continue
		}
		if bound >= c.window {
			continue
		}
		// The smallest all-ones mask that keeps every value up to bound.
		mask := uint64(1)<<bits.Len64(bound) - 1
		if mask == 0 {
			mask = 1
		}
		if mask >= c.window {
			continue
		}
		return offsetOf{ok: true, p: p.n, mask: mask}
	}
	return offsetOf{}
}

// divide compiles division and remainder, with wasm's traps: a zero
// divisor, and the quotient of the most negative value by -1.
func (c *compiler) divide(base byte, is64 bool, a, b value, ob operand) {
	signed := base == opI32DivS || base == opI32RemS
	constDivisor := ob.kind == kConst
	k := ob.val
	if !is64 {
		k &= 0xffffffff
	}
	minusOne := uint64(0xffffffff)
	if is64 {
		minusOne = ^uint64(0)
	}
	if !constDivisor || k == 0 {
		c.branch(cbz(is64, b.r), c.traps[statusTrapDivideByZero], fixImm19)
	}
	if base == opI32DivS && (!constDivisor || k == minusOne) {
		// b == -1 and a == min: negs sets V exactly for min.
		ok := newLabel()
		c.emit(rri(encADDSi, is64, xzr, b.r, 1<<10)) // cmn b, #1
		c.bcond(condNE, ok)
		c.emit(rrr(encSUBS, is64, xzr, xzr, a.r)) // negs xzr, a
		c.bcond(condVS, c.traps[statusTrapIntegerOverflow])
		c.bind(ok)
	}
	div := uint32(encUDIV)
	if signed {
		div = encSDIV
	}
	d := c.dest(typeOf(is64))
	if base == opI32DivU || base == opI32DivS {
		c.emit(rrr(div, is64, d, a.r, b.r))
		return
	}
	// a - (a / b) * b; the quotient of min by -1 wraps to min, whose
	// remainder comes out 0 as wasm wants.
	c.emit(rrr(div, is64, regS0, a.r, b.r))
	c.emit(madd(encMSUB, is64, d, regS0, b.r, a.r))
}

// popcnt counts the set bits of a value without SIMD registers: the sum
// of bit pairs, nibbles and bytes, then a multiply that adds the bytes
// into the top one.
func (c *compiler) popcnt(is64 bool) {
	v := c.popValue(true)
	m1, m2, m4, h01, top := uint64(0x5555555555555555), uint64(0x3333333333333333), uint64(0x0f0f0f0f0f0f0f0f), uint64(0x0101010101010101), uint32(56)
	if !is64 {
		top = 24
	}
	f1, _ := logicalImm(m1, is64)
	f2, _ := logicalImm(m2, is64)
	f4, _ := logicalImm(m4, is64)
	c.emit(lsrImm(is64, regS0, v.r, 1))
	c.emit(rri(encANDi, is64, regS0, regS0, f1))
	c.emit(rrr(encSUB, is64, regS0, v.r, regS0))
	c.emit(rri(encANDi, is64, regS1, regS0, f2))
	c.emit(lsrImm(is64, regS0, regS0, 2))
	c.emit(rri(encANDi, is64, regS0, regS0, f2))
	c.emit(rrr(encADD, is64, regS0, regS0, regS1))
	c.emit(lsrImm(is64, regS1, regS0, 4))
	c.emit(rrr(encADD, is64, regS0, regS0, regS1))
	c.emit(rri(encANDi, is64, regS0, regS0, f4))
	c.movImm(regS1, h01, is64)
	c.emit(madd(encMADD, is64, regS0, regS0, regS1, xzr))
	d := c.dest(typeOf(is64))
	c.emit(lsrImm(is64, d, regS0, top))
	c.done(v)
}
