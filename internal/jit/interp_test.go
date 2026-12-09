package jit

import (
	"encoding/binary"
	"math/bits"
)

// This file is a plain interpreter of the accepted subset, the reference
// the compiled code is compared with. It shares only the decoder with
// the compiler and is written for obviousness, not speed.

// outcome is how a run ended.
type outcome struct {
	result int64
	trap   Trap // 0: returned
	// timeout: the run did not end within its step limit.
	timeout bool
}

type interpLabel struct {
	loop   bool
	start  int // a loop's instruction
	end    int // the matching end
	height int
	arity  int
}

// interpret runs f on mem with args, for at most maxSteps instructions.
func interpret(f *Func, mem []byte, args [NumParams]int64, maxSteps int) outcome {
	locals := make([]uint64, len(f.Locals))
	for i, a := range args {
		locals[i] = uint64(a)
	}
	var stack []uint64
	push := func(v uint64) { stack = append(stack, v) }
	pop := func() uint64 {
		v := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		return v
	}
	labels := []interpLabel{{end: len(f.Code) - 1, arity: 1}}
	// branch takes the branch of depth d and returns the next pc, or
	// -1 when it leaves the function.
	branch := func(d int) int {
		l := labels[len(labels)-1-d]
		if len(labels)-1-d == 0 {
			return -1
		}
		if l.loop {
			stack = stack[:l.height]
			labels = labels[:len(labels)-d]
			return l.start + 1
		}
		vals := append([]uint64(nil), stack[len(stack)-l.arity:]...)
		stack = append(stack[:l.height], vals...)
		labels = labels[:len(labels)-1-d]
		return l.end + 1
	}
	access := func(addr, off, size uint64) (uint64, bool) {
		ea := addr + off
		if ea < addr || ea > uint64(len(mem)) || uint64(len(mem))-ea < size {
			return 0, false
		}
		return ea, true
	}
	steps := 0
	pc := 0
	for {
		if steps++; steps > maxSteps {
			return outcome{timeout: true}
		}
		in := f.Code[pc]
		pc++
		switch op := in.Op; op {
		case opUnreachable:
			return outcome{trap: TrapUnreachable}
		case opNop:
		case opBlock, opLoop:
			arity := 0
			if ValType(in.Imm) != noType {
				arity = 1
			}
			labels = append(labels, interpLabel{loop: op == opLoop, start: pc - 1, end: int(in.End), height: len(stack), arity: arity})
		case opIf:
			arity := 0
			if ValType(in.Imm) != noType {
				arity = 1
			}
			c := pop()
			if uint32(c) != 0 {
				labels = append(labels, interpLabel{end: int(in.End), height: len(stack), arity: arity})
			} else if in.Else != in.End {
				labels = append(labels, interpLabel{end: int(in.End), height: len(stack), arity: arity})
				pc = int(in.Else) + 1
			} else {
				pc = int(in.End) + 1
			}
		case opElse:
			// The end of a then branch: on past the else branch.
			labels = labels[:len(labels)-1]
			pc = int(in.End) + 1
		case opEnd:
			if pc == len(f.Code) {
				return outcome{result: int64(pop())}
			}
			labels = labels[:len(labels)-1]
		case opBr:
			if pc = branch(int(in.Imm)); pc < 0 {
				return outcome{result: int64(pop())}
			}
		case opBrIf:
			if uint32(pop()) != 0 {
				if pc = branch(int(in.Imm)); pc < 0 {
					return outcome{result: int64(pop())}
				}
			}
		case opBrTable:
			i := uint32(pop())
			d := in.Table[len(in.Table)-1]
			if uint64(i) < uint64(len(in.Table)-1) {
				d = in.Table[i]
			}
			if pc = branch(int(d)); pc < 0 {
				return outcome{result: int64(pop())}
			}
		case opReturn:
			return outcome{result: int64(pop())}
		case opDrop:
			pop()
		case opSelect:
			c := pop()
			b := pop()
			a := pop()
			if uint32(c) != 0 {
				push(a)
			} else {
				push(b)
			}
		case opLocalGet:
			push(locals[in.Imm])
		case opLocalSet:
			locals[in.Imm] = pop()
		case opLocalTee:
			locals[in.Imm] = stack[len(stack)-1]
		case opI32Const, opI64Const:
			push(in.Imm)
		default:
			if size, load, _, ok := memAccess(op); ok {
				var v uint64
				if !load {
					v = pop()
				}
				ea, ok := access(pop(), in.Imm, size)
				if !ok {
					return outcome{trap: TrapOutOfBounds}
				}
				if load {
					push(loadValue(op, mem[ea:]))
				} else {
					storeValue(size, mem[ea:], v)
				}
				continue
			}
			if t := numericStep(op, &stack); t != 0 {
				return outcome{trap: t}
			}
		}
	}
}

func loadValue(op byte, m []byte) uint64 {
	switch op {
	case opI32Load, opI64Load32U:
		return uint64(binary.LittleEndian.Uint32(m))
	case opI64Load:
		return binary.LittleEndian.Uint64(m)
	case opI32Load8S:
		return uint64(uint32(int32(int8(m[0]))))
	case opI32Load8U, opI64Load8U:
		return uint64(m[0])
	case opI32Load16S:
		return uint64(uint32(int32(int16(binary.LittleEndian.Uint16(m)))))
	case opI32Load16U, opI64Load16U:
		return uint64(binary.LittleEndian.Uint16(m))
	case opI64Load8S:
		return uint64(int64(int8(m[0])))
	case opI64Load16S:
		return uint64(int64(int16(binary.LittleEndian.Uint16(m))))
	case opI64Load32S:
		return uint64(int64(int32(binary.LittleEndian.Uint32(m))))
	}
	panic("not a load")
}

func storeValue(size uint64, m []byte, v uint64) {
	switch size {
	case 1:
		m[0] = byte(v)
	case 2:
		binary.LittleEndian.PutUint16(m, uint16(v))
	case 4:
		binary.LittleEndian.PutUint32(m, uint32(v))
	case 8:
		binary.LittleEndian.PutUint64(m, v)
	}
}

func b2u(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

// numericStep runs one numeric instruction on the stack.
func numericStep(op byte, stack *[]uint64) Trap {
	s := *stack
	defer func() { *stack = s }()
	pop := func() uint64 {
		v := s[len(s)-1]
		s = s[:len(s)-1]
		return v
	}
	push := func(v uint64) { s = append(s, v) }
	push32 := func(v uint32) { s = append(s, uint64(v)) }
	switch {
	case op == opI32Eqz:
		push(b2u(uint32(pop()) == 0))
	case op == opI64Eqz:
		push(b2u(pop() == 0))
	case op >= opI32Eq && op <= opI32GeU:
		b, a := uint32(pop()), uint32(pop())
		sa, sb := int32(a), int32(b)
		push(b2u([]bool{a == b, a != b, sa < sb, a < b, sa > sb, a > b, sa <= sb, a <= b, sa >= sb, a >= b}[op-opI32Eq]))
	case op >= opI64Eq && op <= opI64GeU:
		b, a := pop(), pop()
		sa, sb := int64(a), int64(b)
		push(b2u([]bool{a == b, a != b, sa < sb, a < b, sa > sb, a > b, sa <= sb, a <= b, sa >= sb, a >= b}[op-opI64Eq]))
	case op == opI32Clz:
		push32(uint32(bits.LeadingZeros32(uint32(pop()))))
	case op == opI32Ctz:
		push32(uint32(bits.TrailingZeros32(uint32(pop()))))
	case op == opI32Popcnt:
		push32(uint32(bits.OnesCount32(uint32(pop()))))
	case op == opI64Clz:
		push(uint64(bits.LeadingZeros64(pop())))
	case op == opI64Ctz:
		push(uint64(bits.TrailingZeros64(pop())))
	case op == opI64Popcnt:
		push(uint64(bits.OnesCount64(pop())))
	case op >= opI32Add && op <= opI32Rotr:
		b, a := uint32(pop()), uint32(pop())
		switch op {
		case opI32Add:
			push32(a + b)
		case opI32Sub:
			push32(a - b)
		case opI32Mul:
			push32(a * b)
		case opI32DivS:
			if b == 0 {
				return TrapDivideByZero
			}
			if int32(a) == -1<<31 && int32(b) == -1 {
				return TrapIntegerOverflow
			}
			push32(uint32(int32(a) / int32(b)))
		case opI32DivU:
			if b == 0 {
				return TrapDivideByZero
			}
			push32(a / b)
		case opI32RemS:
			if b == 0 {
				return TrapDivideByZero
			}
			push32(uint32(int32(a) % int32(b)))
		case opI32RemU:
			if b == 0 {
				return TrapDivideByZero
			}
			push32(a % b)
		case opI32And:
			push32(a & b)
		case opI32Or:
			push32(a | b)
		case opI32Xor:
			push32(a ^ b)
		case opI32Shl:
			push32(a << (b & 31))
		case opI32ShrS:
			push32(uint32(int32(a) >> (b & 31)))
		case opI32ShrU:
			push32(a >> (b & 31))
		case opI32Rotl:
			push32(bits.RotateLeft32(a, int(b&31)))
		case opI32Rotr:
			push32(bits.RotateLeft32(a, -int(b&31)))
		}
	case op >= opI64Add && op <= opI64Rotr:
		b, a := pop(), pop()
		switch op {
		case opI64Add:
			push(a + b)
		case opI64Sub:
			push(a - b)
		case opI64Mul:
			push(a * b)
		case opI64DivS:
			if b == 0 {
				return TrapDivideByZero
			}
			if int64(a) == -1<<63 && int64(b) == -1 {
				return TrapIntegerOverflow
			}
			push(uint64(int64(a) / int64(b)))
		case opI64DivU:
			if b == 0 {
				return TrapDivideByZero
			}
			push(a / b)
		case opI64RemS:
			if b == 0 {
				return TrapDivideByZero
			}
			push(uint64(int64(a) % int64(b)))
		case opI64RemU:
			if b == 0 {
				return TrapDivideByZero
			}
			push(a % b)
		case opI64And:
			push(a & b)
		case opI64Or:
			push(a | b)
		case opI64Xor:
			push(a ^ b)
		case opI64Shl:
			push(a << (b & 63))
		case opI64ShrS:
			push(uint64(int64(a) >> (b & 63)))
		case opI64ShrU:
			push(a >> (b & 63))
		case opI64Rotl:
			push(bits.RotateLeft64(a, int(b&63)))
		case opI64Rotr:
			push(bits.RotateLeft64(a, -int(b&63)))
		}
	case op == opI32WrapI64:
		push32(uint32(pop()))
	case op == opI64ExtendI32S:
		push(uint64(int64(int32(uint32(pop())))))
	case op == opI64ExtendI32U:
		push(uint64(uint32(pop())))
	case op == opI32Extend8S:
		push32(uint32(int32(int8(pop()))))
	case op == opI32Extend16S:
		push32(uint32(int32(int16(pop()))))
	case op == opI64Extend8S:
		push(uint64(int64(int8(pop()))))
	case op == opI64Extend16S:
		push(uint64(int64(int16(pop()))))
	case op == opI64Extend32S:
		push(uint64(int64(int32(pop()))))
	default:
		panic("not a numeric instruction")
	}
	return 0
}
