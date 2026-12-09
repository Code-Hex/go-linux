package netstack

import (
	"encoding/binary"
	"math/bits"
)

// sum16 adds the big-endian 16-bit words of b into sum using a 64-byte
// unrolled little-endian accumulator and RFC 1071 byte-order
// independence, following gVisor's tcpip/checksum implementation.
func sum16(b []byte, sum uint32) uint32 {
	var acc uint64
	for len(b) >= 64 {
		var carry uint64
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[0:8]), 0)
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[8:16]), carry)
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[16:24]), carry)
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[24:32]), carry)
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[32:40]), carry)
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[40:48]), carry)
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[48:56]), carry)
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[56:64]), carry)
		acc, _ = bits.Add64(acc, 0, carry)
		b = b[64:]
	}
	if len(b) >= 32 {
		var carry uint64
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[0:8]), 0)
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[8:16]), carry)
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[16:24]), carry)
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[24:32]), carry)
		acc, _ = bits.Add64(acc, 0, carry)
		b = b[32:]
	}
	if len(b) >= 16 {
		var carry uint64
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[0:8]), 0)
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[8:16]), carry)
		acc, _ = bits.Add64(acc, 0, carry)
		b = b[16:]
	}
	if len(b) >= 8 {
		var carry uint64
		acc, carry = bits.Add64(acc, binary.LittleEndian.Uint64(b[0:8]), 0)
		acc, _ = bits.Add64(acc, 0, carry)
		b = b[8:]
	}
	if len(b) >= 4 {
		var carry uint64
		acc, carry = bits.Add64(acc, uint64(binary.LittleEndian.Uint32(b[0:4])), 0)
		acc, _ = bits.Add64(acc, 0, carry)
		b = b[4:]
	}
	if len(b) >= 2 {
		var carry uint64
		acc, carry = bits.Add64(acc, uint64(binary.LittleEndian.Uint16(b[0:2])), 0)
		acc, _ = bits.Add64(acc, 0, carry)
		b = b[2:]
	}
	if len(b) == 1 {
		var carry uint64
		acc, carry = bits.Add64(acc, uint64(b[0]), 0)
		acc, _ = bits.Add64(acc, 0, carry)
	}
	for acc > 0xffff {
		acc = (acc & 0xffff) + (acc >> 16)
	}
	return sum + uint32(bits.ReverseBytes16(uint16(acc)))
}
