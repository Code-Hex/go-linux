package jit

import "math/bits"

// This file encodes the arm64 instructions the compiler emits. Registers
// are numbered 0 to 30; 31 is the zero register (xzr) in the data
// processing and load/store register forms used here, and the stack
// pointer nowhere (the generated code never touches sp).

// reg is a general purpose register number.
type reg uint32

const xzr reg = 31

// cond is a condition code.
type cond uint32

const (
	condEQ cond = 0
	condNE cond = 1
	condHS cond = 2 // unsigned >=, carry set
	condLO cond = 3 // unsigned <, carry clear
	condMI cond = 4
	condPL cond = 5
	condVS cond = 6
	condVC cond = 7
	condHI cond = 8 // unsigned >
	condLS cond = 9 // unsigned <=
	condGE cond = 10
	condLT cond = 11
	condGT cond = 12
	condLE cond = 13
)

func (c cond) invert() cond { return c ^ 1 }

// sf is the size bit of an instruction: 1 for the 64-bit form.
func sf(is64 bool) uint32 {
	if is64 {
		return 1 << 31
	}
	return 0
}

// Data processing, register forms: op Rd, Rn, Rm.
const (
	encADD  = 0x0b000000
	encADDS = 0x2b000000
	encSUB  = 0x4b000000
	encSUBS = 0x6b000000
	encAND  = 0x0a000000
	encORR  = 0x2a000000
	encEOR  = 0x4a000000
	encLSLV = 0x1ac02000
	encLSRV = 0x1ac02400
	encASRV = 0x1ac02800
	encRORV = 0x1ac02c00
	encUDIV = 0x1ac00800
	encSDIV = 0x1ac00c00
)

func rrr(enc uint32, is64 bool, d, n, m reg) uint32 {
	return enc | sf(is64) | uint32(m)<<16 | uint32(n)<<5 | uint32(d)
}

// Immediate add and subtract: op Rd, Rn, #imm12 {, lsl #12}.
const (
	encADDi  = 0x11000000
	encADDSi = 0x31000000
	encSUBi  = 0x51000000
	encSUBSi = 0x71000000
)

// addImm reports whether v fits an add/sub immediate, and its encoding
// fields (imm12 and the shift bit).
func addImm(v uint64) (uint32, bool) {
	if v < 1<<12 {
		return uint32(v) << 10, true
	}
	if v&0xfff == 0 && v < 1<<24 {
		return uint32(v>>12)<<10 | 1<<22, true
	}
	return 0, false
}

func rri(enc uint32, is64 bool, d, n reg, immField uint32) uint32 {
	return enc | sf(is64) | immField | uint32(n)<<5 | uint32(d)
}

// Logical immediates.
const (
	encANDi  = 0x12000000
	encORRi  = 0x32000000
	encEORi  = 0x52000000
	encANDSi = 0x72000000
)

// logicalImm encodes v as a logical immediate (N:immr:imms in bits 22
// to 10) of the 64- or 32-bit form, if it is one: a run of ones,
// rotated, repeated in elements of 2 to 64 bits.
func logicalImm(v uint64, is64 bool) (uint32, bool) {
	if !is64 {
		v &= 0xffffffff
		v |= v << 32
	}
	if v == 0 || v == ^uint64(0) {
		return 0, false
	}
	size := uint(64)
	for size > 2 {
		h := size / 2
		m := uint64(1)<<h - 1
		if v&m != (v>>h)&m {
			break
		}
		size = h
	}
	m := ^uint64(0)
	if size < 64 {
		m = uint64(1)<<size - 1
	}
	e := v & m
	ones := uint(bits.OnesCount64(e))
	// r rotates e right so that its run of ones starts at bit 0.
	var r uint
	if e&1 == 0 {
		r = uint(bits.TrailingZeros64(e))
	} else {
		highestZero := 63 - uint(bits.LeadingZeros64(^e&m))
		r = highestZero + 1
	}
	rot := e
	if r != 0 {
		rot = (e>>r | e<<(size-r)) & m
	}
	if rot != uint64(1)<<ones-1 {
		return 0, false
	}
	immr := (size - r) % size
	imms := (^(size-1)<<1 | (ones - 1)) & 0x3f
	n := uint32(0)
	if size == 64 {
		n = 1
	}
	return n<<22 | uint32(immr)<<16 | uint32(imms)<<10, true
}

// Bitfield moves and extract.
const (
	encSBFM = 0x13000000
	encUBFM = 0x53000000
	encEXTR = 0x13800000
)

func bitfield(enc uint32, is64 bool, d, n reg, immr, imms uint32) uint32 {
	x := enc | uint32(n)<<5 | uint32(d) | immr<<16 | imms<<10
	if is64 {
		x |= 1<<31 | 1<<22
	}
	return x
}

func lslImm(is64 bool, d, n reg, s uint32) uint32 {
	w := uint32(32)
	if is64 {
		w = 64
	}
	return bitfield(encUBFM, is64, d, n, (w-s)%w, w-1-s)
}

func lsrImm(is64 bool, d, n reg, s uint32) uint32 {
	w := uint32(31)
	if is64 {
		w = 63
	}
	return bitfield(encUBFM, is64, d, n, s, w)
}

func asrImm(is64 bool, d, n reg, s uint32) uint32 {
	w := uint32(31)
	if is64 {
		w = 63
	}
	return bitfield(encSBFM, is64, d, n, s, w)
}

// rorImm is ror d, n, #s: extr d, n, n, #s.
func rorImm(is64 bool, d, n reg, s uint32) uint32 {
	x := encEXTR | uint32(n)<<16 | s<<10 | uint32(n)<<5 | uint32(d)
	if is64 {
		x |= 1<<31 | 1<<22
	}
	return x
}

// sxt sign-extends the low 8, 16 or 32 bits of n.
func sxt(is64 bool, d, n reg, fromBits uint32) uint32 {
	return bitfield(encSBFM, is64, d, n, 0, fromBits-1)
}

// Multiply.
const (
	encMADD = 0x1b000000
	encMSUB = 0x1b008000
)

func madd(enc uint32, is64 bool, d, n, m, a reg) uint32 {
	return enc | sf(is64) | uint32(m)<<16 | uint32(a)<<10 | uint32(n)<<5 | uint32(d)
}

// One-source operations.
const (
	encRBIT = 0x5ac00000
	encCLZ  = 0x5ac01000
)

func rr(enc uint32, is64 bool, d, n reg) uint32 {
	return enc | sf(is64) | uint32(n)<<5 | uint32(d)
}

// Conditional select and compare.
const (
	encCSEL  = 0x1a800000
	encCSINC = 0x1a800400
	encCCMPr = 0x7a400000
	encCCMPi = 0x7a400800
)

func csel(is64 bool, d, n, m reg, c cond) uint32 {
	return encCSEL | sf(is64) | uint32(m)<<16 | uint32(c)<<12 | uint32(n)<<5 | uint32(d)
}

// cset sets d to 1 when c holds, else 0.
func cset(d reg, c cond) uint32 {
	return encCSINC | uint32(xzr)<<16 | uint32(c.invert())<<12 | uint32(xzr)<<5 | uint32(d)
}

// ccmp compares n with m when c holds, else sets the flags to nzcv.
func ccmp(is64 bool, n, m reg, nzcv uint32, c cond) uint32 {
	return encCCMPr | sf(is64) | uint32(m)<<16 | uint32(c)<<12 | uint32(n)<<5 | nzcv
}

// Move wide.
const (
	encMOVN = 0x12800000
	encMOVZ = 0x52800000
	encMOVK = 0x72800000
)

func movw(enc uint32, is64 bool, d reg, imm16 uint32, hw uint32) uint32 {
	return enc | sf(is64) | hw<<21 | imm16<<5 | uint32(d)
}

// movr is mov d, n (orr d, xzr, n).
func movr(is64 bool, d, n reg) uint32 { return rrr(encORR, is64, d, xzr, n) }

// Loads and stores with a register offset (the memory's base plus the
// checked address): the opcode bits for each access.
const (
	encSTRBr   = 0x38206800
	encLDRBr   = 0x38606800
	encLDRSBXr = 0x38a06800
	encLDRSBWr = 0x38e06800
	encSTRHr   = 0x78206800
	encLDRHr   = 0x78606800
	encLDRSHXr = 0x78a06800
	encLDRSHWr = 0x78e06800
	encSTRWr   = 0xb8206800
	encLDRWr   = 0xb8606800
	encLDRSWr  = 0xb8a06800
	encSTRXr   = 0xf8206800
	encLDRXr   = 0xf8606800
)

func ldstr(enc uint32, t, n, m reg) uint32 {
	return enc | uint32(m)<<16 | uint32(n)<<5 | uint32(t)
}

// Loads and stores of 8-byte frame slots: [n, #8*slot].
const (
	encSTRXu = 0xf9000000
	encLDRXu = 0xf9400000
)

func ldstSlot(enc uint32, t, n reg, slot int) uint32 {
	return enc | uint32(slot)<<10 | uint32(n)<<5 | uint32(t)
}

// Branches; offsets are filled in by the label fixups.
const (
	encB     = 0x14000000
	encBcond = 0x54000000
	encCBZ   = 0x34000000
	encCBNZ  = 0x35000000
	encBR    = 0xd61f0000
	encRET   = 0xd65f03c0
	encADR   = 0x10000000
)

func bcond(c cond) uint32          { return encBcond | uint32(c) }
func cbz(is64 bool, t reg) uint32  { return encCBZ | sf(is64) | uint32(t) }
func cbnz(is64 bool, t reg) uint32 { return encCBNZ | sf(is64) | uint32(t) }
func br(n reg) uint32              { return encBR | uint32(n)<<5 }
