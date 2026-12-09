package jit

import (
	"errors"
	"fmt"
	"slices"
	"testing"
)

// TestCompiledCodeKeepsItsPromises verifies the code of random modules
// (and of captured ones, when GOLINUX_JIT_MODULES is set), compiled with
// and without parameter bases.
func TestCompiledCodeKeepsItsPromises(t *testing.T) {
	verified := func(name string, m []byte, memSize uint64) {
		f, err := Parse(m, memSize)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, window := range []uint64{memSize, 0} {
			p, err := compile(f, min(window, maxWindow))
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if err := verify(p); err != nil {
				t.Fatalf("%s (window %d): %v", name, window, err)
			}
		}
	}
	for seed := int64(1); seed <= 500; seed++ {
		verified(fmt.Sprintf("seed %d", seed), genModule(seed, genMemSize), genMemSize)
	}
	if capturedDir() != "" {
		mods := capturedModules(t)
		for _, n := range sortedNames(mods) {
			verified(n, mods[n], 256<<20)
		}
	}
}

// compiledSample is the code of random modules, with and without
// parameter bases, each one verified.
func compiledSample(t *testing.T) []*Program {
	t.Helper()
	var progs []*Program
	for seed := int64(1); seed <= 300; seed++ {
		f, err := Parse(genModule(seed, genMemSize), genMemSize)
		if err != nil {
			t.Fatal(err)
		}
		for _, window := range []uint64{genMemSize, 0} {
			p, err := compile(f, window)
			if err != nil {
				t.Fatal(err)
			}
			if err := verify(p); err != nil {
				t.Fatalf("seed %d: %v", seed, err)
			}
			progs = append(progs, p)
		}
	}
	return progs
}

// decoded is p's code decoded; the sample's code always decodes.
func decoded(p *Program) []inst {
	ins := make([]inst, len(p.Code))
	for i, x := range p.Code {
		ins[i] = mustDecode(x)
	}
	return ins
}

// mustDecode is an instruction of the compiler's, decoded: the code the
// tests take apart is the compiler's own.
func mustDecode(x uint32) inst {
	in, err := decodeInst(x)
	if err != nil {
		panic(err)
	}
	return in
}

// TestVerifyRefuses breaks, in code the compiler emitted, each thing
// verify proves, and expects the refusal for that reason.
func TestVerifyRefuses(t *testing.T) {
	sample := compiledSample(t)
	// find gives the first program of the sample and the instruction in
	// it that match.
	find := func(t *testing.T, match func(ins []inst, i int) bool) (*Program, int) {
		t.Helper()
		for _, p := range sample {
			ins := decoded(p)
			for i := range ins {
				if match(ins, i) {
					return p, i
				}
			}
		}
		t.Fatal("no program of the sample has the code this case breaks")
		return nil, 0
	}
	boundedAccess := func(ins []inst, i int) bool {
		return ins[i].form == fLdStReg && ins[i].rn == regMem
	}
	baseWrite := func(ins []inst, i int) bool {
		return ins[i].isAdd(true, ins[i].rd, regMem, regS0, 0) && ins[i].rd != xzr
	}
	// plainAdd is an add of values, in none of the shapes verify
	// recognizes.
	plainAdd := func(ins []inst, i int) bool {
		in := ins[i]
		return in.form == fAddSubReg && in.rd != xzr && in.rd != regS0 && in.rd != regS1 && in.rn != regMem
	}
	for _, c := range []struct {
		name  string
		match func(ins []inst, i int) bool
		// breaks changes the program at the match, and says which
		// instruction the refusal is to name (-1: any).
		breaks func(p *Program, i int) int
		want   Refusal
	}{
		{
			name:  "an undefined instruction",
			match: func(ins []inst, i int) bool { return i == 0 },
			breaks: func(p *Program, i int) int {
				p.Code[i] = 0 // udf #0
				return i
			},
			want: refuseForm,
		},
		{
			name:  "a call",
			match: func(ins []inst, i int) bool { return i == 0 },
			breaks: func(p *Program, i int) int {
				p.Code[i] = 0x94000000 // bl .
				return i
			},
			want: refuseForm,
		},
		{
			name:  "a system call",
			match: func(ins []inst, i int) bool { return i == 0 },
			breaks: func(p *Program, i int) int {
				p.Code[i] = 0xd4000001 // svc #0
				return i
			},
			want: refuseForm,
		},
		{
			name:  "the platform register",
			match: plainAdd,
			breaks: func(p *Program, i int) int {
				p.Code[i] = rrr(encADD, true, 18, 0, 1)
				return i
			},
			want: refuseRegister,
		},
		{
			name:  "a write of the memory's base",
			match: plainAdd,
			breaks: func(p *Program, i int) int {
				p.Code[i] = rri(encADDi, true, regMem, regMem, 1<<10)
				return i
			},
			want: refuseWrite,
		},
		{
			name:  "the bound's test inverted",
			match: boundedAccess,
			breaks: func(p *Program, i int) int {
				p.Code[i-1] ^= 1 << 12 // csel ..., ls -> hi
				return i
			},
			want: refuseAccess,
		},
		{
			name:  "the masked address taken from another register",
			match: boundedAccess,
			breaks: func(p *Program, i int) int {
				in := mustDecode(p.Code[i-1])
				other := reg(0)
				if in.rn == 0 {
					other = 1
				}
				p.Code[i-1] = p.Code[i-1]&^(31<<5) | uint32(other)<<5
				return i
			},
			want: refuseAccess,
		},
		{
			name:  "a scaled index",
			match: func(ins []inst, i int) bool { return boundedAccess(ins, i) && ins[i].size > 1 },
			breaks: func(p *Program, i int) int {
				p.Code[i] |= 1 << 12
				return i
			},
			want: refuseForm,
		},
		{
			name:  "a branch onto a bounded access",
			match: boundedAccess,
			breaks: func(p *Program, i int) int {
				p.Resume = append(p.Resume, i)
				return i
			},
			want: refuseGuard,
		},
		{
			name: "an access wider than its exact bound",
			match: func(ins []inst, i int) bool {
				return boundedAccess(ins, i) && ins[i].opc <= 1 && ins[i-4].form == fAddSubImm && ins[i-4].rd == regS1
			},
			breaks: func(p *Program, i int) int {
				p.Code[i] = p.Code[i]&^(3<<30) | 3<<30 // 8 bytes
				return i
			},
			want: refuseAccess,
		},
		{
			name: "a base tested for less than its accesses reach",
			match: func(ins []inst, w int) bool {
				return baseWrite(ins, w) && ins[w-6].imm|ins[w-5].imm<<16 > 0
			},
			breaks: func(p *Program, w int) int {
				// The movz of the reach: the instruction before its movk.
				p.Code[w-6] = movw(encMOVZ, true, regS0, 0, 0)
				p.Code[w-5] = movw(encMOVK, true, regS0, 0, 1)
				return -1
			},
			want: refuseAccess,
		},
		{
			name:  "a base reaching past the least memory",
			match: baseWrite,
			breaks: func(p *Program, w int) int {
				p.Code[w-5] = movw(encMOVK, true, regS0, 0x7fff, 1)
				return w
			},
			want: refuseBase,
		},
		{
			name:  "a base without its test",
			match: baseWrite,
			breaks: func(p *Program, w int) int {
				p.Code[w-3] = ccmp(true, regS0, regLimit, 0b0000, condLO) // a failed condition reads as "lower or same"
				return w
			},
			want: refuseBase,
		},
		{
			name: "an index masked wider than its base's reach",
			match: func(ins []inst, i int) bool {
				return (ins[i].form == fLdStImm || ins[i].form == fLdStReg) && ins[i].rn == regS0
			},
			breaks: func(p *Program, i int) int {
				for j := i - 1; j >= 0; j-- {
					if in := mustDecode(p.Code[j]); in.form == fLogicImm && in.rd == regS0 {
						wide, _ := logicalImm(1<<40-1, true)
						p.Code[j] = p.Code[j]&^(0x1fff<<10) | wide
						return i
					}
				}
				panic("no mask before the access")
			},
			want: refuseAccess,
		},
		{
			// A sum that wrapped compares as small: csel then picks the
			// parameter, which may be just below the memory.
			name:  "a base test that lets a wrapped sum through",
			match: baseWrite,
			breaks: func(p *Program, w int) int {
				p.Code[w-3] = ccmp(true, regS0, regLimit, 0b0010, condHS)
				return w
			},
			want: refuseBase,
		},
		{
			name:  "a host address stored into the memory",
			match: func(ins []inst, i int) bool { return boundedAccess(ins, i) && !ins[i].load },
			breaks: func(p *Program, i int) int {
				p.Code[i] = p.Code[i]&^31 | uint32(regMem)
				return i
			},
			want: refuseLeak,
		},
		{
			name:  "the return address used as a value",
			match: plainAdd,
			breaks: func(p *Program, i int) int {
				p.Code[i] = rrr(encADD, true, 0, 30, 0)
				return i
			},
			want: refuseLeak,
		},
		{
			name:  "a frame slot past the frame",
			match: func(ins []inst, i int) bool { return ins[i].form == fLdStImm && ins[i].rn == regFrame },
			breaks: func(p *Program, i int) int {
				p.Code[i] = p.Code[i]&^(0xfff<<10) | FrameSlots<<10
				return i
			},
			want: refuseAccess,
		},
		{
			name: "br_table's index not forced past its test",
			match: func(ins []inst, i int) bool {
				return ins[i].form == fBr
			},
			breaks: func(p *Program, i int) int {
				p.Code[i-3] ^= 1 << 12 // csel ..., lo -> hs
				return i
			},
			want: refuseBranch,
		},
		{
			name: "a loop that does not charge the budget",
			match: func(ins []inst, i int) bool {
				return ins[i].form == fBcond && ins[i].cond == condGT && i > 0 && ins[i-1].isBudgetDecrement()
			},
			breaks: func(p *Program, i int) int {
				p.Code[i] = p.Code[i]&^15 | uint32(condGE)
				return -1
			},
			want: refuseLoop,
		},
		{
			// Reached by a branch, the test sees another instruction's
			// flags, and the loop need not charge anything.
			name: "a branch onto a budget test",
			match: func(ins []inst, i int) bool {
				// In code without bases, which a new entry would lack.
				return ins[i].form == fBcond && ins[i].cond == condGT && i > 0 && ins[i-1].isBudgetDecrement() &&
					!slices.ContainsFunc(ins, func(in inst) bool { return in.isAdd(true, in.rd, regMem, regS0, 0) })
			},
			breaks: func(p *Program, i int) int {
				p.Resume = append(p.Resume, i)
				return -1
			},
			want: refuseLoop,
		},
		{
			name:  "a write of the budget",
			match: func(ins []inst, i int) bool { return ins[i].isBudgetDecrement() },
			breaks: func(p *Program, i int) int {
				p.Code[i] = rri(encADDSi, true, regBudget, regBudget, 1<<10)
				return i
			},
			want: refuseWrite,
		},
		{
			name:  "a fall off the code's end",
			match: func(ins []inst, i int) bool { return i == len(ins)-1 },
			breaks: func(p *Program, i int) int {
				p.Code[i] = movr(true, 0, 1)
				return i
			},
			want: refuseBranch,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, i := find(t, c.match)
			q := *p
			q.Code = slices.Clone(p.Code)
			q.Resume = slices.Clone(p.Resume)
			at := c.breaks(&q, i)
			err := verify(&q)
			var ce *CodeError
			if !errors.As(err, &ce) || !errors.Is(err, ErrRefused) {
				t.Fatalf("verify accepted it (%v)", err)
			}
			if ce.Why != c.want || at >= 0 && ce.At != at {
				t.Fatalf("refused at %d for %d (%v), want %d at %d", ce.At, ce.Why, err, c.want, at)
			}
		})
	}
}

// TestVerifyRefusesHandWrittenCode refuses code no compiler of ours
// emits, which once passed: a base whose test lets a wrapped sum through
// (an access below the memory), and a loop entered at its budget test
// (code that never returns).
func TestVerifyRefusesHandWrittenCode(t *testing.T) {
	base := func(ccmp uint32) []uint32 {
		return []uint32{
			0xf94002b1, // ldr  x17, [x21]
			0xd2800210, // mov  x16, #16
			0xab100230, // adds x16, x17, x16
			ccmp,       // ccmp x16, x20, #2, <cond>
			0x540000c8, // b.hi 10 (the recheck)
			0x9a9f9230, // csel x16, x17, xzr, ls
			0x8b100277, // add  x23, x19, x16
			0xf94002e0, // ldr  x0, [x23]
			0xaa1f03e1, // mov  x1, xzr
			0xd65f03c0, // ret
			0xd2800041, // mov  x1, #2
			0xd65f03c0, // ret
		}
	}
	for _, c := range []struct {
		name string
		p    *Program
		want Refusal // 0: accepted
	}{
		{"a base tested with lo", &Program{Code: base(0xfa543202), MinMemory: 64}, 0},
		{"a base tested with hs", &Program{Code: base(0xfa542202), MinMemory: 64}, refuseBase},
		{"a base tested with al", &Program{Code: base(0xfa54e202), MinMemory: 64}, refuseBase},
		{"a loop entered at its budget test", &Program{Code: []uint32{
			0xd2800020, // mov  x0, #1
			0xeb1f001f, // cmp  x0, xzr
			0x14000002, // b    4
			0xf10006d6, // subs x22, x22, #1
			0x54ffffac, // b.gt 1
			0xaa1f03e1, // mov  x1, xzr
			0xd65f03c0, // ret
		}}, refuseLoop},
	} {
		err := verify(c.p)
		var ce *CodeError
		switch {
		case c.want == 0 && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want != 0 && (!errors.As(err, &ce) || ce.Why != c.want):
			t.Errorf("%s: %v, want a refusal for %d", c.name, err, c.want)
		}
	}
}

// TestVerifyAcceptsEveryConstantForm compiles accesses through a
// parameter base at offsets the compiler loads in each of its ways (a
// logical immediate, movz and movk, movn), which verify has to evaluate
// as the processor does.
func TestVerifyAcceptsEveryConstantForm(t *testing.T) {
	const memSize = 64 << 20
	for _, off := range []uint64{
		0x1fff0,    // orr x17, xzr, #0x1fff0
		0x00ffff00, // orr x17, xzr, #0xffff00
		0x12345,    // movz, movk
		0x7fff1,    // movz, movk
		0x3ff0001,  // movz, movk
	} {
		mod := assembleModule(nil, boundaryBody(opI64Load, off, true), 1, false)
		f, err := Parse(mod, memSize)
		if err != nil {
			t.Fatal(err)
		}
		p, err := Compile(f, memSize)
		if err != nil {
			t.Fatal(err)
		}
		if p.MinMemory == 0 {
			t.Fatalf("offset %#x: no parameter base", off)
		}
		if err := verify(p); err != nil {
			t.Errorf("offset %#x: %v", off, err)
		}
	}
}
