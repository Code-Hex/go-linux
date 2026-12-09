package jit

// readCTR reads CTR_EL0, which Linux lets user space read (or emulates,
// giving the smallest lines of all CPUs).
func readCTR() uint64

// cacheLines gives the smallest data and instruction cache lines, from
// CTR_EL0: DminLine (bits 19:16) and IminLine (bits 3:0) are log2 of
// the line in 4-byte words.
func cacheLines() (dline, iline uintptr) {
	ctr := readCTR()
	return 4 << ((ctr >> 16) & 0xf), 4 << (ctr & 0xf)
}
