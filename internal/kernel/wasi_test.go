package kernel

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
	"time"
)

// newKernel is a kernel that is never run: a test calls its imports
// itself, with arguments it lays out in the kernel's memory. It is
// closed when the test ends.
func newKernel(t *testing.T, cfg Config) *Kernel {
	t.Helper()
	if cfg.MemoryBytes == 0 {
		cfg.MemoryBytes = 128 << 20
	}
	k, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := k.Close(); err != nil {
			t.Error(err)
		}
	})
	return k
}

// scratch lays out an import's arguments in the last megabyte of a
// kernel's memory, which a kernel that never ran does not use.
type scratch struct {
	mem  []byte
	next uint32
}

func newScratch(k *Kernel) *scratch {
	return &scratch{mem: k.mod.Memory, next: uint32(len(k.mod.Memory) - 1<<20)}
}

// alloc is room for n bytes, zeroed.
func (s *scratch) alloc(n int) uint32 {
	addr := s.next
	clear(s.mem[addr : addr+uint32(n)])
	s.next += uint32(n+7) &^ 7
	return addr
}

// put copies b in and returns its address.
func (s *scratch) put(b []byte) uint32 {
	addr := s.alloc(len(b))
	copy(s.mem[addr:], b)
	return addr
}

// iovecs is an iovec array of the buffers.
func (s *scratch) iovecs(bufs ...uint32) uint32 {
	addr := s.alloc(8 * len(bufs) / 2)
	for i := 0; i < len(bufs); i += 2 {
		binary.LittleEndian.PutUint32(s.mem[addr+4*uint32(i):], bufs[i])
		binary.LittleEndian.PutUint32(s.mem[addr+4*uint32(i)+4:], bufs[i+1])
	}
	return addr
}

func (s *scratch) u32(addr uint32) uint32 { return binary.LittleEndian.Uint32(s.mem[addr:]) }

// unwinds reports whether f unwinds the kernel's stack, as an import
// does once the kernel has ended.
func unwinds(f func()) (dropped bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(stackDropped); !ok {
				panic(r)
			}
			dropped = true
		}
	}()
	f()
	return false
}

// The console is descriptors 1 and 2: what goes to 1 reaches the
// Console, empty buffers included as nothing; any other descriptor is
// refused.
func TestConsoleWritesGoToStdout(t *testing.T) {
	var console bytes.Buffer
	k := newKernel(t, Config{Console: &console})
	w, s := k.wasi, newScratch(k)
	hello, empty, world := s.put([]byte("hello, ")), s.alloc(0), s.put([]byte("world"))
	iovs := s.iovecs(hello, 7, empty, 0, world, 5)
	written := s.alloc(4)
	if errno := w.Fd_write(k.mod, fdStdout, int32(iovs), 3, int32(written)); errno != errnoSuccess || s.u32(written) != 12 {
		t.Fatalf("write to stdout: errno %d, %d bytes written; want success and 12", errno, s.u32(written))
	}
	if console.String() != "hello, world" {
		t.Errorf("the console got %q, want %q", console.String(), "hello, world")
	}
	for _, fd := range []int32{fdStdin, fdPreopen, 9} {
		if errno := w.Fd_write(k.mod, fd, int32(iovs), 3, int32(written)); errno != errnoBadf {
			t.Errorf("write to descriptor %d: errno %d, want EBADF", fd, errno)
		}
	}
}

// What the kernel writes to descriptor 2 is its panic text, of which
// the last panicTextLimit bytes are reported when it exits with the
// panic code.
func TestPanicTextIsTheLastBytesWrittenToStderr(t *testing.T) {
	k := newKernel(t, Config{})
	w, s := k.wasi, newScratch(k)
	text := strings.Repeat("early lines ", 400) + "Kernel panic - not syncing: the end"
	buf := s.put([]byte(text))
	written := s.alloc(4)
	if errno := w.Fd_write(k.mod, fdStderr, int32(s.iovecs(buf, uint32(len(text)))), 1, int32(written)); errno != errnoSuccess {
		t.Fatalf("write to stderr: errno %d", errno)
	}
	if !unwinds(func() { w.Proc_exit(k.mod, exitPanic) }) {
		t.Fatal("Proc_exit returned")
	}
	if k.result.Kind != ExitPanic || k.result.Code != exitPanic || k.result.Message != text[len(text)-panicTextLimit:] {
		t.Errorf("result %v, code %d, a message of %d bytes ending %q; want a panic with the last %d bytes",
			k.result.Kind, k.result.Code, len(k.result.Message), k.result.Message[max(0, len(k.result.Message)-20):], panicTextLimit)
	}
}

// Console input is read once queued; before that the read would block,
// which the kernel is told as EAGAIN. A read into no buffers reads
// nothing and succeeds.
func TestConsoleInputIsReadOnceQueued(t *testing.T) {
	k := newKernel(t, Config{})
	w, s := k.wasi, newScratch(k)
	buf := s.alloc(8)
	iovs := s.iovecs(buf, 8)
	read := s.alloc(4)
	if errno := w.Fd_read(k.mod, fdStdin, int32(iovs), 1, int32(read)); errno != errnoAgain {
		t.Fatalf("read of stdin without input: errno %d, want EAGAIN", errno)
	}
	if errno := w.Fd_read(k.mod, fdStdin, int32(iovs), 0, int32(read)); errno != errnoSuccess || s.u32(read) != 0 {
		t.Errorf("read of stdin into no buffers: errno %d, %d bytes; want success and none", errno, s.u32(read))
	}
	k.Input([]byte("ls\n"))
	if errno := w.Fd_read(k.mod, fdStdin, int32(iovs), 1, int32(read)); errno != errnoSuccess || s.u32(read) != 3 || string(s.mem[buf:buf+3]) != "ls\n" {
		t.Errorf("read of stdin: errno %d, %d bytes %q; want %q", errno, s.u32(read), s.mem[buf:buf+3], "ls\n")
	}
}

// The preopened directory holds the initramfs alone, read-only: it
// opens by its name however the path starts, reads in order across
// buffers, and is the only file there.
func TestPreopenedDirectoryHoldsTheInitramfs(t *testing.T) {
	initrd := []byte("070701 an initramfs for the test")
	k := newKernel(t, Config{Initrd: initrd})
	w, s := k.wasi, newScratch(k)
	prestat := s.alloc(8)
	if errno := w.Fd_prestat_get(k.mod, fdPreopen, int32(prestat)); errno != errnoSuccess || s.u32(prestat) != 0 || s.u32(prestat+4) != 1 {
		t.Errorf("prestat of the preopened directory: errno %d, tag %d, name length %d", errno, s.u32(prestat), s.u32(prestat+4))
	}
	if errno := w.Fd_prestat_get(k.mod, fdPreopen+1, int32(prestat)); errno != errnoBadf {
		t.Errorf("prestat of descriptor %d: errno %d, want EBADF", fdPreopen+1, errno)
	}

	opened := s.alloc(4)
	open := func(dirfd int32, path string, oflags int32) (int32, int32) {
		p := s.put([]byte(path))
		errno := w.Path_open(k.mod, dirfd, 0, int32(p), int32(len(path)), oflags, 0, 0, 0, int32(opened))
		return errno, int32(s.u32(opened))
	}
	first, fd := open(fdPreopen, "initrd", 0)
	if first != errnoSuccess || fd != fdPreopen+1 {
		t.Fatalf("open initrd: errno %d, descriptor %d", first, fd)
	}
	for _, path := range []string{"/initrd", "./initrd", "//.///./initrd"} {
		if errno, other := open(fdPreopen, path, 0); errno != errnoSuccess || other == fd {
			t.Errorf("open %q: errno %d, descriptor %d; want a descriptor of its own", path, errno, other)
		}
	}
	for _, c := range []struct {
		dirfd  int32
		path   string
		oflags int32
		want   int32
	}{
		{fdPreopen, "vmlinux", 0, errnoNoent},
		{fdPreopen, "initrd", oflagsCreat, errnoRofs},
		{fdPreopen, "initrd", oflagsTrunc, errnoRofs},
		{fdPreopen, "initrd", oflagsDirectory, errnoNotdir},
		{fdStdout, "initrd", 0, errnoNotdir},
		{fd, "initrd", 0, errnoNotdir},
		{42, "initrd", 0, errnoBadf},
	} {
		if errno, _ := open(c.dirfd, c.path, c.oflags); errno != c.want {
			t.Errorf("open %q in descriptor %d with flags %d: errno %d, want %d", c.path, c.dirfd, c.oflags, errno, c.want)
		}
	}

	// Two buffers of 8 bytes, then the rest of the file into one of 64.
	a, b, rest := s.alloc(8), s.alloc(8), s.alloc(64)
	read := s.alloc(4)
	if errno := w.Fd_read(k.mod, fd, int32(s.iovecs(a, 8, b, 8)), 2, int32(read)); errno != errnoSuccess || s.u32(read) != 16 {
		t.Fatalf("read the initramfs: errno %d, %d bytes", errno, s.u32(read))
	}
	if errno := w.Fd_read(k.mod, fd, int32(s.iovecs(rest, 64, b, 8)), 2, int32(read)); errno != errnoSuccess || s.u32(read) != uint32(len(initrd)-16) {
		t.Fatalf("read the rest of the initramfs: errno %d, %d bytes", errno, s.u32(read))
	}
	got := append(append(append([]byte(nil), s.mem[a:a+8]...), s.mem[b:b+8]...), s.mem[rest:rest+uint32(len(initrd)-16)]...)
	if !bytes.Equal(got, initrd) {
		t.Errorf("read %q, want %q", got, initrd)
	}

	stat := s.alloc(64)
	for _, c := range []struct {
		fd             int32
		filetype, size uint64
	}{
		{fdStdin, filetypeCharacterDevice, 0},
		{fdStderr, filetypeCharacterDevice, 0},
		{fdPreopen, filetypeDirectory, 0},
		{fd, filetypeRegularFile, uint64(len(initrd))},
	} {
		if errno := w.Fd_filestat_get(k.mod, c.fd, int32(stat)); errno != errnoSuccess || uint64(s.mem[stat+16]) != c.filetype || binary.LittleEndian.Uint64(s.mem[stat+32:]) != c.size {
			t.Errorf("stat of descriptor %d: errno %d, type %d, size %d; want type %d, size %d",
				c.fd, errno, s.mem[stat+16], binary.LittleEndian.Uint64(s.mem[stat+32:]), c.filetype, c.size)
		}
	}

	if errno := w.Fd_close(k.mod, fd); errno != errnoSuccess {
		t.Errorf("close: errno %d", errno)
	}
	if errno := w.Fd_close(k.mod, fd); errno != errnoBadf {
		t.Errorf("second close: errno %d, want EBADF", errno)
	}
	if errno := w.Fd_read(k.mod, fd, int32(s.iovecs(a, 8)), 1, int32(read)); errno != errnoBadf {
		t.Errorf("read of a closed descriptor: errno %d, want EBADF", errno)
	}
	if errno := w.Fd_filestat_get(k.mod, fd, int32(stat)); errno != errnoBadf {
		t.Errorf("stat of a closed descriptor: errno %d, want EBADF", errno)
	}
	// The lowest free descriptor is used again.
	if errno, again := open(fdPreopen, "initrd", 0); errno != errnoSuccess || again != fd {
		t.Errorf("open after close: errno %d, descriptor %d; want %d", errno, again, fd)
	}
}

// subscriptions lays out the subscriptions of a poll_oneoff, clocks
// with absolute deadlines.
func (s *scratch) subscriptions(subs ...subscription) uint32 {
	addr := s.alloc(48 * len(subs))
	for i, sub := range subs {
		b := s.mem[addr+48*uint32(i):]
		binary.LittleEndian.PutUint64(b, sub.userdata)
		b[8] = sub.tag
		if sub.tag == eventClock {
			binary.LittleEndian.PutUint32(b[16:], sub.clock)
			binary.LittleEndian.PutUint64(b[24:], sub.deadline)
			binary.LittleEndian.PutUint16(b[40:], subclockAbstime)
		} else {
			binary.LittleEndian.PutUint32(b[16:], uint32(sub.fd))
		}
	}
	return addr
}

// poll_oneoff reports the subscriptions that are ready without waiting:
// a clock past its absolute deadline, console input queued, the
// console's descriptors for writing, an open file for reading with what
// is left of it; a descriptor that is not open is an event with EBADF.
func TestPollReportsWhatIsReady(t *testing.T) {
	k := newKernel(t, Config{Initrd: make([]byte, 100)})
	w, s := k.wasi, newScratch(k)
	opened, name := s.alloc(4), s.put([]byte("initrd"))
	if errno := w.Path_open(k.mod, fdPreopen, 0, int32(name), 6, 0, 0, 0, 0, int32(opened)); errno != errnoSuccess {
		t.Fatalf("open initrd: errno %d", errno)
	}
	file := int32(s.u32(opened))
	k.Input([]byte("abc"))
	in := s.subscriptions(
		subscription{userdata: 1, tag: eventClock, clock: 1, deadline: 1},
		subscription{userdata: 2, tag: eventFdRead, fd: fdStdin},
		subscription{userdata: 3, tag: eventFdWrite, fd: fdStdout},
		subscription{userdata: 4, tag: eventFdRead, fd: file},
		subscription{userdata: 5, tag: eventFdRead, fd: 77},
		subscription{userdata: 6, tag: eventClock, clock: 1, deadline: 1 << 62},
	)
	out, nevents := s.alloc(32*6), s.alloc(4)
	if errno := w.Poll_oneoff(k.mod, int32(in), int32(out), 6, int32(nevents)); errno != errnoSuccess {
		t.Fatalf("poll: errno %d", errno)
	}
	type event struct {
		userdata, nbytes uint64
		errno            uint16
		tag              byte
	}
	var got []event
	for i := range s.u32(nevents) {
		b := s.mem[out+32*i:]
		got = append(got, event{binary.LittleEndian.Uint64(b), binary.LittleEndian.Uint64(b[16:]), binary.LittleEndian.Uint16(b[8:]), b[10]})
	}
	want := []event{
		{1, 0, errnoSuccess, eventClock},
		{2, 3, errnoSuccess, eventFdRead},
		{3, 0, errnoSuccess, eventFdWrite},
		{4, 100, errnoSuccess, eventFdRead},
		{5, 0, errnoBadf, eventFdRead},
	}
	if len(got) != len(want) {
		t.Fatalf("events %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	if errno := w.Poll_oneoff(k.mod, int32(in), int32(out), 0, int32(nevents)); errno != errnoInval {
		t.Errorf("poll of no subscriptions: errno %d, want EINVAL", errno)
	}
}

// The clocks the kernel reads are the realtime, monotonic and CPU time
// clocks; another id is refused.
func TestClockReadsTheKnownClocks(t *testing.T) {
	k := newKernel(t, Config{})
	w, s := k.wasi, newScratch(k)
	out := s.alloc(8)
	before := uint64(time.Now().UnixNano())
	if errno := w.Clock_time_get(k.mod, clockRealtime, 0, int32(out)); errno != errnoSuccess {
		t.Fatalf("realtime: errno %d", errno)
	}
	if got := binary.LittleEndian.Uint64(s.mem[out:]); got < before {
		t.Errorf("realtime %d is before the host's %d", got, before)
	}
	if errno := w.Clock_time_get(k.mod, clockThreadCPUTime+1, 0, int32(out)); errno != errnoInval {
		t.Errorf("clock %d: errno %d, want EINVAL", clockThreadCPUTime+1, errno)
	}
}

// Once the kernel has ended, the imports it makes from its loops (the
// clock, the yield, the idle wait) unwind its stack instead of running
// on.
func TestImportsUnwindAnEndedKernel(t *testing.T) {
	k := newKernel(t, Config{})
	w, s := k.wasi, newScratch(k)
	if errno := w.Sched_yield(k.mod); errno != errnoSuccess {
		t.Fatalf("yield of a live kernel: errno %d", errno)
	}
	k.exit(Result{Kind: ExitStopped})
	out := s.alloc(8)
	sub := s.subscriptions(subscription{tag: eventClock, clock: 1, deadline: 1})
	for name, call := range map[string]func(){
		"sched_yield":    func() { w.Sched_yield(k.mod) },
		"clock_time_get": func() { w.Clock_time_get(k.mod, 1, 0, int32(out)) },
		"poll_oneoff":    func() { w.Poll_oneoff(k.mod, int32(sub), int32(out), 1, int32(out)) },
	} {
		if !unwinds(call) {
			t.Errorf("%s returned in an ended kernel", name)
		}
	}
	if k.fault != nil {
		t.Errorf("the unwinding recorded a fault: %v", k.fault)
	}
}
