package jit

import (
	"errors"
	"fmt"
	"sort"
)

// The code Compile produces runs with these registers, set by the
// trampoline (enter) before it branches to an entry point:
//
//	x19  the base of the memory
//	x20  the memory's size minus 8: the highest address an 8-byte access
//	     may start at
//	x21  the frame: 8-byte slots, the locals first, then the operand
//	     stack's canonical places
//	x22  the budget: what the code may still do before it suspends
//	x30  the return address into the trampoline
//
// It returns with x0 = the function's result (or, when suspended, the
// loop to resume at) and x1 = a status. It never touches sp, x18 (the
// platform register on darwin), x27 (the Go assembler's temporary), x28
// (the goroutine) or x29 (the frame pointer), never calls, and writes no
// memory but the guest's memory and the frame. Every access of the
// guest's memory is either bounds-tested with its address masked to 0
// past the test (csel: a mispredicted branch past the test uses 0), or
// made through a parameter base (see compiler.base) within the reach
// tested on entry. verify.go proves all of this on the machine code
// before Load makes it executable.
const (
	regMem    reg = 19
	regLimit  reg = 20
	regFrame  reg = 21
	regBudget reg = 22
	// Scratch registers: they never hold a value from one wasm
	// instruction to the next.
	regS0 reg = 16
	regS1 reg = 17
	regS2 reg = 15
)

// pool is the set of registers that hold locals and operand values.
var pool = []reg{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 23, 24, 25, 26}

// minTemps is how many pool registers are kept for operand values; the
// others may be given to locals.
const minTemps = 5

// Status is what the code returns in x1.
const (
	statusReturned uint64 = iota
	statusSuspended
	// statusRecheck: a parameter the code uses as a memory base is out
	// of range for its accesses; the code has done nothing, and the
	// function is to run compiled without that assumption
	// (Program.checked).
	statusRecheck
	statusTrapOutOfBounds
	statusTrapDivideByZero
	statusTrapIntegerOverflow
	statusTrapUnreachable
	numStatus
)

// maxCodeWords bounds the generated code: conditional branches and adr
// reach 2^18 instructions either way.
const maxCodeWords = 1<<18 - 1

// Program is a compiled function, not yet executable.
type Program struct {
	// Code is the machine code; the function's entry is its first
	// instruction.
	Code []uint32
	// Resume has, for every loop, the index of the instruction that
	// resumes the code at that loop's start after it suspended there.
	Resume []int
	// MinMemory is the memory size the code needs at least: accesses
	// through a parameter base reach this far without a test of their
	// own.
	MinMemory uint64
	// source is the module, kept when the code tests parameter bases:
	// it is parsed and compiled again without them when the code
	// returns statusRecheck. (The module's bytes are a fraction of the
	// size of its parsed form.)
	source []byte
}

// maxWindow bounds how far past a parameter base an access may reach
// and still go without a test of its own.
const maxWindow = 1 << 31

// minBaseAccesses is how many accesses through a parameter make it
// worth a register as a base.
const minBaseAccesses = 3

// noReg marks a local that lives in its frame slot.
const noReg reg = 255

type opKind uint8

const (
	kConst opKind = iota // a constant, val
	kLocal               // the value local n holds now
	kReg                 // in register n, owned by this operand
	kSlot                // in its stack position's frame slot
	kCond                // a test just made (c), for the next instruction
)

// operand is one entry of the compiler's model of the operand stack.
type operand struct {
	kind opKind
	typ  ValType
	val  uint64 // kConst: the value, an i32 zero-extended
	n    int    // kLocal: the local; kReg: the register
	c    condition
	// kReg: the value is at most bound (an and with a constant), and,
	// with from.ok, a parameter base plus such a value.
	bounded bool
	bound   uint64
	from    offsetOf
}

// offsetOf says that a value is a parameter base p plus an index of at
// most mask (a power of two less one): kwemu's address of a TLB entry,
// cpu + ((va >> 8) & mask), and of fields at a constant from cpu. An
// access through such a value is compiled as the base's register plus
// the index masked again, so that it stays inside the base's tested
// reach whatever the value really is: the knowledge decides only how
// fast the access is, never whether it stays in bounds.
type offsetOf struct {
	ok   bool
	p    int
	mask uint64
}

// condition is a test whose result is not in a register: the flags of
// a comparison (cc holds), or a register being zero or not.
type condition struct {
	flags bool
	cc    cond // with flags
	r     reg  // without flags: the register tested
	owned bool // r is a temporary to give back after the test
	is64  bool
	zero  bool // without flags: the test holds when r is zero
}

func (c condition) inverted() condition {
	if c.flags {
		c.cc = c.cc.invert()
	} else {
		c.zero = !c.zero
	}
	return c
}

type fixupKind uint8

const (
	fixB     fixupKind = iota // b: imm26
	fixImm19                  // b.cond, cbz, cbnz
	fixADR
)

type fixup struct {
	at   int
	kind fixupKind
}

type label struct {
	pos    int // -1 until bound
	fixups []fixup
}

func newLabel() *label { return &label{pos: -1} }

// frame is one entry of the control stack.
type frame struct {
	op     byte // opBlock, opLoop, opIf, opElse, or opEnd for the function
	result ValType
	base   int    // operand stack height at entry
	target *label // where a branch to it goes: the end, or the loop's start
	orElse *label // an if's false branch, until its else
	loop   int    // a loop's index (Program.Resume)
	// branched records a branch to the end of a block or if; elseJump
	// the branch from the end of an if's true branch past its else.
	branched, elseJump bool
	// The offset knowledge (compiler.known) on entry to an if, and at
	// the end of its true branch when that end is reachable.
	knownAtIf, knownThen map[int]offsetOf
	thenLive             bool
}

// carries says whether a branch to fr takes a value along.
func (fr *frame) carries() bool { return fr.op != opLoop && fr.result != noType }

// slowAccess is the out-of-line part of an access of fewer than 8 bytes
// whose quick bounds test failed: the exact test, near the memory's
// end.
type slowAccess struct {
	at     *label
	back   *label
	addr   reg
	offset uint64
	size   uint64
	enc    uint32
	t      reg
}

type compiler struct {
	f     *Func
	code  []uint32
	home  []reg // per local: its register, or noReg
	homed []int // the locals with a register
	stack []operand
	free  [32]bool // per register: a free temporary
	ctrl  []frame
	pos   int
	dead  bool
	slow  []slowAccess
	traps [numStatus]*label
	// Per loop: its start, and where it suspends.
	loopStart []*label
	suspend   []*label

	// Parameter bases. A parameter the function never writes and uses
	// as the address of several accesses gets a register, base[p],
	// holding the memory's base plus the parameter: the entry tests
	// once that the parameter plus reach[p] (the farthest any of those
	// accesses goes, at most window) is in bounds, and those accesses
	// are then one instruction each. When the test fails the code
	// returns statusRecheck before it has done anything.
	window uint64
	base   [NumParams]reg
	reach  [NumParams]uint64
	// known holds, per local, what is known of its value as an
	// offset of a parameter base (see offsetOf). It holds for the
	// current point of the code: writes of a local and joins of
	// control flow forget it.
	known   map[int]offsetOf
	tests   []baseTest
	recheck *label
}

// baseTest is the code that tests a parameter base and sets its
// register; its constant is filled in once the reach is known.
type baseTest struct {
	at int
	p  int
}

// Compile compiles a parsed function for a memory of at least memSize
// bytes.
func Compile(f *Func, memSize uint64) (*Program, error) {
	return compile(f, min(memSize, maxWindow))
}

// errCompilerFailure is a broken invariant of the compiler, which
// refuses the module it was compiling.
var errCompilerFailure = errors.New("compiler failure")

// compile compiles f; window is how far accesses through a parameter
// base may reach (0: no parameter bases).
func compile(f *Func, window uint64) (p *Program, err error) {
	defer func() {
		// The compiler panics on a broken invariant of its own; the
		// module is then refused rather than the process ending.
		if r := recover(); r != nil {
			p, err = nil, fmt.Errorf("%w: %w: %v", ErrRefused, errCompilerFailure, r)
		}
	}()
	c := &compiler{f: f, window: window, recheck: newLabel()}
	c.assignRegisters()
	for i := range c.traps {
		c.traps[i] = newLabel()
	}
	c.prologue()
	c.body()
	p = &Program{}
	c.epilogues(p)
	if len(c.code) > maxCodeWords {
		return nil, fmt.Errorf("%w: %d instructions of code", ErrRefused, len(c.code))
	}
	p.Code = c.code
	for _, r := range c.reach {
		p.MinMemory = max(p.MinMemory, r)
	}
	if len(c.tests) > 0 {
		if f.source == nil {
			panic("parameter bases in a function without its module")
		}
		p.source = f.source
	}
	return p, nil
}

// baseUses counts, per parameter, the accesses whose address is that
// parameter as is: a load right after its local.get, or a store whose
// value is one local.get or constant after it.
func baseUses(code []Inst) (uses [NumParams]int, written [NumParams]bool) {
	isParamGet := func(in Inst) bool { return in.Op == opLocalGet && in.Imm < NumParams }
	for i, in := range code {
		switch in.Op {
		case opLocalSet, opLocalTee:
			if in.Imm < NumParams {
				written[in.Imm] = true
			}
		}
		if _, load, _, ok := memAccess(in.Op); ok {
			switch {
			case load && i >= 1 && isParamGet(code[i-1]):
				uses[code[i-1].Imm]++
			case !load && i >= 2 && isParamGet(code[i-2]):
				if v := code[i-1].Op; v == opLocalGet || v == opI32Const || v == opI64Const {
					uses[code[i-2].Imm]++
				}
			}
		}
	}
	return uses, written
}

// assignRegisters picks the parameter bases and gives the most used
// locals (weighted by loop nesting) a register each.
func (c *compiler) assignRegisters() {
	n := len(c.f.Locals)
	weight := make([]int, n)
	avail := pool
	uses, written := baseUses(c.f.Code)
	for p := range NumParams {
		c.base[p] = noReg
		if c.window >= 8 && !written[p] && uses[p] >= minBaseAccesses {
			c.base[p] = avail[len(avail)-1]
			avail = avail[:len(avail)-1]
			// Its accesses need no register of the parameter's own.
			weight[p] -= uses[p]
		}
	}
	var open []bool // per open block: whether it is a loop
	loopDepth := 0
	for _, in := range c.f.Code {
		switch in.Op {
		case opBlock, opIf:
			open = append(open, false)
		case opLoop:
			open = append(open, true)
			loopDepth++
		case opEnd:
			if len(open) > 0 {
				if open[len(open)-1] {
					loopDepth--
				}
				open = open[:len(open)-1]
			}
		case opLocalGet, opLocalSet, opLocalTee:
			weight[in.Imm] += 1 << (3 * min(loopDepth, 3))
		}
	}
	order := make([]int, 0, n)
	for i := range n {
		if weight[i] > 1 {
			order = append(order, i)
		}
	}
	sort.SliceStable(order, func(a, b int) bool { return weight[order[a]] > weight[order[b]] })
	c.home = make([]reg, n)
	for i := range c.home {
		c.home[i] = noReg
	}
	nregs := max(0, min(len(avail)-minTemps, len(order)))
	for i, l := range order[:nregs] {
		c.home[l] = avail[i]
		c.homed = append(c.homed, l)
	}
	for _, r := range avail[nregs:] {
		c.free[r] = true
	}
}

// zeroedLocals lists the locals (other than the parameters) that may be
// read before the function sets them. A local set at the top level of
// the body (outside every block) is set for everything after it: no
// branch reaches a later instruction without passing it.
func (c *compiler) zeroedLocals() []int {
	n := len(c.f.Locals)
	set := make([]bool, n)
	need := make([]bool, n)
	depth := 0
	for _, in := range c.f.Code {
		switch in.Op {
		case opBlock, opLoop, opIf:
			depth++
		case opEnd:
			depth--
		case opLocalGet:
			if !set[in.Imm] {
				need[in.Imm] = true
			}
		case opLocalSet, opLocalTee:
			if depth == 0 {
				set[in.Imm] = true
			}
		}
	}
	var out []int
	for i := NumParams; i < n; i++ {
		if need[i] {
			out = append(out, i)
		}
	}
	return out
}

func (c *compiler) emit(x uint32) {
	c.code = append(c.code, x)
	if len(c.code) > maxCodeWords+1024 {
		panic("code too large")
	}
}

// branch emits the branch instruction x to l.
func (c *compiler) branch(x uint32, l *label, kind fixupKind) {
	at := len(c.code)
	c.emit(x)
	if l.pos >= 0 {
		c.patch(at, kind, l.pos)
		return
	}
	l.fixups = append(l.fixups, fixup{at: at, kind: kind})
}

func (c *compiler) patch(at int, kind fixupKind, target int) {
	off := int32(target - at)
	switch kind {
	case fixB:
		c.code[at] |= uint32(off) & 0x3ffffff
	case fixImm19:
		c.code[at] |= (uint32(off) & 0x7ffff) << 5
	case fixADR:
		b := uint32(off * 4)
		c.code[at] |= (b&3)<<29 | (b>>2&0x7ffff)<<5
	}
}

func (c *compiler) bind(l *label) {
	if l.pos >= 0 {
		panic("label bound twice")
	}
	l.pos = len(c.code)
	for _, f := range l.fixups {
		c.patch(f.at, f.kind, l.pos)
	}
	l.fixups = nil
}

func (c *compiler) b(l *label)              { c.branch(encB, l, fixB) }
func (c *compiler) bcond(cc cond, l *label) { c.branch(bcond(cc), l, fixImm19) }

// branchIf branches to l when cd holds.
func (c *compiler) branchIf(cd condition, l *label) {
	switch {
	case cd.flags:
		c.bcond(cd.cc, l)
	case cd.zero:
		c.branch(cbz(cd.is64, cd.r), l, fixImm19)
	default:
		c.branch(cbnz(cd.is64, cd.r), l, fixImm19)
	}
}

// movImm loads the constant v into d.
func (c *compiler) movImm(d reg, v uint64, is64 bool) {
	halves := 4
	if !is64 {
		v &= 0xffffffff
		halves = 2
	}
	zeros, ones := 0, 0
	for i := range halves {
		switch (v >> (16 * i)) & 0xffff {
		case 0:
			zeros++
		case 0xffff:
			ones++
		}
	}
	if zeros < halves-1 && ones < halves-1 {
		if f, ok := logicalImm(v, is64); ok {
			c.emit(rri(encORRi, is64, d, xzr, f))
			return
		}
	}
	// movz starts from zeros, movn from ones; movk fills in the other
	// halves.
	enc, skip := uint32(encMOVZ), uint32(0)
	if ones > zeros {
		enc, skip = encMOVN, 0xffff
	}
	first := true
	for i := range halves {
		h := uint32(v>>(16*i)) & 0xffff
		if h == skip && !(first && i == halves-1) {
			continue
		}
		switch {
		case !first:
			c.emit(movw(encMOVK, is64, d, h, uint32(i)))
		case enc == encMOVN:
			c.emit(movw(encMOVN, is64, d, ^h&0xffff, uint32(i)))
		default:
			c.emit(movw(encMOVZ, is64, d, h, uint32(i)))
		}
		first = false
	}
}

// Temporaries.

func (c *compiler) alloc() reg {
	for _, r := range pool {
		if c.free[r] {
			c.free[r] = false
			return r
		}
	}
	// Spill the deepest operand held in a register to its slot.
	for i := range c.stack {
		if c.stack[i].kind == kReg {
			r := reg(c.stack[i].n)
			c.emit(ldstSlot(encSTRXu, r, regFrame, c.slotOf(i)))
			c.stack[i] = operand{kind: kSlot, typ: c.stack[i].typ}
			return r
		}
	}
	panic("no register left")
}

func (c *compiler) release(r reg) {
	if c.free[r] {
		panic(fmt.Sprintf("register %d released twice", r))
	}
	c.free[r] = true
}

// slotOf is the frame slot of operand stack position i.
func (c *compiler) slotOf(i int) int { return len(c.f.Locals) + i }

func (c *compiler) push(o operand) {
	c.stack = append(c.stack, o)
}

// pop removes the top operand; its register, if any, is the caller's
// to give back.
func (c *compiler) pop() (operand, int) {
	pos := len(c.stack) - 1
	o := c.stack[pos]
	c.stack = c.stack[:pos]
	return o, pos
}

// value is an operand made available in a register for reading.
type value struct {
	r     reg
	owned bool
}

func (c *compiler) done(v value) {
	if v.owned {
		c.release(v.r)
	}
}

// read makes operand o, at stack position pos, available in a register.
// With zeroOK a constant 0 reads as the zero register, a source the
// register forms take but not the immediate forms (where register 31 is
// sp). A kReg operand's register becomes the value's own.
func (c *compiler) read(o operand, pos int, zeroOK bool) value {
	switch o.kind {
	case kConst:
		if o.val == 0 && zeroOK {
			return value{r: xzr}
		}
		r := c.alloc()
		c.movImm(r, o.val, o.typ == I64)
		return value{r: r, owned: true}
	case kLocal:
		if h := c.home[o.n]; h != noReg {
			return value{r: h}
		}
		r := c.alloc()
		c.emit(ldstSlot(encLDRXu, r, regFrame, o.n))
		return value{r: r, owned: true}
	case kReg:
		return value{r: reg(o.n), owned: true}
	case kSlot:
		r := c.alloc()
		c.emit(ldstSlot(encLDRXu, r, regFrame, c.slotOf(pos)))
		return value{r: r, owned: true}
	case kCond:
		r := c.alloc()
		c.materializeCond(r, o.c)
		return value{r: r, owned: true}
	}
	panic("bad operand")
}

// peek reads the operand at position pos without taking it off the
// stack: a register it already has stays the stack's.
func (c *compiler) peek(pos int) value {
	o := c.stack[pos]
	v := c.read(o, pos, true)
	if o.kind == kReg {
		v.owned = false
	}
	return v
}

// popValue pops the top operand into a register.
func (c *compiler) popValue(zeroOK bool) value {
	o, pos := c.pop()
	return c.read(o, pos, zeroOK)
}

// materializeCond writes 1 into d when cd holds, else 0.
func (c *compiler) materializeCond(d reg, cd condition) {
	if !cd.flags {
		c.emit(rri(encSUBSi, cd.is64, xzr, cd.r, 0))
		if cd.owned {
			c.release(cd.r)
		}
		if cd.zero {
			cd = condition{flags: true, cc: condEQ}
		} else {
			cd = condition{flags: true, cc: condNE}
		}
	}
	c.emit(cset(d, cd.cc))
}

// detach rewrites every operand that reads local l into one that holds
// its value, before l is written.
func (c *compiler) detach(l int) {
	for i := range c.stack {
		o := &c.stack[i]
		if o.kind != kLocal || o.n != l {
			continue
		}
		r := c.alloc()
		if h := c.home[l]; h != noReg {
			c.emit(movr(true, r, h))
		} else {
			c.emit(ldstSlot(encLDRXu, r, regFrame, l))
		}
		*o = operand{kind: kReg, typ: o.typ, n: int(r), from: c.known[l]}
	}
}

// offsetOf is what is known of operand o as an offset of a parameter
// base.
func (c *compiler) offsetOf(o operand) offsetOf {
	switch o.kind {
	case kReg:
		return o.from
	case kLocal:
		return c.known[o.n]
	}
	return offsetOf{}
}

// remember records what local l now holds; a write of l forgets what
// was known of it before.
func (c *compiler) remember(l int, k offsetOf) {
	if !k.ok {
		delete(c.known, l)
		return
	}
	if c.known == nil {
		c.known = map[int]offsetOf{}
	}
	c.known[l] = k
}

// knownCopy copies the offset knowledge, for a branch of an if.
func (c *compiler) knownCopy() map[int]offsetOf {
	m := make(map[int]offsetOf, len(c.known))
	for l, k := range c.known {
		m[l] = k
	}
	return m
}

// knownJoin is the knowledge that holds where the reachable paths
// with knowledge sets meet: what all of them know alike.
func knownJoin(sets ...map[int]offsetOf) map[int]offsetOf {
	if len(sets) == 0 {
		return nil
	}
	out := map[int]offsetOf{}
	for l, k := range sets[0] {
		same := true
		for _, s := range sets[1:] {
			if s[l] != k {
				same = false
				break
			}
		}
		if same {
			out[l] = k
		}
	}
	return out
}

// flush puts every operand but the constants into its frame slot: the
// canonical form of the operand stack at the start of a block, which
// every path through the block keeps for the operands below its base.
func (c *compiler) flush() {
	for i := range c.stack {
		o := &c.stack[i]
		switch o.kind {
		case kConst, kSlot:
			continue
		case kReg:
			c.emit(ldstSlot(encSTRXu, reg(o.n), regFrame, c.slotOf(i)))
			c.release(reg(o.n))
		case kLocal:
			r := c.home[o.n]
			if r == noReg {
				r = regS2
				c.emit(ldstSlot(encLDRXu, r, regFrame, o.n))
			}
			c.emit(ldstSlot(encSTRXu, r, regFrame, c.slotOf(i)))
		case kCond:
			panic("test left on the stack")
		}
		*o = operand{kind: kSlot, typ: o.typ}
	}
}

// storeTop writes the top operand into frame slot slot, leaving it on
// the stack.
func (c *compiler) storeTop(slot int) {
	pos := len(c.stack) - 1
	if c.stack[pos].kind == kSlot && c.slotOf(pos) == slot {
		return
	}
	v := c.peek(pos)
	c.emit(ldstSlot(encSTRXu, v.r, regFrame, slot))
	c.done(v)
}

// next is the instruction after the current one, or nil.
func (c *compiler) next() *Inst {
	if c.pos+1 < len(c.f.Code) {
		return &c.f.Code[c.pos+1]
	}
	return nil
}

// dest is the register an instruction producing a value of type t
// writes: the home of the local the next instruction sets (which is
// then consumed), or a new temporary pushed on the stack. The operands
// the instruction reads must still be held, so that neither choice can
// take their registers.
func (c *compiler) dest(t ValType) reg {
	if n := c.next(); n != nil && (n.Op == opLocalSet || n.Op == opLocalTee) {
		l := int(n.Imm)
		if h := c.home[l]; h != noReg && c.f.Locals[l] == t {
			c.detach(l)
			c.remember(l, offsetOf{})
			c.pos++
			if n.Op == opLocalTee {
				c.push(operand{kind: kLocal, typ: t, n: l})
			}
			return h
		}
	}
	r := c.alloc()
	c.push(operand{kind: kReg, typ: t, n: int(r)})
	return r
}

// setLocal writes operand o, popped from position pos, into local l.
func (c *compiler) setLocal(l int, o operand, pos int) {
	if o.kind == kLocal && o.n == l {
		return
	}
	c.detach(l)
	c.remember(l, c.offsetOf(o))
	h := c.home[l]
	if h == noReg {
		v := c.read(o, pos, true)
		c.emit(ldstSlot(encSTRXu, v.r, regFrame, l))
		c.done(v)
		return
	}
	switch o.kind {
	case kConst:
		c.movImm(h, o.val, c.f.Locals[l] == I64)
	case kLocal:
		if r := c.home[o.n]; r != noReg {
			c.emit(movr(true, h, r))
		} else {
			c.emit(ldstSlot(encLDRXu, h, regFrame, o.n))
		}
	case kReg:
		c.emit(movr(true, h, reg(o.n)))
		c.release(reg(o.n))
	case kSlot:
		c.emit(ldstSlot(encLDRXu, h, regFrame, c.slotOf(pos)))
	case kCond:
		c.materializeCond(h, o.c)
	}
}

// baseTest emits the test of parameter base p and sets its register:
// the parameter (from its frame slot) plus the reach, less 8, must
// neither wrap nor pass the memory's size less 8; when it does the code
// goes to fail, and on a mispredicted path past that branch the base
// is the memory's own. The reach is filled in by epilogues.
func (c *compiler) baseTest(p int, fail *label) {
	c.tests = append(c.tests, baseTest{at: len(c.code), p: p})
	c.emit(ldstSlot(encLDRXu, regS1, regFrame, p))
	c.emit(movw(encMOVZ, true, regS0, 0, 0))
	c.emit(movw(encMOVK, true, regS0, 0, 1))
	c.emit(rrr(encADDS, true, regS0, regS1, regS0))
	c.emit(ccmp(true, regS0, regLimit, 0b0010, condLO))
	c.bcond(condHI, fail)
	c.emit(csel(true, regS0, regS1, xzr, condLS))
	c.emit(rrr(encADD, true, c.base[p], regMem, regS0))
}

// prologue is the function's entry: the tests of the parameter bases,
// the parameters into their registers, and the locals that need it
// zeroed.
func (c *compiler) prologue() {
	for p := range NumParams {
		if c.base[p] != noReg {
			c.baseTest(p, c.recheck)
		}
	}
	for l := range NumParams {
		if h := c.home[l]; h != noReg {
			c.emit(ldstSlot(encLDRXu, h, regFrame, l))
		}
	}
	for _, l := range c.zeroedLocals() {
		if h := c.home[l]; h != noReg {
			c.emit(movr(true, h, xzr))
		} else {
			c.emit(ldstSlot(encSTRXu, xzr, regFrame, l))
		}
	}
}

// ret leaves the function with the top operand as its result, leaving
// it on the stack.
func (c *compiler) ret() {
	pos := len(c.stack) - 1
	o := c.stack[pos]
	if o.kind == kConst {
		c.movImm(0, o.val, true)
	} else {
		v := c.peek(pos)
		if v.r != 0 {
			c.emit(movr(true, 0, v.r))
		}
		c.done(v)
	}
	c.emit(movr(true, 1, xzr))
	c.emit(encRET)
}

// body compiles the function's instructions.
func (c *compiler) body() {
	c.ctrl = append(c.ctrl, frame{op: opEnd, result: I64})
	code := c.f.Code
	for c.pos = 0; c.pos < len(code); c.pos++ {
		in := code[c.pos]
		if c.dead {
			switch in.Op {
			case opBlock, opLoop, opIf:
				// Unreachable: skip it whole.
				c.pos = int(in.End)
				continue
			case opElse, opEnd:
			default:
				continue
			}
		}
		c.instruction(in)
	}
}

func (c *compiler) instruction(in Inst) {
	switch in.Op {
	case opUnreachable:
		c.b(c.traps[statusTrapUnreachable])
		c.leave()
	case opNop:
	case opBlock:
		c.flush()
		c.ctrl = append(c.ctrl, frame{op: opBlock, result: ValType(in.Imm), base: len(c.stack), target: newLabel()})
	case opLoop:
		c.flush()
		fr := frame{op: opLoop, result: ValType(in.Imm), base: len(c.stack), target: newLabel(), loop: len(c.loopStart)}
		c.bind(fr.target)
		c.loopStart = append(c.loopStart, fr.target)
		c.suspend = append(c.suspend, newLabel())
		c.ctrl = append(c.ctrl, fr)
		// The back edges join here with whatever they know.
		c.known = nil
	case opIf:
		cd := c.popCondition()
		c.flush()
		fr := frame{op: opIf, result: ValType(in.Imm), base: len(c.stack), target: newLabel(), orElse: newLabel()}
		c.branchIf(cd.inverted(), fr.orElse)
		c.doneCondition(cd)
		fr.knownAtIf = c.knownCopy()
		c.ctrl = append(c.ctrl, fr)
	case opElse:
		fr := &c.ctrl[len(c.ctrl)-1]
		if !c.dead {
			c.blockResult(fr)
			fr.elseJump = true
			fr.knownThen, fr.thenLive = c.known, true
			c.b(fr.target)
		}
		c.bind(fr.orElse)
		fr.orElse = nil
		fr.op = opElse
		c.stack = c.stack[:fr.base]
		c.dead = false
		c.known = fr.knownAtIf
		fr.knownAtIf = nil
	case opEnd:
		c.end()
	case opBr:
		c.br(int(in.Imm))
		c.leave()
	case opBrIf:
		cd := c.popCondition()
		c.brIf(int(in.Imm), cd)
	case opBrTable:
		c.brTable(in.Table)
		c.leave()
	case opReturn:
		c.ret()
		c.leave()
	case opDrop:
		o, _ := c.pop()
		c.discard(o)
	case opSelect:
		c.selectOp()
	case opLocalGet:
		c.push(operand{kind: kLocal, typ: c.f.Locals[in.Imm], n: int(in.Imm)})
	case opLocalSet:
		o, pos := c.pop()
		c.setLocal(int(in.Imm), o, pos)
	case opLocalTee:
		o, pos := c.pop()
		c.setLocal(int(in.Imm), o, pos)
		c.push(operand{kind: kLocal, typ: c.f.Locals[in.Imm], n: int(in.Imm)})
	case opI32Const:
		c.push(operand{kind: kConst, typ: I32, val: in.Imm})
	case opI64Const:
		c.push(operand{kind: kConst, typ: I64, val: in.Imm})
	default:
		if _, _, _, ok := memAccess(in.Op); ok {
			c.memory(in)
			return
		}
		c.numeric(in.Op)
	}
}

// discard gives back what a dropped operand holds.
func (c *compiler) discard(o operand) {
	switch o.kind {
	case kReg:
		c.release(reg(o.n))
	case kCond:
		c.doneCondition(o.c)
	}
}

// leave ends the reachable code after an unconditional branch: the
// operands of the current block are dead, and their registers free.
func (c *compiler) leave() {
	base := c.ctrl[len(c.ctrl)-1].base
	for i := base; i < len(c.stack); i++ {
		c.discard(c.stack[i])
		c.stack[i] = operand{kind: kSlot, typ: c.stack[i].typ}
	}
	c.dead = true
}

// blockResult moves a block's result, the top operand, into the frame
// slot of the block's base, and pops it.
func (c *compiler) blockResult(fr *frame) {
	if fr.result == noType {
		return
	}
	c.storeTop(c.slotOf(fr.base))
	o, _ := c.pop()
	c.discard(o)
}

func (c *compiler) end() {
	fr := c.ctrl[len(c.ctrl)-1]
	c.ctrl = c.ctrl[:len(c.ctrl)-1]
	// placeholder leaves the block's result as a slot after dead code.
	placeholder := func() {
		c.stack = c.stack[:fr.base]
		if fr.result != noType {
			c.push(operand{kind: kSlot, typ: fr.result})
		}
	}
	switch {
	case fr.op == opEnd:
		// The function's end.
		if !c.dead {
			c.ret()
			o, _ := c.pop()
			c.discard(o)
		}
		c.dead = true
		return
	case fr.op == opLoop:
		// Only the fallthrough reaches a loop's end: its result stays
		// where it is.
		if c.dead {
			placeholder()
		}
		return
	case fr.op == opBlock && !fr.branched:
		// Nothing branches here: the fallthrough's operands stay as
		// they are.
		c.bind(fr.target)
		if c.dead {
			placeholder()
		}
		return
	}
	live := !c.dead || fr.branched || fr.elseJump || fr.orElse != nil
	// After the end holds what every path that reaches it knows; the
	// paths of branches are not followed, so after one nothing is
	// known.
	var paths []map[int]offsetOf
	if !c.dead {
		c.blockResult(&fr)
		paths = append(paths, c.known)
	}
	if fr.thenLive {
		paths = append(paths, fr.knownThen)
	}
	if fr.orElse != nil {
		// An if without else: its false edge.
		c.bind(fr.orElse)
		paths = append(paths, fr.knownAtIf)
	}
	c.known = nil
	if !fr.branched {
		c.known = knownJoin(paths...)
	}
	c.bind(fr.target)
	placeholder()
	c.dead = !live
}

// popCondition pops the i32 operand an if, br_if or select tests.
func (c *compiler) popCondition() condition {
	o, pos := c.pop()
	if o.kind == kCond {
		return o.c
	}
	v := c.read(o, pos, false)
	return condition{r: v.r, owned: v.owned}
}

func (c *compiler) doneCondition(cd condition) {
	if !cd.flags && cd.owned {
		c.release(cd.r)
	}
}

// backEdge charges the budget for one more pass of the loop of fr and
// branches to its start, or to its suspend point once the budget is
// spent. The charge is the length of the loop's code up to here: no
// pass runs more of it without passing another back edge.
func (c *compiler) backEdge(fr *frame) {
	cost := uint64(len(c.code)-fr.target.pos) + 8
	f, ok := addImm(cost)
	if !ok {
		f, _ = addImm(min((cost+0xfff)>>12, 0xfff) << 12)
	}
	c.emit(rri(encSUBSi, true, regBudget, regBudget, f))
	c.bcond(condGT, fr.target)
	c.b(c.suspend[fr.loop])
}

// branchTo emits the work and the branch of a branch to frame fr, the
// value it carries on top of the stack (left there).
func (c *compiler) branchTo(fr *frame) {
	switch fr.op {
	case opEnd:
		c.ret()
	case opLoop:
		c.backEdge(fr)
	default:
		if fr.carries() {
			c.storeTop(c.slotOf(fr.base))
		}
		fr.branched = true
		c.b(fr.target)
	}
}

// br compiles an unconditional branch of depth d.
func (c *compiler) br(d int) {
	c.branchTo(&c.ctrl[len(c.ctrl)-1-d])
}

func (c *compiler) brIf(d int, cd condition) {
	fr := &c.ctrl[len(c.ctrl)-1-d]
	if fr.op != opEnd && fr.op != opLoop && !fr.carries() {
		fr.branched = true
		c.branchIf(cd, fr.target)
		c.doneCondition(cd)
		return
	}
	skip := newLabel()
	c.branchIf(cd.inverted(), skip)
	c.doneCondition(cd)
	c.branchTo(fr)
	c.bind(skip)
}

// brTable compiles br_table: a bounds-tested, masked jump into a table
// of branches.
func (c *compiler) brTable(depths []uint32) {
	idx := c.popValue(false)
	n := len(depths) - 1
	// Where each depth's branch goes: straight to the target when it
	// has nothing to do on the way.
	stubs := map[uint32]*label{}
	var order []uint32
	labelOf := func(d uint32) *label {
		if l, ok := stubs[d]; ok {
			return l
		}
		fr := &c.ctrl[len(c.ctrl)-1-int(d)]
		var l *label
		if fr.op != opEnd && fr.op != opLoop && !fr.carries() {
			fr.branched = true
			l = fr.target
		} else {
			l = newLabel()
			order = append(order, d)
		}
		stubs[d] = l
		return l
	}
	def := labelOf(depths[n])
	if n > 0 {
		if f, ok := addImm(uint64(n)); ok {
			c.emit(rri(encSUBSi, false, xzr, idx.r, f))
		} else {
			c.movImm(regS0, uint64(n), false)
			c.emit(rrr(encSUBS, false, xzr, idx.r, regS0))
		}
		c.bcond(condHS, def)
		// Speculation past the test sees index 0.
		c.emit(csel(false, regS0, idx.r, xzr, condLO))
		table := newLabel()
		c.branch(encADR|uint32(regS1), table, fixADR)
		c.emit(rrr(encADD, true, regS1, regS1, regS0) | 2<<10) // add x17, x17, x16, lsl #2
		c.emit(br(regS1))
		c.bind(table)
		for _, d := range depths[:n] {
			c.b(labelOf(d))
		}
	} else {
		c.b(def)
	}
	c.done(idx)
	for _, d := range order {
		c.bind(stubs[d])
		c.branchTo(&c.ctrl[len(c.ctrl)-1-int(d)])
	}
}

func (c *compiler) selectOp() {
	cd := c.popCondition()
	o2, pos2 := c.pop()
	o1, pos1 := c.pop()
	v1 := c.read(o1, pos1, true)
	v2 := c.read(o2, pos2, true)
	if !cd.flags {
		c.emit(rri(encSUBSi, cd.is64, xzr, cd.r, 0))
		c.doneCondition(cd)
		if cd.zero {
			cd = condition{flags: true, cc: condEQ}
		} else {
			cd = condition{flags: true, cc: condNE}
		}
	}
	d := c.dest(o1.typ)
	c.emit(csel(o1.typ == I64, d, v1.r, v2.r, cd.cc))
	c.done(v1)
	c.done(v2)
}

// memory compiles a load or store: the bounds test, the speculation
// mask and the access.
//
// The quick test is that the address plus the offset neither wraps nor
// exceeds the memory's size minus 8. An 8-byte access failing it is out
// of bounds; a smaller one goes to an exact test out of line. Either
// way, the address the access uses is forced to 0 when the test fails,
// so that a mispredicted branch past the test only ever reads the
// memory's first bytes.
func (c *compiler) memory(in Inst) {
	size, load, t, _ := memAccess(in.Op)
	var val value
	if !load {
		val = c.popValue(true)
	}
	off := in.Imm
	if a := c.stack[len(c.stack)-1]; a.kind == kLocal && a.n < NumParams && c.base[a.n] != noReg &&
		size <= c.window && off <= c.window-size {
		// Through a parameter base, tested on entry.
		c.pop()
		c.reach[a.n] = max(c.reach[a.n], off+size)
		var t0 reg
		if load {
			t0 = c.dest(t)
		} else {
			t0 = val.r
		}
		enc := accessEnc(in.Op)
		if off%size == 0 && off/size < 1<<12 {
			// The unsigned, scaled immediate form.
			c.emit(enc&^0x00206800 | 0x01000000 | uint32(off/size)<<10 | uint32(c.base[a.n])<<5 | uint32(t0))
		} else {
			c.movImm(regS1, off, true)
			c.emit(ldstr(enc, t0, c.base[a.n], regS1))
		}
		if !load {
			c.done(val)
		}
		return
	}
	if k := c.offsetOf(c.stack[len(c.stack)-1]); k.ok && size <= c.window && off <= c.window-size && k.mask <= c.window-size-off {
		// An offset of a parameter base: the base's register plus the
		// index, masked again, so that the access stays within the
		// base's tested reach.
		o, pos := c.pop()
		addr := c.read(o, pos, true)
		var t0 reg
		if load {
			t0 = c.dest(t)
		} else {
			t0 = val.r
		}
		p := c.home[k.p]
		if p == noReg {
			p = regS1
			c.emit(ldstSlot(encLDRXu, p, regFrame, k.p))
		}
		mask, _ := logicalImm(k.mask, true)
		c.emit(rrr(encSUB, true, regS0, addr.r, p))
		c.emit(rri(encANDi, true, regS0, regS0, mask))
		c.emit(rrr(encADD, true, regS0, regS0, c.base[k.p]))
		c.reach[k.p] = max(c.reach[k.p], k.mask+off+size)
		enc := accessEnc(in.Op)
		if off%size == 0 && off/size < 1<<12 {
			c.emit(enc&^0x00206800 | 0x01000000 | uint32(off/size)<<10 | uint32(regS0)<<5 | uint32(t0))
		} else {
			c.movImm(regS1, off, true)
			c.emit(ldstr(enc, t0, regS0, regS1))
		}
		c.done(addr)
		if !load {
			c.done(val)
		}
		return
	}
	if a := c.stack[len(c.stack)-1]; a.kind == kConst {
		// A constant address: fold the offset, or trap for good when
		// the sum wraps.
		ea := a.val + off
		if ea < a.val {
			c.done(val)
			c.b(c.traps[statusTrapOutOfBounds])
			c.leave()
			return
		}
		c.stack[len(c.stack)-1].val = ea
		off = 0
	}
	addr := c.popValue(false)
	var t0 reg
	if load {
		t0 = c.dest(t)
	} else {
		t0 = val.r
	}
	slow := c.traps[statusTrapOutOfBounds]
	if size < 8 {
		slow = newLabel()
	}
	if off == 0 {
		c.emit(rrr(encSUBS, true, xzr, addr.r, regLimit))
		c.bcond(condHI, slow)
		c.emit(csel(true, regS0, addr.r, xzr, condLS))
	} else {
		if f, ok := addImm(off); ok {
			c.emit(rri(encADDSi, true, regS0, addr.r, f))
		} else {
			c.movImm(regS1, off, true)
			c.emit(rrr(encADDS, true, regS0, addr.r, regS1))
		}
		// When the sum wrapped (carry set) the flags become those of
		// "higher".
		c.emit(ccmp(true, regS0, regLimit, 0b0010, condLO))
		c.bcond(condHI, slow)
		c.emit(csel(true, regS0, regS0, xzr, condLS))
	}
	enc := accessEnc(in.Op)
	c.emit(ldstr(enc, t0, regMem, regS0))
	if size < 8 {
		back := newLabel()
		c.bind(back)
		c.slow = append(c.slow, slowAccess{at: slow, back: back, addr: addr.r, offset: off, size: size, enc: enc, t: t0})
	}
	c.done(addr)
	if !load {
		c.done(val)
	}
}

// accessEnc is the register-offset load or store instruction of op.
func accessEnc(op byte) uint32 {
	switch op {
	case opI32Load, opI64Load32U:
		return encLDRWr
	case opI64Load:
		return encLDRXr
	case opI32Load8S:
		return encLDRSBWr
	case opI32Load8U, opI64Load8U:
		return encLDRBr
	case opI32Load16S:
		return encLDRSHWr
	case opI32Load16U, opI64Load16U:
		return encLDRHr
	case opI64Load8S:
		return encLDRSBXr
	case opI64Load16S:
		return encLDRSHXr
	case opI64Load32S:
		return encLDRSWr
	case opI32Store, opI64Store32:
		return encSTRWr
	case opI64Store:
		return encSTRXr
	case opI32Store8, opI64Store8:
		return encSTRBr
	case opI32Store16, opI64Store16:
		return encSTRHr
	}
	panic("not an access")
}

// epilogues emits the out-of-line code: slow accesses, traps, and the
// suspend and resume points of the loops.
func (c *compiler) epilogues(p *Program) {
	for _, s := range c.slow {
		c.bind(s.at)
		if s.offset == 0 {
			c.emit(movr(true, regS0, s.addr))
		} else {
			if f, ok := addImm(s.offset); ok {
				c.emit(rri(encADDSi, true, regS0, s.addr, f))
			} else {
				c.movImm(regS1, s.offset, true)
				c.emit(rrr(encADDS, true, regS0, s.addr, regS1))
			}
			c.bcond(condHS, c.traps[statusTrapOutOfBounds])
		}
		// x17 = the memory's size minus the access's.
		f, _ := addImm(8 - s.size)
		c.emit(rri(encADDi, true, regS1, regLimit, f))
		c.emit(rrr(encSUBS, true, xzr, regS0, regS1))
		c.bcond(condHI, c.traps[statusTrapOutOfBounds])
		c.emit(csel(true, regS0, regS0, xzr, condLS))
		c.emit(ldstr(s.enc, s.t, regMem, regS0))
		c.b(s.back)
	}
	for status, l := range c.traps {
		if uint64(status) < statusTrapOutOfBounds {
			continue
		}
		c.bind(l)
		c.movImm(1, uint64(status), true)
		c.emit(encRET)
	}
	c.bind(c.recheck)
	c.movImm(1, statusRecheck, true)
	c.emit(encRET)
	for i, l := range c.suspend {
		c.bind(l)
		for _, loc := range c.homed {
			c.emit(ldstSlot(encSTRXu, c.home[loc], regFrame, loc))
		}
		c.movImm(0, uint64(i), true)
		c.movImm(1, statusSuspended, true)
		c.emit(encRET)
	}
	for _, start := range c.loopStart {
		p.Resume = append(p.Resume, len(c.code))
		// The bases again: the parameters and the memory are those the
		// entry tested, so the tests pass.
		for q := range NumParams {
			if c.base[q] != noReg {
				c.baseTest(q, c.traps[statusTrapOutOfBounds])
			}
		}
		for _, loc := range c.homed {
			c.emit(ldstSlot(encLDRXu, c.home[loc], regFrame, loc))
		}
		c.b(start)
	}
	// The reach of each base into its tests: parameter + reach - 8 <=
	// size - 8. A base no access used is tested for 8 bytes.
	for _, t := range c.tests {
		k := uint32(max(c.reach[t.p], 8) - 8)
		c.code[t.at+1] |= (k & 0xffff) << 5
		c.code[t.at+2] |= (k >> 16) << 5
	}
}
