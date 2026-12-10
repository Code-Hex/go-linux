package netstack

import "encoding/binary"

// sum16 adds the big-endian 16-bit words of b into sum using 4-lane
// deferred-carry accumulation of 32-bit words (RFC 1071).
func sum16(b []byte, sum uint32) uint32 {
	var s0, s1, s2, s3 uint64
	for len(b) >= 32 {
		_ = b[31]
		s0 += uint64(binary.LittleEndian.Uint32(b[0:4]))
		s1 += uint64(binary.LittleEndian.Uint32(b[4:8]))
		s2 += uint64(binary.LittleEndian.Uint32(b[8:12]))
		s3 += uint64(binary.LittleEndian.Uint32(b[12:16]))
		s0 += uint64(binary.LittleEndian.Uint32(b[16:20]))
		s1 += uint64(binary.LittleEndian.Uint32(b[20:24]))
		s2 += uint64(binary.LittleEndian.Uint32(b[24:28]))
		s3 += uint64(binary.LittleEndian.Uint32(b[28:32]))
		b = b[32:]
	}
	acc := s0 + s1 + s2 + s3
	for len(b) >= 4 {
		acc += uint64(binary.LittleEndian.Uint32(b))
		b = b[4:]
	}
	if len(b) >= 2 {
		acc += uint64(binary.LittleEndian.Uint16(b))
		b = b[2:]
	}
	if len(b) == 1 {
		acc += uint64(b[0])
	}
	acc = acc&0xffffffff + acc>>32
	acc = acc&0xffff + acc>>16
	acc = acc&0xffff + acc>>16
	acc = acc&0xffff + acc>>16
	swapped := (uint32(acc)&0xff)<<8 | uint32(acc)>>8
	return sum + swapped
}
