//go:build (darwin || linux) && arm64

package jit

import (
	"errors"
	"sync"
	"syscall"
	"unsafe"
)

// Code lives in address ranges taken from chunks reserved inaccessible,
// made read-write while the code is copied in and the caches are
// cleaned and invalidated for it, read-execute after, and inaccessible
// again (its pages given back) when it is freed. A range is fresh
// address space as long as there is some (maxCodeAddressSpace): no CPU
// can then hold instructions fetched from it before the code was
// written (a page that is not executable is not fetched from, even
// speculatively), so a call needs no instruction barrier. Past that,
// code goes to ranges freed code held, and a CPU may still hold what it
// fetched there: every call of such code runs an instruction barrier
// first (Code.recycled, enterSync).

// codeChunk is the size of the address ranges reserved for code at a
// time.
const codeChunk = 64 << 20

// maxCodeAddressSpace bounds the fresh address space all code of the
// process takes: well inside the smallest user address space of arm64
// Linux (39 bits, 512 GiB), so that the Go heap never runs out of it.
var maxCodeAddressSpace uint64 = 64 << 30

var errCodeAddressSpace = errors.New("jit: the address space for code is used up")

var arena struct {
	sync.Mutex
	// rest is what is left of the current chunk.
	rest     []byte
	reserved uint64
	// freed holds the ranges of freed code, by size, inaccessible.
	freed map[int][][]byte
}

// allocCode takes size bytes (a multiple of the page size) of
// inaccessible address space: fresh, or, once there is no more, a range
// freed code held (recycled).
func allocCode(size int) (mem []byte, recycled bool, err error) {
	arena.Lock()
	defer arena.Unlock()
	if size > len(arena.rest) {
		n := max(codeChunk, size)
		if arena.reserved+uint64(n) > maxCodeAddressSpace {
			mem, ok := takeFreed(size)
			if !ok {
				return nil, false, errCodeAddressSpace
			}
			return mem, true, nil
		}
		chunk, err := mapOutsideRace(n, syscall.PROT_NONE)
		if err != nil {
			return nil, false, err
		}
		arena.reserved += uint64(n)
		arena.rest = chunk
	}
	mem = arena.rest[:size:size]
	arena.rest = arena.rest[size:]
	return mem, false, nil
}

// takeFreed takes a freed range of size bytes, or the start of a larger
// one, whose rest stays free.
func takeFreed(size int) ([]byte, bool) {
	from := size
	if len(arena.freed[size]) == 0 {
		from = 0
		for n, ranges := range arena.freed {
			if n > size && len(ranges) > 0 && (from == 0 || n < from) {
				from = n
			}
		}
		if from == 0 {
			return nil, false
		}
	}
	ranges := arena.freed[from]
	r := ranges[len(ranges)-1]
	arena.freed[from] = ranges[:len(ranges)-1]
	if rest := r[size:]; len(rest) > 0 {
		arena.freed[len(rest)] = append(arena.freed[len(rest)], rest[:len(rest):len(rest)])
	}
	return r[:size:size], true
}

// discardCode makes freed code inaccessible and gives its pages back,
// keeping the addresses reserved (a fixed mapping of fresh inaccessible
// pages over it) for code to come once the fresh ones are used up.
func discardCode(mem []byte) {
	addr := uintptr(unsafe.Pointer(unsafe.SliceData(mem)))
	_, _, errno := syscall.Syscall6(syscall.SYS_MMAP, addr, uintptr(len(mem)), syscall.PROT_NONE,
		syscall.MAP_PRIVATE|syscall.MAP_ANON|syscall.MAP_FIXED, ^uintptr(0), 0)
	if errno != 0 {
		// The pages stay, but nothing can reach them; pages that keep
		// their protection are not used again.
		if err := syscall.Mprotect(mem, syscall.PROT_NONE); err != nil {
			return
		}
	}
	arena.Lock()
	defer arena.Unlock()
	if arena.freed == nil {
		arena.freed = map[int][][]byte{}
	}
	arena.freed[len(mem)] = append(arena.freed[len(mem)], mem)
}

// Under the race detector the Go heap lives in [raceHeapStart,
// raceHeapEnd), and instrumented code that touches a mapping of ours
// there (the copy of the code into it) looks up shadow memory that
// exists only for the heap's pages; the mapping would also stand in the
// heap's way.
const (
	raceHeapStart = 0x00c000000000
	raceHeapEnd   = 0x00e000000000
)

// mapOutsideRace maps size bytes of private memory with protection
// prot, outside the race detector's heap window when it runs.
func mapOutsideRace(size, prot int) ([]byte, error) {
	var kept [][]byte
	defer func() {
		for _, m := range kept {
			// A mapping that cannot be given back stays reserved,
			// unused: it costs address space only.
			syscall.Munmap(m) //nolint:errcheck // see above
		}
	}()
	for {
		mem, err := syscall.Mmap(-1, 0, size, prot, syscall.MAP_PRIVATE|syscall.MAP_ANON)
		if err != nil {
			return nil, err
		}
		start := uintptr(unsafe.Pointer(unsafe.SliceData(mem)))
		if !raceEnabled || start >= raceHeapEnd || start+uintptr(size) <= raceHeapStart {
			return mem, nil
		}
		// Keep it until one lands elsewhere, so that the kernel does
		// not hand the same range back. These were never code: they
		// may be unmapped.
		kept = append(kept, mem)
	}
}
