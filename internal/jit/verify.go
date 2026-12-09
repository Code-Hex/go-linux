package jit

import (
	"fmt"
	"math/bits"
)

// verify proves, on the machine code of a program, what compile.go's
// header promises, before Load makes the code executable. It does not
// trust the compiler: a fault there that breaks a promise refuses the
// module, where it would otherwise let the guest reach memory outside
// its own, jump out of the code, end the process with an undefined
// instruction, or run without end. It knows the instruction forms the
// compiler emits and the few code shapes that make an access safe, and
// refuses everything else:
//
//   - every instruction is one of the compiler's forms, with only the
//     field values every arm64 processor defines: no call, no system
//     instruction, no floating point or SIMD register;
//   - no instruction names x18, x27, x28, x29 or sp; none writes x19,
//     x20, x21 or x30; x22 is written only by a decrement of itself;
//   - every branch lands in the code and no instruction falls off its
//     end; the only indirect branch is br_table's, into the table of
//     branches right after it, with an index tested against the
//     table's size and forced to 0 past the test;
//   - every cycle of the control flow passes a decrement of x22 by at
//     least 1 that leaves the cycle unless x22 is still positive, so the
//     code returns within its budget (Call's budget times the code's
//     length, at most);
//   - every access of the guest's memory goes through an address that a
//     comparison with x20 bounds and that is forced to 0 when the
//     comparison fails (a csel, which a mispredicted branch past the
//     comparison does not get around), or through a parameter base (a register holding
//     the memory's base plus a parameter that a comparison bounded the
//     same way) at an offset within the reach that comparison proved,
//     plus at most an index masked within that reach; the base is set on
//     every path to the access. Every other access is a frame slot.
//     No branch lands between a bound's comparison and the access.
//   - no value the guest may see is a host address or a register the
//     code had not set: x19, x21, x30, the bases, br_table's target and
//     whatever Go left in the other registers are used only as
//     addresses, never stored, compared, computed with, or returned.
//
// Call refuses a memory smaller than Program.MinMemory, and each reach
// is proved to be within it, so even the forced address 0 of a
// mispredicted path stays in the memory.
func verify(p *Program) error {
	v := &verifier{p: p, code: p.Code}
	return v.run()
}

type verifier struct {
	p    *Program
	code []uint32
	ins  []inst
	// target marks the instructions control can reach other than by
	// falling through: branch targets, the entry, the resume points and
	// br_table's entries.
	target []bool
	// table is, per br, the number of entries of its table.
	table map[int]int
	// reach is, per parameter base register, how far past it accesses
	// are proved in bounds; baseWrite marks the instructions that set a
	// base.
	reach     map[reg]uint64
	baseWrite []bool
	// defined is, per instruction, the base registers set on every path
	// from an entry to it.
	defined []uint32
}

func (v *verifier) run() error {
	n := len(v.code)
	if n == 0 {
		return v.fail(-1, refuseBranch, "no code")
	}
	v.ins = make([]inst, n)
	for i, x := range v.code {
		in, err := decodeInst(x)
		if err != nil {
			return v.fail(i, refuseForm, "%v", err)
		}
		v.ins[i] = in
		if err := in.registersAllowed(); err != nil {
			return v.fail(i, refuseRegister, "%v", err)
		}
	}
	for _, step := range []func() error{
		v.controlFlow,
		v.tables,
		v.bases,
		v.writes,
		v.definedBases,
		v.accesses,
		v.hostValues,
		v.budget,
	} {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

func (v *verifier) fail(i int, why Refusal, format string, args ...any) error {
	return &CodeError{At: i, Why: why, Detail: fmt.Sprintf(format, args...)}
}

// Refusal is what verify found wrong with a program.
type Refusal uint8

const (
	// refuseForm: an instruction that is none of the compiler's forms.
	refuseForm Refusal = iota + 1
	// refuseRegister: an instruction names a register the code never
	// touches.
	refuseRegister
	// refuseWrite: a write of a register the code may not change, or
	// of the budget or a base other than the compiler's way.
	refuseWrite
	// refuseBranch: control that leaves the code or a br_table that is
	// not one.
	refuseBranch
	// refuseBase: a parameter base set without its test, or with a
	// reach beyond the program's least memory.
	refuseBase
	// refuseAccess: an access not proved in bounds.
	refuseAccess
	// refuseGuard: a branch lands between a bound's test and the access
	// it guards.
	refuseGuard
	// refuseLoop: a cycle that does not charge the budget.
	refuseLoop
	// refuseLeak: a host address, or a register the code had not set,
	// used as a value.
	refuseLeak
)

// CodeError is verify's refusal of a program; it is an ErrRefused.
type CodeError struct {
	// At is the instruction, or -1 for the program as a whole.
	At     int
	Why    Refusal
	Detail string
}

func (e *CodeError) Error() string {
	return fmt.Sprintf("%v: machine code at %d: %s", ErrRefused, e.At, e.Detail)
}

func (e *CodeError) Unwrap() error { return ErrRefused }

// controlFlow marks the targets and refuses a branch out of the code or
// a fall off its end.
func (v *verifier) controlFlow() error {
	n := len(v.ins)
	v.target = make([]bool, n)
	v.target[0] = true
	for _, r := range v.p.Resume {
		if r < 0 || r >= n {
			return v.fail(-1, refuseBranch, "resume point %d outside the code", r)
		}
		v.target[r] = true
	}
	for i, in := range v.ins {
		switch in.form {
		case fB, fBcond, fCbz, fAdr:
			t := i + in.target
			if t < 0 || t >= n {
				return v.fail(i, refuseBranch, "branch to %d, outside the code", t)
			}
			if in.form != fAdr {
				v.target[t] = true
			}
		}
		if in.fallsThrough() && i+1 >= n {
			return v.fail(i, refuseBranch, "the code falls off its end")
		}
	}
	return nil
}

// tables proves each br to be br_table's, and marks its entries.
//
//	cmp  wI, #n          (or: mov w16, #n; cmp wI, w16)
//	b.hs default
//	csel w16, wI, wzr, lo
//	adr  x17, table
//	add  x17, x17, x16, lsl #2
//	br   x17
//	table: n branches
func (v *verifier) tables() error {
	v.table = map[int]int{}
	for i, in := range v.ins {
		if in.form != fBr {
			continue
		}
		if in.rn != regS1 || i < 5 {
			return v.fail(i, refuseBranch, "an indirect branch that is not br_table's")
		}
		add, adr, sel, hs, cmp := v.ins[i-1], v.ins[i-2], v.ins[i-3], v.ins[i-4], v.ins[i-5]
		if !add.isAdd(true, regS1, regS1, regS0, 2) ||
			adr.form != fAdr || adr.rd != regS1 || i-2+adr.target != i+1 ||
			!sel.isCsel(false, sel.rn, xzr, condLO) || sel.rd != regS0 ||
			hs.form != fBcond || hs.cond != condHS {
			return v.fail(i, refuseBranch, "an indirect branch that is not br_table's")
		}
		idx := sel.rn
		var size uint64
		guarded := i - 4
		switch {
		case cmp.form == fAddSubImm && cmp.sub && cmp.setsFlags && !cmp.sf && cmp.rd == xzr && cmp.rn == idx:
			size = cmp.imm
		case cmp.isCompare(false, idx, regS0):
			k, start, ok := v.constant(i-5, regS0)
			if !ok {
				return v.fail(i, refuseBranch, "br_table's size is not a constant")
			}
			size = k & 0xffffffff
			guarded = start + 1
		default:
			return v.fail(i, refuseBranch, "br_table's index is not tested")
		}
		if size == 0 || size > uint64(len(v.ins)-i-1) {
			return v.fail(i, refuseBranch, "a table of %d entries", size)
		}
		if err := v.noTargets(guarded, i); err != nil {
			return err
		}
		for e := i + 1; e <= i+int(size); e++ {
			if v.ins[e].form != fB {
				return v.fail(e, refuseBranch, "an entry of br_table's table that is not a branch")
			}
			v.target[e] = true
		}
		v.table[i] = int(size)
	}
	return nil
}

// bases proves each write of a parameter base and gives its reach:
//
//	ldr  x17, [x21, #param]
//	mov  x16, #k             (movz, movk...)
//	adds x16, x17, x16
//	ccmp x16, x20, #0b0010, lo
//	b.hi recheck
//	csel x16, x17, xzr, ls
//	add  rb, x19, x16
//
// The ccmp's condition has to be lo: csel picks x17, not the sum, so
// the sum must not have wrapped. Past the branch, x17 + k neither
// wrapped nor passed the memory's size less 8, so accesses at rb +
// [0, k+8) are in bounds; on a mispredicted path rb is the memory's
// base, and k+8 is within Program.MinMemory.
func (v *verifier) bases() error {
	v.reach = map[reg]uint64{}
	v.baseWrite = make([]bool, len(v.ins))
	for w, in := range v.ins {
		if !in.isAdd(true, in.rd, regMem, regS0, 0) || in.rd == xzr {
			continue
		}
		rb := in.rd
		if w < 4 {
			return v.fail(w, refuseBase, "a base without its test")
		}
		sel, hi, cmp, sum := v.ins[w-1], v.ins[w-2], v.ins[w-3], v.ins[w-4]
		if !sel.isCsel(true, regS1, xzr, condLS) || sel.rd != regS0 ||
			hi.form != fBcond || hi.cond != condHI ||
			!cmp.isBoundCcmp(regS0) || cmp.cond != condLO ||
			!(sum.form == fAddSubReg && !sum.sub && sum.setsFlags && sum.sf && sum.shift == 0 && sum.amount == 0 &&
				sum.rd == regS0 && sum.rn == regS1 && sum.rm == regS0) {
			return v.fail(w, refuseBase, "a base without its test")
		}
		k, start, ok := v.constant(w-4, regS0)
		if !ok {
			return v.fail(w, refuseBase, "a base tested against no constant reach")
		}
		if err := v.noTargets(start+1, w); err != nil {
			return err
		}
		// Call refuses a memory of less than 8 bytes or MinMemory.
		if k > maxWindow || k+8 > max(v.p.MinMemory, 8) {
			return v.fail(w, refuseBase, "a base's reach %d beyond the program's least memory %d", k+8, max(v.p.MinMemory, 8))
		}
		switch rb {
		case regS0, regS1, regMem, regLimit, regFrame, regBudget, 30:
			return v.fail(w, refuseBase, "x%d as a base", rb)
		}
		if r, ok := v.reach[rb]; !ok || k+8 < r {
			v.reach[rb] = k + 8
		}
		v.baseWrite[w] = true
	}
	return nil
}

// writes refuses writes of the registers the code may not change, of
// the budget other than by a decrement, and of a base other than by
// its test.
func (v *verifier) writes() error {
	for i, in := range v.ins {
		w, ok := in.written()
		if !ok {
			continue
		}
		switch w {
		case regMem, regLimit, regFrame, 30:
			return v.fail(i, refuseWrite, "writes x%d", w)
		case regBudget:
			if !in.isBudgetDecrement() {
				return v.fail(i, refuseWrite, "writes the budget other than by a decrement")
			}
		default:
			if _, isBase := v.reach[w]; isBase && !v.baseWrite[i] {
				return v.fail(i, refuseWrite, "writes the base x%d other than by its test", w)
			}
		}
	}
	return nil
}

// definedBases finds, per instruction, the bases set on every path from
// an entry (the code's start, a resume point) to it.
func (v *verifier) definedBases() error {
	n := len(v.ins)
	v.defined = make([]uint32, n)
	entry := make([]bool, n)
	entry[0] = true
	for _, r := range v.p.Resume {
		entry[r] = true
	}
	for i := range v.defined {
		if !entry[i] {
			v.defined[i] = ^uint32(0)
		}
	}
	work := make([]int, 0, n)
	queued := make([]bool, n)
	for i := range n {
		work = append(work, i)
		queued[i] = true
	}
	for len(work) > 0 {
		i := work[len(work)-1]
		work = work[:len(work)-1]
		queued[i] = false
		out := v.defined[i]
		if v.baseWrite[i] {
			out |= 1 << v.ins[i].rd
		}
		for _, s := range v.successors(i) {
			if next := v.defined[s] & out; next != v.defined[s] {
				v.defined[s] = next
				if !queued[s] {
					work = append(work, s)
					queued[s] = true
				}
			}
		}
	}
	return nil
}

// accesses proves every load and store in bounds.
func (v *verifier) accesses() error {
	for i, in := range v.ins {
		if in.form != fLdStReg && in.form != fLdStImm {
			continue
		}
		var err error
		switch in.rn {
		case regFrame:
			if in.form != fLdStImm || in.size != 8 || in.imm+8 > FrameSlots*8 {
				err = v.fail(i, refuseAccess, "an access outside the frame")
			}
		case regMem:
			err = v.boundedAccess(i)
		case regS0:
			err = v.maskedAccess(i)
		default:
			if _, isBase := v.reach[in.rn]; isBase {
				err = v.baseAccess(i)
			} else {
				err = v.fail(i, refuseAccess, "an access through x%d", in.rn)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// boundedAccess proves an access [x19, x16] in bounds:
//
//	cmp  xS, x20                       (or: ccmp xS, x20, #0b0010, cc)
//	b.hi out
//	csel x16, xS, xzr, ls
//	ldr  t, [x19, x16]                 (8 bytes at most)
//
// or, for an access of size bytes near the memory's end:
//
//	add  x17, x20, #k
//	cmp  xS, x17
//	b.hi out
//	csel x16, xS, xzr, ls
//	ldr  t, [x19, x16]                 (8-k bytes at most)
//
// csel compares nothing itself: it picks xS only where the flags say
// xS <= the bound, whatever xS is, so the condition of the ccmp does
// not matter.
//
// The mask holds against a mispredicted branch, not against a
// processor that predicts the condition flags themselves, which Arm's
// architecture allows and a csdb after the csel would rule out. On the
// Apple M5 a csdb there made compiled code 4.5 to 12 times slower,
// slower than the interpreter; the code goes without it. (Load value
// prediction does not get around the mask: the comparison and the
// csel use the same, perhaps predicted, value.)
func (v *verifier) boundedAccess(i int) error {
	in := v.ins[i]
	if in.form != fLdStReg || in.rm != regS0 || i < 3 {
		return v.fail(i, refuseAccess, "an access of the memory without its bound")
	}
	sel, hi, cmp := v.ins[i-1], v.ins[i-2], v.ins[i-3]
	if !sel.isCsel(true, sel.rn, xzr, condLS) || sel.rd != regS0 || hi.form != fBcond || hi.cond != condHI {
		return v.fail(i, refuseAccess, "an access of the memory without its bound")
	}
	src := sel.rn
	limit := uint64(8)
	guarded := i - 2
	switch {
	case cmp.isCompare(true, src, regLimit), cmp.isBoundCcmp(src):
	case cmp.isCompare(true, src, regS1) && i >= 4:
		add := v.ins[i-4]
		if !(add.form == fAddSubImm && !add.sub && !add.setsFlags && add.sf && add.rd == regS1 && add.rn == regLimit && add.imm < 8) {
			return v.fail(i, refuseAccess, "an access of the memory without its bound")
		}
		limit = 8 - add.imm
		guarded = i - 3
	default:
		return v.fail(i, refuseAccess, "an access of the memory without its bound")
	}
	if in.size > limit {
		return v.fail(i, refuseAccess, "an access of %d bytes bounded for %d", in.size, limit)
	}
	return v.noTargets(guarded, i)
}

// baseAccess proves an access through a parameter base within its
// reach: [rb, #imm], or [rb, x17] with x17 a constant just loaded.
func (v *verifier) baseAccess(i int) error {
	in := v.ins[i]
	rb := in.rn
	off, start, err := v.offset(i)
	if err != nil {
		return err
	}
	if v.defined[i]&(1<<rb) == 0 {
		return v.fail(i, refuseAccess, "an access through the base x%d, not set on every path", rb)
	}
	if r := v.reach[rb]; off > r || in.size > r-off {
		return v.fail(i, refuseAccess, "an access at %d+%d through a base of reach %d", off, in.size, r)
	}
	if start < 0 {
		// The base alone: set on every path, and never written otherwise.
		return nil
	}
	return v.noTargets(start+1, i)
}

// maskedAccess proves an access through a parameter base plus a masked
// index within the base's reach:
//
//	and  x16, x16, #mask
//	add  x16, x16, rb
//	ldr  t, [x16, #imm]          (or: mov x17, #k; ldr t, [x16, x17])
func (v *verifier) maskedAccess(i int) error {
	in := v.ins[i]
	off, start, err := v.offset(i)
	if err != nil {
		return err
	}
	a := i - 1
	if start >= 0 {
		a = start - 1
	}
	if a < 1 {
		return v.fail(i, refuseAccess, "an access through an unmasked index")
	}
	add, and := v.ins[a], v.ins[a-1]
	rb := add.rm
	r, isBase := v.reach[rb]
	if !isBase || !add.isAdd(true, regS0, regS0, rb, 0) ||
		and.form != fLogicImm || !and.sf || and.opc != 0 || and.rd != regS0 || and.rn != regS0 {
		return v.fail(i, refuseAccess, "an access through an unmasked index")
	}
	if v.defined[a]&(1<<rb) == 0 {
		return v.fail(i, refuseAccess, "an index added to the base x%d, not set on every path", rb)
	}
	if and.imm > r || off > r-and.imm || in.size > r-and.imm-off {
		return v.fail(i, refuseAccess, "an access at %d+%d+%d through a base of reach %d", and.imm, off, in.size, r)
	}
	return v.noTargets(a, i)
}

// offset is the constant offset of an access through a base register:
// its immediate (start -1), or the constant the move-wide instructions
// from start load into x17 right before it.
func (v *verifier) offset(i int) (off uint64, start int, err error) {
	in := v.ins[i]
	if in.form == fLdStImm {
		return in.imm, -1, nil
	}
	if in.rm != regS1 {
		return 0, 0, v.fail(i, refuseAccess, "an access through a base at a register offset")
	}
	k, start, ok := v.constant(i, regS1)
	if !ok {
		return 0, 0, v.fail(i, refuseAccess, "an access through a base at an offset that is not a constant")
	}
	return k, start, nil
}

// hostValues proves that no host value reaches the guest: a forward
// analysis of the registers that may hold one. On entry (the start, a
// resume point) those are x19, x21 and x30, addresses; the trampoline
// (enter) zeroes the others the code may read, but x20 (the memory's
// size less 8) and x22 (the budget). A host value may be used only as an address: a
// load's or store's base, x19 in a base's setting, a base in a masked
// index, br_table's target, x30 by ret. Those make the base, the index
// and the target host values in turn; every other write gives its
// register a value of the guest's.
func (v *verifier) hostValues() error {
	n := len(v.ins)
	const entryHost = 1<<regMem | 1<<regFrame | 1<<30
	host := make([]uint32, n)
	reached := make([]bool, n)
	work := []int{0}
	host[0], reached[0] = entryHost, true
	for _, r := range v.p.Resume {
		host[r], reached[r] = entryHost, true
		work = append(work, r)
	}
	for len(work) > 0 {
		i := work[len(work)-1]
		work = work[:len(work)-1]
		out, err := v.hostAfter(i, host[i])
		if err != nil {
			return err
		}
		for _, s := range v.successors(i) {
			if !reached[s] || host[s]|out != host[s] {
				host[s] |= out
				reached[s] = true
				work = append(work, s)
			}
		}
	}
	return nil
}

// hostAfter refuses a use of a host value as anything but an address at
// i, and gives the registers that may hold one after it.
func (v *verifier) hostAfter(i int, host uint32) (uint32, error) {
	in := v.ins[i]
	isHost := func(r reg) bool { return r != xzr && host&(1<<r) != 0 }
	var values []reg // the registers read as values
	address := xzr
	switch in.form {
	case fRet:
		address = 30
		// x0 is the result, or the loop to resume at; a trap's status
		// says it is neither.
		if prev := i - 1; prev < 0 || v.target[i] || !(v.ins[prev].form == fMoveWide && v.ins[prev].opc == movZ &&
			v.ins[prev].rd == 1 && v.ins[prev].hw == 0 && v.ins[prev].imm >= statusRecheck) {
			values = []reg{0}
		}
	case fBr:
		address = in.rn
	case fLdStReg, fLdStImm:
		address = in.rn
		if in.form == fLdStReg {
			values = append(values, in.rm)
		}
		if !in.load {
			values = append(values, in.rd)
		}
	case fAdr:
	case fAddSubReg:
		switch {
		case v.baseWrite[i]:
			address, values = regMem, []reg{in.rm}
		case v.isMaskedAdd(i):
			address, values = in.rm, []reg{in.rn}
		case in.isAdd(true, regS1, regS1, regS0, 2):
			address, values = regS1, []reg{in.rm}
		default:
			values = []reg{in.rn, in.rm}
		}
	case fMoveWide:
		if in.opc == movK {
			values = []reg{in.rd}
		}
	case fBitfield:
		values = []reg{in.rn}
		if in.opc == 1 { // bfm keeps bits of rd
			values = append(values, in.rd)
		}
	default:
		values = in.registers()
		if w, ok := in.written(); ok && len(values) > 0 && values[0] == w {
			values = values[1:] // rd, written not read
		}
	}
	// In the masked add, x16 is the masked index and so a value: the
	// base is the address.
	if v.isMaskedAdd(i) {
		values = []reg{regS0}
	}
	for _, r := range values {
		if isHost(r) {
			return 0, v.fail(i, refuseLeak, "x%d, which may hold a host value, used as a value", r)
		}
	}
	_ = address // an address may be a host value
	w, ok := in.written()
	if !ok {
		return host, nil
	}
	host &^= 1 << w
	switch {
	case v.baseWrite[i], v.isMaskedAdd(i), in.form == fAdr, in.isAdd(true, regS1, regS1, regS0, 2):
		host |= 1 << w
	}
	return host, nil
}

// isMaskedAdd says whether i is the add x16, x16, rb of a masked index,
// rb a base.
func (v *verifier) isMaskedAdd(i int) bool {
	in := v.ins[i]
	_, isBase := v.reach[in.rm]
	return isBase && in.isAdd(true, regS0, regS0, in.rm, 0)
}

// budget proves that every cycle passes a decrement of the budget that
// leaves it once the budget is spent:
//
//	subs x22, x22, #cost
//	b.gt loop
//
// With the taken edges of those branches left out, the control flow
// must have no cycle.
func (v *verifier) budget() error {
	n := len(v.ins)
	const (
		unseen = iota
		open
		done
	)
	state := make([]uint8, n)
	type entry struct {
		i    int
		next []int
	}
	for root := range n {
		if state[root] != unseen {
			continue
		}
		stack := []entry{{root, v.budgetFree(root)}}
		state[root] = open
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			if len(top.next) == 0 {
				state[top.i] = done
				stack = stack[:len(stack)-1]
				continue
			}
			s := top.next[0]
			top.next = top.next[1:]
			switch state[s] {
			case open:
				return v.fail(s, refuseLoop, "a loop that does not charge the budget")
			case unseen:
				state[s] = open
				stack = append(stack, entry{s, v.budgetFree(s)})
			}
		}
	}
	return nil
}

// budgetFree is the successors of i without the edge back into a loop
// that a budget test guards.
func (v *verifier) budgetFree(i int) []int {
	succ := v.successors(i)
	in := v.ins[i]
	// The flags are the decrement's only if nothing branches to the
	// test itself.
	if in.form == fBcond && in.cond == condGT && i > 0 && v.ins[i-1].isBudgetDecrement() && !v.target[i] {
		return succ[1:] // the fall through: the suspend
	}
	return succ
}

// successors is where control goes after i: for a conditional branch,
// its target first.
func (v *verifier) successors(i int) []int {
	in := v.ins[i]
	switch in.form {
	case fRet:
		return nil
	case fB:
		return []int{i + in.target}
	case fBcond, fCbz:
		return []int{i + in.target, i + 1}
	case fBr:
		s := make([]int, v.table[i])
		for e := range s {
			s[e] = i + 1 + e
		}
		return s
	}
	return []int{i + 1}
}

// noTargets refuses a branch landing on any of from..to.
func (v *verifier) noTargets(from, to int) error {
	for j := max(from, 0); j <= to; j++ {
		if v.target[j] {
			return v.fail(j, refuseGuard, "a branch lands inside a guarded sequence ending at %d", to)
		}
	}
	return nil
}

// constant is the value the instructions right before i leave in r, and
// the first of them, which must define the whole register: a run of
// move-wide instructions starting with movz or movn, or an orr of a
// logical immediate with the zero register (the compiler's way for a
// constant that is one), either followed by movk.
func (v *verifier) constant(i int, r reg) (k uint64, start int, ok bool) {
	start = i
	for start > 0 && v.ins[start-1].form == fMoveWide && v.ins[start-1].rd == r {
		start--
	}
	if start > 0 && v.ins[start-1].isOrrImmediate(r) && (start == i || v.ins[start].opc == movK) {
		start--
	}
	if start == i || v.ins[start].form == fMoveWide && v.ins[start].opc == movK {
		return 0, 0, false
	}
	for _, in := range v.ins[start:i] {
		if in.form == fLogicImm {
			k = in.imm // already cut to 32 bits for a w register
			continue
		}
		field := in.imm << (16 * in.hw)
		switch in.opc {
		case movZ:
			k = field
		case movN:
			k = ^field
		case movK:
			k = k&^(0xffff<<(16*in.hw)) | field
		}
		if !in.sf {
			k &= 0xffffffff
		}
	}
	return k, start, true
}

// isOrrImmediate says whether in is orr r, xzr, #imm (mov r, #imm).
func (in inst) isOrrImmediate(r reg) bool {
	return in.form == fLogicImm && in.opc == 1 && in.rd == r && in.rn == xzr
}

// form is the kind of an instruction the compiler emits.
type form uint8

const (
	fRet form = iota + 1
	fBr
	fB
	fBcond
	fCbz
	fAdr
	fAddSubReg // add, adds, sub, subs: shifted register
	fAddSubImm
	fLogicReg
	fLogicImm
	fMoveWide
	fBitfield
	fExtract
	fDataProc1
	fDataProc2
	fDataProc3
	fCsel
	fCcmp
	fLdStReg // [rn, rm]
	fLdStImm // [rn, #imm]
)

// Move-wide opcodes.
const (
	movN = 0
	movZ = 2
	movK = 3
)

// inst is a decoded instruction.
type inst struct {
	form form
	sf   bool
	// Register fields, by form: rd (rt of a load or store), rn, rm, ra.
	// 31 is the zero register in every field the verifier allows it.
	rd, rn, rm, ra reg
	setsFlags, sub bool
	// shift and amount of a shifted register operand.
	shift, amount uint32
	// imm: the add/sub immediate (shifted), the logical immediate's
	// value, the move-wide 16 bits, the byte offset of a load or store.
	imm  uint64
	hw   uint32
	opc  uint32
	cond cond
	nzcv uint32
	// target of a branch or adr, in instructions from this one.
	target int
	load   bool
	size   uint64
	// csel's form: 0 csel, 1 csinc, 2 csinv, 3 csneg.
	selOp uint32
}

// decodeInst decodes x if it is one of the compiler's forms with field
// values defined on every arm64 processor.
func decodeInst(x uint32) (inst, error) {
	in := inst{
		sf: x>>31 == 1,
		rd: reg(x & 31), rn: reg(x >> 5 & 31), rm: reg(x >> 16 & 31), ra: reg(x >> 10 & 31),
	}
	sext := func(v uint32, n uint) int { return int(int32(v<<(32-n)) >> (32 - n)) }
	undefined := fmt.Errorf("instruction %#08x is none of the compiler's forms", x)
	switch {
	case x == encRET:
		in.form = fRet
	case x&0xfffffc1f == encBR:
		in.form = fBr
	case x&0xfc000000 == encB:
		in.form, in.target = fB, sext(x&0x3ffffff, 26)
	case x&0xff000010 == encBcond:
		in.form, in.cond, in.target = fBcond, cond(x&15), sext(x>>5&0x7ffff, 19)
		if in.cond > condLE {
			return in, undefined
		}
	case x&0x7e000000 == encCBZ:
		in.form, in.target = fCbz, sext(x>>5&0x7ffff, 19)
	case x&0x9f000000 == encADR:
		off := sext(x>>5&0x7ffff<<2|x>>29&3, 21)
		if off%4 != 0 {
			return in, undefined
		}
		in.form, in.target = fAdr, off/4
	case x&0x1f200000 == 0x0b000000:
		in.form = fAddSubReg
		in.sub, in.setsFlags = x>>30&1 == 1, x>>29&1 == 1
		in.shift, in.amount = x>>22&3, x>>10&63
		if in.shift == 3 || !in.sf && in.amount >= 32 {
			return in, undefined
		}
	case x&0x1f800000 == 0x11000000:
		in.form = fAddSubImm
		in.sub, in.setsFlags = x>>30&1 == 1, x>>29&1 == 1
		in.imm = uint64(x>>10&0xfff) << (12 * (x >> 22 & 1))
		if in.rn == 31 || in.rd == 31 && !in.setsFlags {
			return in, fmt.Errorf("instruction %#08x uses sp", x)
		}
	case x&0x1f000000 == 0x0a000000:
		in.form = fLogicReg
		in.opc, in.shift, in.amount = x>>29&3, x>>22&3, x>>10&63
		if !in.sf && in.amount >= 32 {
			return in, undefined
		}
	case x&0x1f800000 == 0x12000000:
		in.form = fLogicImm
		in.opc = x >> 29 & 3
		nBit := x >> 22 & 1
		if !in.sf && nBit == 1 {
			return in, undefined
		}
		v, ok := bitMask(nBit, x>>10&63, x>>16&63)
		if !ok {
			return in, undefined
		}
		if !in.sf {
			v &= 0xffffffff
		}
		in.imm = v
		if in.rd == 31 && in.opc != 3 {
			return in, fmt.Errorf("instruction %#08x uses sp", x)
		}
	case x&0x1f800000 == 0x12800000:
		in.form = fMoveWide
		in.opc, in.hw, in.imm = x>>29&3, x>>21&3, uint64(x>>5&0xffff)
		if in.opc == 1 || !in.sf && in.hw >= 2 {
			return in, undefined
		}
	case x&0x1f800000 == 0x13000000:
		in.form = fBitfield
		in.opc = x >> 29 & 3
		if in.opc == 3 || x>>22&1 != x>>31 || !in.sf && (x>>16&63 >= 32 || x>>10&63 >= 32) {
			return in, undefined
		}
	case x&0x1f800000 == 0x13800000:
		in.form = fExtract
		if x>>29&3 != 0 || x>>22&1 != x>>31 || x>>21&1 != 0 || !in.sf && x>>10&63 >= 32 {
			return in, undefined
		}
	case x&0x5fe00000 == 0x1ac00000:
		in.form = fDataProc2
		if x>>29&1 != 0 {
			return in, undefined
		}
		switch x >> 10 & 63 {
		case 2, 3, 8, 9, 10, 11: // udiv, sdiv, lslv, lsrv, asrv, rorv
		default:
			return in, undefined
		}
	case x&0x5fe00000 == 0x5ac00000:
		in.form = fDataProc1
		op := x >> 10 & 63
		if x>>29&1 != 0 || x>>16&31 != 0 || op > 5 || op == 3 && !in.sf { // rbit, rev16, rev32/rev, rev, clz, cls
			return in, undefined
		}
	case x&0x1f000000 == 0x1b000000:
		in.form = fDataProc3
		if x>>29&3 != 0 || x>>21&7 != 0 { // madd, msub
			return in, undefined
		}
	case x&0x1fe00000 == 0x1a800000:
		in.form = fCsel
		in.cond = cond(x >> 12 & 15)
		in.selOp = x>>30&1<<1 | x>>10&3
		if x>>29&1 != 0 || x>>11&1 != 0 {
			return in, undefined
		}
	case x&0x7fe00c10 == encCCMPr:
		in.form = fCcmp
		in.cond, in.nzcv = cond(x>>12&15), x&15
	case x&0x3b200c00 == 0x38200800, x&0x3b000000 == 0x39000000:
		in.form = fLdStImm
		if x&0x3b200c00 == 0x38200800 {
			in.form = fLdStReg
			// The index is added as it is: lsl #0, never scaled.
			if x>>13&7 != 3 || x>>12&1 != 0 {
				return in, undefined
			}
		}
		size, opc := x>>30, x>>22&3
		if x>>26&1 != 0 || size == 2 && opc == 3 || size == 3 && opc >= 2 {
			return in, undefined
		}
		in.size, in.load, in.opc = 1<<size, opc != 0, opc
		if in.form == fLdStImm {
			in.imm = uint64(x>>10&0xfff) << size
		}
		if in.rn == 31 {
			return in, fmt.Errorf("instruction %#08x uses sp", x)
		}
	default:
		return in, undefined
	}
	return in, nil
}

// bitMask is the 64-bit value of a logical immediate, if its fields are
// a defined one.
func bitMask(n, imms, immr uint32) (uint64, bool) {
	length := 31 - bits.LeadingZeros32(n<<6|^imms&63)
	if length < 1 {
		return 0, false
	}
	levels := uint32(1)<<length - 1
	s, r := imms&levels, immr&levels
	if s == levels {
		return 0, false
	}
	size := uint(1) << length
	elem := uint64(1)<<(s+1) - 1
	if r != 0 {
		m := ^uint64(0)
		if size < 64 {
			m = uint64(1)<<size - 1
		}
		elem = (elem>>r | elem<<(size-uint(r))) & m
	}
	for w := size; w < 64; w *= 2 {
		elem |= elem << w
	}
	return elem, true
}

// fallsThrough says whether control may go on to the next instruction.
func (in inst) fallsThrough() bool {
	return in.form != fRet && in.form != fBr && in.form != fB
}

// registers is the register fields the instruction uses.
func (in inst) registers() []reg {
	switch in.form {
	case fRet, fB, fBcond:
		return nil
	case fBr:
		return []reg{in.rn}
	case fCbz, fAdr, fMoveWide:
		return []reg{in.rd}
	case fAddSubImm, fLogicImm, fBitfield, fDataProc1, fLdStImm:
		return []reg{in.rd, in.rn}
	case fCcmp:
		return []reg{in.rn, in.rm}
	case fDataProc3:
		return []reg{in.rd, in.rn, in.rm, in.ra}
	}
	return []reg{in.rd, in.rn, in.rm}
}

// registersAllowed refuses the registers the code never touches.
func (in inst) registersAllowed() error {
	for _, r := range in.registers() {
		switch r {
		case 18, 27, 28, 29:
			return fmt.Errorf("register x%d", r)
		}
	}
	return nil
}

// written is the register the instruction writes, if any.
func (in inst) written() (reg, bool) {
	switch in.form {
	case fRet, fBr, fB, fBcond, fCbz, fCcmp:
		return 0, false
	case fLdStReg, fLdStImm:
		if !in.load {
			return 0, false
		}
	}
	return in.rd, in.rd != xzr
}

// isAdd says whether in is add d, n, m, lsl #amount (64-bit when sf).
func (in inst) isAdd(sf bool, d, n, m reg, amount uint32) bool {
	return in.form == fAddSubReg && !in.sub && !in.setsFlags && in.sf == sf && in.shift == 0 && in.amount == amount &&
		in.rd == d && in.rn == n && in.rm == m
}

// isCompare says whether in is cmp n, m (subs xzr, n, m).
func (in inst) isCompare(sf bool, n, m reg) bool {
	return in.form == fAddSubReg && in.sub && in.setsFlags && in.sf == sf && in.shift == 0 && in.amount == 0 &&
		in.rd == xzr && in.rn == n && in.rm == m
}

// isBoundCcmp says whether in is ccmp n, x20, #nzcv, cc whose flags,
// when its condition fails, are those of "higher": either way "lower or
// same" then means n <= x20.
func (in inst) isBoundCcmp(n reg) bool {
	return in.form == fCcmp && in.sf && in.rn == n && in.rm == regLimit && in.nzcv&0b0110 == 0b0010
}

// isCsel says whether in is csel d, n, m, c, d any register.
func (in inst) isCsel(sf bool, n, m reg, c cond) bool {
	return in.form == fCsel && in.selOp == 0 && in.sf == sf && in.rn == n && in.rm == m && in.cond == c
}

// isBudgetDecrement says whether in is subs x22, x22, #imm with imm >= 1.
func (in inst) isBudgetDecrement() bool {
	return in.form == fAddSubImm && in.sub && in.setsFlags && in.sf && in.rd == regBudget && in.rn == regBudget && in.imm >= 1
}
