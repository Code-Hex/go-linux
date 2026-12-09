package kernel_test

import (
	"errors"
	"io/fs"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"

	"github.com/goccy/go-linux/internal/kernel"
)

// Each kernel reserves several gigabytes of address space for its
// memory. Where the operating system hands address space out from the
// bottom up, a hundred of them reach the addresses of the Go heap,
// where the race detector takes every address for the heap's: the
// kernels' memories must be kept out of there.
func TestManyLiveKernelsUnderTheRaceDetector(t *testing.T) {
	if !raceDetector {
		t.Skip("only the race detector cares where a kernel's memory lies")
	}
	const count = 110
	kernels := make([]*kernel.Kernel, 0, count)
	defer func() {
		for _, k := range kernels {
			if err := k.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	for range count {
		// New copies the kernel image into the memory, from Go code
		// the race detector instruments.
		k, err := kernel.New(kernel.Config{MemoryBytes: 128 << 20})
		if err != nil {
			t.Fatal(err)
		}
		kernels = append(kernels, k)
	}
	// The heap grows on beside them: it needs the addresses the race
	// detector keeps for it, and what it then spans must be its own.
	ballast := make([][]byte, 0, 16)
	for range cap(ballast) {
		ballast = append(ballast, make([]byte, 64<<20))
	}
	k, err := kernel.New(kernel.Config{MemoryBytes: 128 << 20})
	if err != nil {
		t.Fatal(err)
	}
	kernels = append(kernels, k)
	runtime.KeepAlive(ballast)
}

// A process that makes kernels faster than the garbage collector finds
// the old ones must not run out of address space: Close gives a
// kernel's reservation back.
func TestClosedKernelsGiveTheirAddressSpaceBack(t *testing.T) {
	if raceDetector || testing.Short() {
		t.Skip("makes more kernels than the address space holds, which takes seconds")
	}
	// Nothing but Close frees a reservation while the collector is off.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	if before, ok := addressSpace(t); ok {
		// Where the process's address space can be read (Linux), it
		// is: a kernel that keeps its reservation (4 GiB and more) after
		// Close shows in it at once, whatever the address space holds
		// (256 TiB of 64-bit ARM's, 128 TiB of x86-64's).
		const count = 50
		for range count {
			k, err := kernel.New(kernel.Config{MemoryBytes: 128 << 20})
			if err != nil {
				t.Fatal(err)
			}
			if err := k.Close(); err != nil {
				t.Fatal(err)
			}
		}
		after, _ := addressSpace(t)
		// A GiB a kernel at most, a fourth of a reservation that stays.
		if grown := int64(after) - int64(before); grown > count<<30 {
			t.Errorf("the address space grew by %d GiB over %d kernels made and closed", grown>>30, count)
		}
		return
	}
	// Elsewhere it runs out: the address space of a 64-bit host (128
	// TiB at most for a process there) holds fewer reservations of 8 GiB
	// than this.
	for range 17000 {
		k, err := kernel.New(kernel.Config{MemoryBytes: 128 << 20})
		if err != nil {
			t.Fatal(err)
		}
		if err := k.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// addressSpace is the size of this process's address space, as Linux's
// /proc/self/status says it (VmSize, in kB), and false where there is
// no such file.
func addressSpace(t *testing.T) (uint64, bool) {
	t.Helper()
	status, err := os.ReadFile("/proc/self/status")
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false
	}
	if err != nil {
		t.Fatal(err)
	}
	// The file is the kernel's text, a field to a line: "VmSize:", then
	// the number and its unit.
	for line := range strings.Lines(string(status)) {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[0] != "VmSize:" {
			continue
		}
		kB, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil || fields[2] != "kB" {
			t.Fatalf("/proc/self/status: %q", line)
		}
		return kB << 10, true
	}
	t.Fatal("/proc/self/status has no VmSize")
	return 0, false
}
