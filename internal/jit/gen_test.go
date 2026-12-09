package jit

import (
	"math/rand"
)

// gen writes random valid modules of the accepted subset: expressions
// and statements over every accepted instruction, with loops that count
// down a counter of their own so that they end, memory accesses mostly
// in bounds and sometimes near the end or past it, and values kept on
// the operand stack across blocks and deep enough to run out of
// registers.
type gen struct {
	r        *rand.Rand
	b        []byte
	locals   []ValType
	settable []int // locals random code may set
	counter  int   // first loop counter local
	ctrl     []genFrame
	fuel     int
	memSize  uint64
	loops    int
}

type genFrame struct {
	loop   bool
	result ValType
	fn     bool
}

const genLoopNest = 3

func (g *gen) op(b ...byte) { g.b = append(g.b, b...) }

func (g *gen) uleb(v uint64) {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			g.b = append(g.b, c|0x80)
			continue
		}
		g.b = append(g.b, c)
		return
	}
}

func (g *gen) sleb(v int64) {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && c&0x40 == 0) || (v == -1 && c&0x40 != 0) {
			g.b = append(g.b, c)
			return
		}
		g.b = append(g.b, c|0x80)
	}
}

func (g *gen) chance(n int) bool { return g.r.Intn(n) == 0 }

// constant is a value likely to find edge cases.
func (g *gen) constant(t ValType) uint64 {
	var v uint64
	switch g.r.Intn(10) {
	case 0:
		v = 0
	case 1:
		v = 1
	case 2:
		v = ^uint64(0)
	case 3:
		v = 1 << g.r.Intn(64)
	case 4:
		v = uint64(g.r.Intn(8192))
	case 5:
		v = -uint64(g.r.Intn(8192))
	case 6:
		v = 1<<63 - uint64(g.r.Intn(3))
	case 7:
		v = uint64(g.r.Intn(1<<24)) << 12
	default:
		v = g.r.Uint64()
	}
	if t == I32 {
		if g.chance(4) {
			v = uint64(int64(int32(v))) // the sign-extended form
		}
		v &= 0xffffffff
	}
	return v
}

func (g *gen) pushConst(t ValType, v uint64) {
	if t == I32 {
		g.op(opI32Const)
		g.sleb(int64(int32(uint32(v))))
	} else {
		g.op(opI64Const)
		g.sleb(int64(v))
	}
}

func (g *gen) localOf(t ValType, settable bool) (int, bool) {
	var cands []int
	if settable {
		for _, l := range g.settable {
			if g.locals[l] == t {
				cands = append(cands, l)
			}
		}
	} else {
		for l, lt := range g.locals {
			if lt == t {
				cands = append(cands, l)
			}
		}
	}
	if len(cands) == 0 {
		return 0, false
	}
	return cands[g.r.Intn(len(cands))], true
}

func (g *gen) leaf(t ValType) {
	if l, ok := g.localOf(t, false); ok && !g.chance(3) {
		g.op(opLocalGet)
		g.uleb(uint64(l))
		return
	}
	g.pushConst(t, g.constant(t))
}

// binaryOps are the two-operand instructions of i32; i64's are 0x12
// higher.
var binaryOps = []byte{opI32Add, opI32Sub, opI32Mul, opI32DivS, opI32DivU, opI32RemS, opI32RemU, opI32And,
	opI32Or, opI32Xor, opI32Shl, opI32ShrS, opI32ShrU, opI32Rotl, opI32Rotr}

func shift64(op byte, t ValType) byte {
	if t == I64 {
		return op + (opI64Clz - opI32Clz)
	}
	return op
}

// expr writes an expression of type t.
func (g *gen) expr(t ValType, d int) {
	g.fuel--
	if d <= 0 || g.fuel <= 0 {
		g.leaf(t)
		return
	}
	switch g.r.Intn(17) {
	case 0, 1:
		g.leaf(t)
	case 2, 3, 4:
		op := binaryOps[g.r.Intn(len(binaryOps))]
		g.expr(t, d-1)
		switch op {
		case opI32DivS, opI32DivU, opI32RemS, opI32RemU:
			// Mostly a divisor that is not zero; sometimes any.
			g.expr(t, d-1)
			if !g.chance(8) {
				g.pushConst(t, 1)
				g.op(shift64(opI32Or, t))
			}
		default:
			g.expr(t, d-1)
		}
		g.op(shift64(op, t))
	case 5:
		g.expr(t, d-1)
		ops := []byte{opI32Clz, opI32Ctz, opI32Popcnt}
		g.op(shift64(ops[g.r.Intn(3)], t))
		if g.chance(2) {
			if t == I32 {
				g.op([]byte{opI32Extend8S, opI32Extend16S}[g.r.Intn(2)])
			} else {
				g.op([]byte{opI64Extend8S, opI64Extend16S, opI64Extend32S}[g.r.Intn(3)])
			}
		}
	case 6:
		if t == I32 {
			if g.chance(2) {
				g.expr(I64, d-1)
				g.op(opI32WrapI64)
			} else {
				ot := []ValType{I32, I64}[g.r.Intn(2)]
				g.expr(ot, d-1)
				g.expr(ot, d-1)
				base := byte(opI32Eq)
				if ot == I64 {
					base = opI64Eq
				}
				g.op(base + byte(g.r.Intn(10)))
			}
		} else {
			g.expr(I32, d-1)
			g.op([]byte{opI64ExtendI32S, opI64ExtendI32U}[g.r.Intn(2)])
		}
	case 7:
		if t == I32 {
			ot := []ValType{I32, I64}[g.r.Intn(2)]
			g.expr(ot, d-1)
			if ot == I32 {
				g.op(opI32Eqz)
			} else {
				g.op(opI64Eqz)
			}
		} else {
			g.load(t, d)
		}
	case 8, 9:
		g.load(t, d)
	case 10:
		g.expr(t, d-1)
		g.expr(t, d-1)
		g.cond(d - 1)
		g.op(opSelect)
	case 11:
		// if with a result.
		g.cond(d - 1)
		g.op(opIf, byte(t))
		g.ctrl = append(g.ctrl, genFrame{result: t})
		g.stmts(g.r.Intn(2), d-1)
		g.expr(t, d-1)
		g.op(opElse)
		g.stmts(g.r.Intn(2), d-1)
		g.expr(t, d-1)
		g.op(opEnd)
		g.ctrl = g.ctrl[:len(g.ctrl)-1]
	case 12:
		// A block with a result, left early by br_if or br_table.
		g.op(opBlock, byte(t))
		g.ctrl = append(g.ctrl, genFrame{result: t})
		if g.chance(2) {
			g.op(opBlock, byte(t))
			g.ctrl = append(g.ctrl, genFrame{result: t})
			g.expr(t, d-1)
			g.cond(d - 1)
			g.op(opBrTable)
			n := 1 + g.r.Intn(3)
			g.uleb(uint64(n))
			for range n + 1 {
				g.uleb(uint64(g.r.Intn(2)))
			}
			g.op(opEnd)
			g.ctrl = g.ctrl[:len(g.ctrl)-1]
			g.expr(t, d-1)
			g.op(shift64(opI32Xor, t))
		} else {
			g.stmts(g.r.Intn(2), d-1)
			g.expr(t, d-1)
			g.cond(d - 1)
			g.op(opBrIf, 0)
			g.op(opDrop)
			g.expr(t, d-1)
		}
		g.op(opEnd)
		g.ctrl = g.ctrl[:len(g.ctrl)-1]
	case 13:
		if l, ok := g.localOf(t, true); ok {
			g.expr(t, d-1)
			g.op(opLocalTee)
			g.uleb(uint64(l))
		} else {
			g.leaf(t)
		}
	case 14:
		// A right-leaning chain: every left operand waits on the stack,
		// so a long one runs out of registers.
		n := 4 + g.r.Intn(14)
		for range n {
			g.leaf(t)
			g.pushConst(t, g.constant(t))
			g.op(shift64(opI32Add, t))
		}
		g.expr(t, d-1)
		for range n {
			g.op(shift64([]byte{opI32Add, opI32Xor, opI32Sub, opI32Mul}[g.r.Intn(4)], t))
		}
	case 15:
		// A value kept below a block.
		g.expr(t, d-1)
		g.op(opBlock, blockTypeEmpty)
		g.ctrl = append(g.ctrl, genFrame{})
		g.stmts(1+g.r.Intn(2), d-1)
		g.op(opEnd)
		g.ctrl = g.ctrl[:len(g.ctrl)-1]
		g.expr(t, d-1)
		g.op(shift64(opI32Sub, t))
	default:
		g.expr(t, d-1)
		g.expr(t, d-1)
		g.op(shift64([]byte{opI32Add, opI32And, opI32Or}[g.r.Intn(3)], t))
	}
}

// cond writes an i32 to test.
func (g *gen) cond(d int) {
	switch g.r.Intn(4) {
	case 0:
		g.expr(I32, d)
	case 1:
		ot := []ValType{I32, I64}[g.r.Intn(2)]
		g.expr(ot, d)
		if ot == I32 {
			g.op(opI32Eqz)
		} else {
			g.op(opI64Eqz)
		}
		if g.chance(3) {
			g.op(opI32Eqz)
		}
	default:
		ot := []ValType{I32, I64}[g.r.Intn(2)]
		g.expr(ot, d)
		g.expr(ot, d)
		base := byte(opI32Eq)
		if ot == I64 {
			base = opI64Eq
		}
		g.op(base + byte(g.r.Intn(10)))
	}
}

// address writes an i64 address and returns the offset to use with it.
func (g *gen) address(d int) uint64 {
	switch n := g.r.Intn(200); {
	case n == 0:
		// Anything, out of bounds most likely.
		g.expr(I64, d)
		return g.constant(I64)
	case n == 1:
		// At the memory's end.
		g.pushConst(I64, g.memSize-uint64(g.r.Intn(16)))
		return uint64(g.r.Intn(3))
	case n == 2:
		// Near the end, in a register.
		g.expr(I64, d)
		g.pushConst(I64, 15)
		g.op(opI64And)
		g.pushConst(I64, g.memSize-16)
		g.op(opI64Add)
		return uint64(g.r.Intn(2))
	case n < 30:
		// A large offset.
		g.expr(I64, d)
		g.pushConst(I64, g.memSize/2-1)
		g.op(opI64And)
		return uint64(g.r.Intn(int(g.memSize/2 - 8)))
	case n < 50:
		g.pushConst(I64, uint64(g.r.Intn(int(g.memSize-64))))
		return uint64(g.r.Intn(56))
	case n < 105:
		// A parameter plus a masked index, as kwemu addresses a TLB
		// entry.
		g.op(opLocalGet, byte(g.r.Intn(3)))
		g.indexExpr(d)
		g.op(opI64Add)
		return 8 * uint64(g.r.Intn(64))
	case n < 120:
		// A local, which may hold such an address (indexedLocal), or
		// anything another statement put there since.
		if l, ok := g.localOf(I64, true); ok {
			g.op(opLocalGet)
			g.uleb(uint64(l))
			return 8 * uint64(g.r.Intn(16))
		}
		g.pushConst(I64, 0)
		return 0
	case n < 150:
		// A parameter as is, as kwemu addresses its registers and its
		// CPU's state: the code tests it once, on entry.
		g.op(opLocalGet, byte(g.r.Intn(3)))
		switch g.r.Intn(60) {
		case 0:
			return uint64(g.r.Intn(int(g.memSize)))
		case 1:
			return uint64(g.r.Intn(1 << 20))
		default:
			return 8 * uint64(g.r.Intn(64))
		}
	default:
		// Anywhere but the last 64 bytes, which the cases above reach.
		g.expr(I64, d)
		g.pushConst(I64, g.memSize/2-1)
		g.op(opI64And)
		if g.chance(2) {
			g.pushConst(I64, g.memSize/2-64)
			g.op(opI64Add)
		}
		return uint64(g.r.Intn(64))
	}
}

// indexExpr writes an i64 that an and with a constant bounds: mostly a
// power of two less one, as kwemu's, sometimes another constant.
func (g *gen) indexExpr(d int) {
	g.expr(I64, d-1)
	var m uint64
	switch g.r.Intn(4) {
	case 0:
		m = uint64(g.r.Intn(4096))
	case 1:
		m = 0x3ff0
	default:
		m = 1<<(1+g.r.Intn(14)) - 1
	}
	if g.chance(5) {
		// A constant index.
		g.op(opDrop)
		g.pushConst(I64, m)
		return
	}
	g.pushConst(I64, m)
	g.op(opI64And)
}

// indexedLocal sets an i64 local to a parameter plus a masked index.
func (g *gen) indexedLocal(d int) {
	l, ok := g.localOf(I64, true)
	if !ok {
		return
	}
	g.op(opLocalGet, byte(g.r.Intn(3)))
	g.indexExpr(d)
	if g.chance(2) {
		g.op(opI64Add, opLocalSet)
		g.uleb(uint64(l))
		return
	}
	g.op(opI64Add, opLocalTee)
	g.uleb(uint64(l))
	g.op(opI64Load, 3)
	g.uleb(8 * uint64(g.r.Intn(16)))
	g.op(opDrop)
}

var loads32 = []byte{opI32Load, opI32Load8S, opI32Load8U, opI32Load16S, opI32Load16U}
var loads64 = []byte{opI64Load, opI64Load8S, opI64Load8U, opI64Load16S, opI64Load16U, opI64Load32S, opI64Load32U}

func (g *gen) memarg(op byte, off uint64) {
	size, _, _, _ := memAccess(op)
	align := 0
	for 1<<(align+1) <= int(size) {
		align++
	}
	g.uleb(uint64(g.r.Intn(align + 1)))
	g.uleb(off)
}

func (g *gen) load(t ValType, d int) {
	off := g.address(d - 1)
	ops := loads32
	if t == I64 {
		ops = loads64
	}
	op := ops[g.r.Intn(len(ops))]
	g.op(op)
	g.memarg(op, off)
}

func (g *gen) store(d int) {
	off := g.address(d - 1)
	t := []ValType{I32, I64}[g.r.Intn(2)]
	g.expr(t, d-1)
	var op byte
	if t == I32 {
		op = []byte{opI32Store, opI32Store8, opI32Store16}[g.r.Intn(3)]
	} else {
		op = []byte{opI64Store, opI64Store8, opI64Store16, opI64Store32}[g.r.Intn(4)]
	}
	g.op(op)
	g.memarg(op, off)
}

// voidDepth picks the depth of an enclosing block without a result
// that is not a loop, or -1.
func (g *gen) voidDepth() int {
	var cands []int
	for d := 0; d < len(g.ctrl); d++ {
		f := g.ctrl[len(g.ctrl)-1-d]
		if !f.loop && !f.fn && f.result == noType {
			cands = append(cands, d)
		}
	}
	if len(cands) == 0 {
		return -1
	}
	return cands[g.r.Intn(len(cands))]
}

func (g *gen) stmts(n, d int) {
	for range n {
		g.stmt(d)
	}
}

func (g *gen) stmt(d int) {
	g.fuel--
	if g.fuel <= 0 || d <= 0 {
		if l, ok := g.localOf(I64, true); ok {
			g.leaf(I64)
			g.op(opLocalSet)
			g.uleb(uint64(l))
		}
		return
	}
	switch g.r.Intn(16) {
	case 14, 15:
		g.indexedLocal(d)
	case 0, 1, 2:
		t := []ValType{I32, I64}[g.r.Intn(2)]
		if l, ok := g.localOf(t, true); ok {
			g.expr(t, d-1)
			g.op(opLocalSet)
			g.uleb(uint64(l))
		}
	case 3, 4:
		g.store(d)
	case 5:
		g.cond(d - 1)
		g.op(opIf, blockTypeEmpty)
		g.ctrl = append(g.ctrl, genFrame{})
		g.stmts(1+g.r.Intn(3), d-1)
		if g.chance(2) {
			g.op(opElse)
			g.stmts(1+g.r.Intn(3), d-1)
		}
		g.op(opEnd)
		g.ctrl = g.ctrl[:len(g.ctrl)-1]
	case 6:
		g.op(opBlock, blockTypeEmpty)
		g.ctrl = append(g.ctrl, genFrame{})
		g.stmts(g.r.Intn(3), d-1)
		if vd := g.voidDepth(); vd >= 0 {
			g.cond(d - 1)
			g.op(opBrIf)
			g.uleb(uint64(vd))
		}
		g.stmts(g.r.Intn(3), d-1)
		if g.chance(4) {
			if vd := g.voidDepth(); vd >= 0 {
				g.op(opBr)
				g.uleb(uint64(vd))
			}
		}
		g.op(opEnd)
		g.ctrl = g.ctrl[:len(g.ctrl)-1]
	case 7, 8:
		g.countedLoop(d)
	case 9:
		// br_table over three blocks.
		for range 3 {
			g.op(opBlock, blockTypeEmpty)
			g.ctrl = append(g.ctrl, genFrame{})
		}
		g.expr(I32, d-1)
		if g.chance(2) {
			g.pushConst(I32, 7)
			g.op(opI32And)
		}
		n := g.r.Intn(6)
		g.op(opBrTable)
		g.uleb(uint64(n))
		for range n + 1 {
			vd := g.voidDepth()
			if vd < 0 || g.chance(2) {
				vd = g.r.Intn(3)
			}
			g.uleb(uint64(vd))
		}
		for range 3 {
			g.op(opEnd)
			g.ctrl = g.ctrl[:len(g.ctrl)-1]
			g.stmts(g.r.Intn(2), d-1)
		}
	case 10:
		// A return taken sometimes.
		g.cond(d - 1)
		g.op(opIf, blockTypeEmpty)
		g.ctrl = append(g.ctrl, genFrame{})
		g.expr(I64, d-1)
		if g.chance(2) {
			g.op(opReturn)
		} else {
			g.op(opBr)
			g.uleb(uint64(len(g.ctrl) - 1))
		}
		g.op(opEnd)
		g.ctrl = g.ctrl[:len(g.ctrl)-1]
	case 11:
		g.expr([]ValType{I32, I64}[g.r.Intn(2)], d-1)
		g.op(opDrop)
	case 12:
		if g.chance(16) {
			// A trap taken rarely.
			g.cond(d - 1)
			g.op(opIf, blockTypeEmpty, opUnreachable, opEnd)
		} else {
			g.op(opNop)
		}
	default:
		// A value kept below a block, then stored.
		if l, ok := g.localOf(I64, true); ok {
			g.expr(I64, d-1)
			g.op(opBlock, blockTypeEmpty)
			g.ctrl = append(g.ctrl, genFrame{})
			g.stmts(1+g.r.Intn(2), d-1)
			g.op(opEnd)
			g.ctrl = g.ctrl[:len(g.ctrl)-1]
			g.op(opLocalSet)
			g.uleb(uint64(l))
		}
	}
}

// countedLoop writes a loop that runs a few times, counted down in a
// local no other code sets; its back edge is a br_if or a br_table.
func (g *gen) countedLoop(d int) {
	if g.loops >= genLoopNest {
		g.op(opNop)
		return
	}
	c := g.counter + g.loops
	g.loops++
	defer func() { g.loops-- }()
	g.pushConst(I64, uint64(1+g.r.Intn(5)))
	g.op(opLocalSet)
	g.uleb(uint64(c))
	viaTable := g.chance(3)
	if viaTable {
		g.op(opBlock, blockTypeEmpty)
		g.ctrl = append(g.ctrl, genFrame{})
	}
	g.op(opLoop, blockTypeEmpty)
	g.ctrl = append(g.ctrl, genFrame{loop: true})
	g.stmts(1+g.r.Intn(3), d-1)
	g.op(opLocalGet)
	g.uleb(uint64(c))
	g.pushConst(I64, 1)
	g.op(opI64Sub, opLocalTee)
	g.uleb(uint64(c))
	g.pushConst(I64, 0)
	g.op(opI64Ne)
	if viaTable {
		// Index 1 (counter not zero) continues, 0 leaves.
		g.op(opBrTable, 2, 1, 0, 1)
	} else {
		g.op(opBrIf, 0)
	}
	g.op(opEnd)
	g.ctrl = g.ctrl[:len(g.ctrl)-1]
	if viaTable {
		g.op(opEnd)
		g.ctrl = g.ctrl[:len(g.ctrl)-1]
	}
}

// module writes a whole random module and returns it.
func genModule(seed int64, memSize uint64) []byte {
	r := rand.New(rand.NewSource(seed))
	g := &gen{r: r, memSize: memSize, fuel: 100 + r.Intn(600)}
	nlocals := r.Intn(40)
	if r.Intn(4) == 0 {
		nlocals += 60
	}
	g.locals = []ValType{I64, I64, I64, I64}
	for i := 0; i < nlocals; i++ {
		t := I64
		if r.Intn(3) == 0 {
			t = I32
		}
		g.settable = append(g.settable, len(g.locals))
		g.locals = append(g.locals, t)
	}
	g.counter = len(g.locals)
	for range genLoopNest {
		g.locals = append(g.locals, I64)
	}
	g.ctrl = []genFrame{{fn: true, result: I64}}
	g.stmts(1+r.Intn(8), 6)
	g.expr(I64, 5)
	g.op(opEnd)
	return assembleModule(g.locals[NumParams:], g.b, 1, r.Intn(2) == 0)
}

// assembleModule wraps a body into the module kwemu's form: the types,
// the memory import, the function and its export.
func assembleModule(locals []ValType, body []byte, minPages uint64, secondType bool) []byte {
	var m []byte
	uleb := func(b []byte, v uint64) []byte {
		for {
			c := byte(v & 0x7f)
			v >>= 7
			if v != 0 {
				b = append(b, c|0x80)
				continue
			}
			return append(b, c)
		}
	}
	section := func(id byte, content []byte) {
		m = append(m, id)
		m = uleb(m, uint64(len(content)))
		m = append(m, content...)
	}
	m = append(m, 0, 'a', 's', 'm', 1, 0, 0, 0)
	types := []byte{1, 0x60, 4, 0x7e, 0x7e, 0x7e, 0x7e, 1, 0x7e}
	if secondType {
		types = []byte{2, 0x60, 4, 0x7e, 0x7e, 0x7e, 0x7e, 1, 0x7e, 0x60, 3, 0x7e, 0x7e, 0x7e, 1, 0x7e}
	}
	section(sectionType, types)
	imp := []byte{1, 3, 'e', 'n', 'v', 6, 'm', 'e', 'm', 'o', 'r', 'y', importKindMemory, limitsMemory64}
	imp = uleb(imp, minPages)
	section(sectionImport, imp)
	section(sectionFunction, []byte{1, 0})
	section(sectionExport, []byte{1, 1, 'f', exportKindFunc, 0})
	var fn []byte
	fn = uleb(fn, uint64(len(locals)))
	for _, t := range locals {
		fn = append(fn, 1, byte(t))
	}
	fn = append(fn, body...)
	var code []byte
	code = uleb(code, 1)
	code = uleb(code, uint64(len(fn)))
	code = append(code, fn...)
	section(sectionCode, code)
	return m
}
