package kernel

import (
	"crypto/rand"
	"encoding/binary"
	"runtime"
	"time"

	"github.com/goccy/linuxwasm2go/base"
)

// WASI preview 1 errno values the kernel's wrappers understand.
const (
	errnoSuccess = 0
	errnoAgain   = 6
	errnoBadf    = 8
	errnoInval   = 28
	errnoNoent   = 44
	errnoNotdir  = 54
	errnoRofs    = 69
)

const (
	clockRealtime      = 0
	clockThreadCPUTime = 3

	eventClock   = 0
	eventFdRead  = 1
	eventFdWrite = 2

	subclockAbstime = 1

	filetypeCharacterDevice = 2
	filetypeDirectory       = 3
	filetypeRegularFile     = 4

	oflagsCreat     = 1
	oflagsDirectory = 2
	oflagsTrunc     = 8

	exitPanic = 253

	fdStdin   = 0
	fdStdout  = 1
	fdStderr  = 2
	fdPreopen = 3

	initrdName = "initrd"

	panicTextLimit = 4096
)

// openFile is a file of the preopened directory opened by the kernel.
type openFile struct {
	data []byte
	pos  int
}

// wasi is the WASI preview 1 subset the kernel imports: clocks, boot
// entropy, the console on descriptors 0 to 2, the idle wait, and a
// read-only preopened directory holding the initramfs as "initrd".
type wasi struct {
	k     *Kernel
	args  [][]byte
	files map[int32]*openFile
	// panicText is what the kernel wrote to descriptor 2: its panic
	// message, reported with the exit.
	panicText []byte
}

func newWASI(k *Kernel) *wasi {
	return &wasi{
		k:     k,
		args:  [][]byte{[]byte("vmlinux\x00"), []byte(k.cfg.Cmdline + "\x00")},
		files: map[int32]*openFile{},
	}
}

func (w *wasi) clockNs(id uint32) uint64 {
	if id == clockRealtime {
		return uint64(time.Now().UnixNano())
	}
	return w.k.monotonicNs()
}

func (w *wasi) stdinQueued() int {
	w.k.inputMu.Lock()
	defer w.k.inputMu.Unlock()
	return len(w.k.input)
}

func (w *wasi) readStdin(dst []byte) int {
	w.k.inputMu.Lock()
	defer w.k.inputMu.Unlock()
	n := copy(dst, w.k.input)
	w.k.input = w.k.input[n:]
	return n
}

func (w *wasi) Args_sizes_get(m *base.Module, argc, size int32) int32 {
	mem := m.Memory
	total := 0
	for _, a := range w.args {
		total += len(a)
	}
	binary.LittleEndian.PutUint32(mem[uint32(argc):], uint32(len(w.args)))
	binary.LittleEndian.PutUint32(mem[uint32(size):], uint32(total))
	return errnoSuccess
}

func (w *wasi) Args_get(m *base.Module, argv, buf int32) int32 {
	mem := m.Memory
	p := uint32(buf)
	for i, a := range w.args {
		binary.LittleEndian.PutUint32(mem[uint32(argv)+4*uint32(i):], p)
		copy(mem[p:], a)
		p += uint32(len(a))
	}
	return errnoSuccess
}

// Clock_time_get is also where a stopped kernel leaves a long stay in
// kernel code: the kernel reads the clock at the end of every slice of
// user code and from the reschedule points of its own loops.
func (w *wasi) Clock_time_get(m *base.Module, id int32, _ int64, out int32) int32 {
	if w.k.exited() {
		panic(stackDropped{})
	}
	if uint32(id) > clockThreadCPUTime {
		return errnoInval
	}
	binary.LittleEndian.PutUint64(m.Memory[uint32(out):], w.clockNs(uint32(id)))
	if id != clockRealtime {
		// The kernel reads the monotonic clock right before it looks
		// at its interrupt word.
		w.k.deliverIRQs()
	}
	return errnoSuccess
}

func (w *wasi) Random_get(m *base.Module, buf, n int32) int32 {
	p := uint32(buf)
	if _, err := rand.Read(m.Memory[p : p+uint32(n)]); err != nil {
		panic(err)
	}
	return errnoSuccess
}

// iovec returns the i-th buffer of an iovec array.
func iovec(mem []byte, iovs int32, i int32) []byte {
	b := uint32(iovs) + 8*uint32(i)
	p := binary.LittleEndian.Uint32(mem[b:])
	n := binary.LittleEndian.Uint32(mem[b+4:])
	return mem[p : p+n]
}

func (w *wasi) Fd_write(m *base.Module, fd, iovs, n, nwritten int32) int32 {
	if fd != fdStdout && fd != fdStderr {
		return errnoBadf
	}
	mem := m.Memory
	total := 0
	for i := int32(0); i < n; i++ {
		buf := iovec(mem, iovs, i)
		if len(buf) == 0 {
			continue
		}
		if fd == fdStdout {
			// The console writer's own failure is not the guest's: the
			// kernel has no use for an errno on its console.
			w.k.cfg.Console.Write(buf) //nolint:errcheck // see above
		} else {
			w.panicText = append(w.panicText, buf...)
			if over := len(w.panicText) - panicTextLimit; over > 0 {
				w.panicText = w.panicText[over:]
			}
		}
		total += len(buf)
	}
	binary.LittleEndian.PutUint32(mem[uint32(nwritten):], uint32(total))
	return errnoSuccess
}

func (w *wasi) Fd_read(m *base.Module, fd, iovs, n, nread int32) int32 {
	mem := m.Memory
	total := 0
	switch fd {
	case fdStdin:
		for i := int32(0); i < n; i++ {
			buf := iovec(mem, iovs, i)
			got := w.readStdin(buf)
			total += got
			if got < len(buf) {
				break
			}
		}
		if total == 0 && n != 0 {
			return errnoAgain
		}
	default:
		f, ok := w.files[fd]
		if !ok {
			return errnoBadf
		}
		for i := int32(0); i < n; i++ {
			buf := iovec(mem, iovs, i)
			got := copy(buf, f.data[f.pos:])
			f.pos += got
			total += got
			if got < len(buf) {
				break
			}
		}
	}
	binary.LittleEndian.PutUint32(mem[uint32(nread):], uint32(total))
	return errnoSuccess
}

func (w *wasi) Fd_close(_ *base.Module, fd int32) int32 {
	if _, ok := w.files[fd]; !ok {
		return errnoBadf
	}
	delete(w.files, fd)
	return errnoSuccess
}

func (w *wasi) Fd_filestat_get(m *base.Module, fd, buf int32) int32 {
	var filetype byte
	var size uint64
	switch fd {
	case fdStdin, fdStdout, fdStderr:
		filetype = filetypeCharacterDevice
	case fdPreopen:
		filetype = filetypeDirectory
	default:
		f, ok := w.files[fd]
		if !ok {
			return errnoBadf
		}
		filetype = filetypeRegularFile
		size = uint64(len(f.data))
	}
	stat := m.Memory[uint32(buf) : uint32(buf)+64]
	clear(stat)
	stat[16] = filetype
	binary.LittleEndian.PutUint64(stat[24:], 1)
	binary.LittleEndian.PutUint64(stat[32:], size)
	return errnoSuccess
}

func (w *wasi) Fd_prestat_get(m *base.Module, fd, buf int32) int32 {
	if fd != fdPreopen {
		return errnoBadf
	}
	mem := m.Memory
	binary.LittleEndian.PutUint32(mem[uint32(buf):], 0) // tag 0: directory
	binary.LittleEndian.PutUint32(mem[uint32(buf)+4:], 1)
	return errnoSuccess
}

func (w *wasi) Path_open(m *base.Module, dirfd, _, path, pathLen, oflags int32, _, _ int64, _, opened int32) int32 {
	if dirfd != fdPreopen {
		if dirfd == fdStdin || dirfd == fdStdout || dirfd == fdStderr {
			return errnoNotdir
		}
		if _, ok := w.files[dirfd]; ok {
			return errnoNotdir
		}
		return errnoBadf
	}
	if oflags&(oflagsCreat|oflagsTrunc) != 0 {
		return errnoRofs
	}
	mem := m.Memory
	name := mem[uint32(path) : uint32(path)+uint32(pathLen)]
	// The preopened directory is flat: a leading "./" or "/" run names
	// the directory itself.
	for len(name) > 0 {
		if name[0] == '/' {
			name = name[1:]
		} else if len(name) >= 2 && name[0] == '.' && name[1] == '/' {
			name = name[2:]
		} else {
			break
		}
	}
	if string(name) != initrdName {
		return errnoNoent
	}
	if oflags&oflagsDirectory != 0 {
		return errnoNotdir
	}
	fd := int32(fdPreopen + 1)
	for {
		if _, used := w.files[fd]; !used {
			break
		}
		fd++
	}
	w.files[fd] = &openFile{data: w.k.cfg.Initrd}
	binary.LittleEndian.PutUint32(mem[uint32(opened):], uint32(fd))
	return errnoSuccess
}

type subscription struct {
	userdata uint64
	tag      byte
	deadline uint64 // clock subscriptions: absolute, on clock
	clock    uint32
	fd       int32
}

type pollEvent struct {
	userdata uint64
	errno    uint16
	tag      byte
	nbytes   uint64
}

func (w *wasi) subscriptions(mem []byte, in, n int32) []subscription {
	subs := make([]subscription, 0, n)
	for i := int32(0); i < n; i++ {
		b := mem[uint32(in)+48*uint32(i):]
		s := subscription{userdata: binary.LittleEndian.Uint64(b), tag: b[8]}
		if s.tag == eventClock {
			s.clock = binary.LittleEndian.Uint32(b[16:])
			timeout := binary.LittleEndian.Uint64(b[24:])
			if binary.LittleEndian.Uint16(b[40:])&subclockAbstime != 0 {
				s.deadline = timeout
			} else {
				s.deadline = w.clockNs(s.clock) + timeout
			}
		} else {
			s.fd = int32(binary.LittleEndian.Uint32(b[16:]))
		}
		subs = append(subs, s)
	}
	return subs
}

// ready returns the events of the subscriptions that are ready now.
func (w *wasi) ready(subs []subscription) []pollEvent {
	var events []pollEvent
	for _, s := range subs {
		ev := pollEvent{userdata: s.userdata, tag: s.tag}
		if s.tag == eventClock {
			if w.clockNs(s.clock) >= s.deadline {
				events = append(events, ev)
			}
			continue
		}
		file, isFile := w.files[s.fd]
		switch {
		case s.tag == eventFdRead && s.fd == fdStdin:
			queued := w.stdinQueued()
			if queued == 0 {
				continue
			}
			ev.nbytes = uint64(queued)
		case s.tag == eventFdRead && isFile:
			ev.nbytes = uint64(len(file.data) - file.pos)
		case s.tag == eventFdWrite && (s.fd == fdStdout || s.fd == fdStderr || isFile):
		default:
			ev.errno = errnoBadf
		}
		events = append(events, ev)
	}
	return events
}

func writeEvents(mem []byte, out, nevents int32, events []pollEvent) {
	for i, ev := range events {
		b := mem[uint32(out)+32*uint32(i) : uint32(out)+32*uint32(i)+32]
		clear(b)
		binary.LittleEndian.PutUint64(b, ev.userdata)
		binary.LittleEndian.PutUint16(b[8:], ev.errno)
		b[10] = ev.tag
		binary.LittleEndian.PutUint64(b[16:], ev.nbytes)
	}
	binary.LittleEndian.PutUint32(mem[uint32(nevents):], uint32(len(events)))
}

// Poll_oneoff is the kernel's idle wait: it blocks until a subscription
// is ready, console input arrives or the kernel is stopped. A wake-up
// may report no event at all.
func (w *wasi) Poll_oneoff(m *base.Module, in, out, nsubs, nevents int32) int32 {
	if w.k.exited() {
		panic(stackDropped{})
	}
	if nsubs == 0 {
		return errnoInval
	}
	mem := m.Memory
	subs := w.subscriptions(mem, in, nsubs)
	if now := w.ready(subs); len(now) > 0 {
		writeEvents(mem, out, nevents, now)
		return errnoSuccess
	}
	// The earliest clock subscription bounds the wait; without one the
	// wait ends only with a wake-up.
	var timeout <-chan time.Time
	earliest, bounded := time.Duration(0), false
	for _, s := range subs {
		if s.tag != eventClock {
			continue
		}
		wait := time.Duration(s.deadline - w.clockNs(s.clock))
		if !bounded || wait < earliest {
			earliest, bounded = wait, true
		}
	}
	if bounded {
		timer := time.NewTimer(earliest)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case <-timeout:
	case <-w.k.wake:
	case <-w.k.done:
		panic(stackDropped{})
	}
	w.k.deliverIRQs()
	writeEvents(mem, out, nevents, w.ready(subs))
	return errnoSuccess
}

// Sched_yield lets the host run while guest user code is busy.
func (w *wasi) Sched_yield(_ *base.Module) int32 {
	if w.k.exited() {
		panic(stackDropped{})
	}
	runtime.Gosched()
	w.k.deliverIRQs()
	return errnoSuccess
}

// Proc_exit ends the kernel: nothing may run after it.
func (w *wasi) Proc_exit(_ *base.Module, code int32) {
	if code == exitPanic {
		w.k.exit(Result{Kind: ExitPanic, Code: code, Message: string(w.panicText)})
	} else {
		w.k.exit(Result{Kind: ExitHalt, Code: code})
	}
	panic(stackDropped{})
}
