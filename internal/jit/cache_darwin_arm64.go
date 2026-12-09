package jit

// cacheLines gives the line sizes to clean and invalidate by. macOS
// traps reads of CTR_EL0, which states them, so this uses the smallest
// line the architecture allows: more operations than needed, never too
// few.
func cacheLines() (dline, iline uintptr) { return 16, 16 }
