//go:build linux && arm64

// Command guest is the guest's end of go-linux: the program a machine
// puts into its guest, under five names.
//
// As hostprog it is the guest's end of a host program: the program the
// guest's kernel runs for an executable file of a host program
// (binfmt_misc with the P flag, so the arguments are the file's path,
// the name it was called by, and the caller's own arguments). It stays
// the process as far as the guest can tell: it tells the host who it is
// and which file it was run for, carries out what the host asks with
// its own descriptors, working directory and credentials, and exits
// when the host says so (package wire).
//
// As enter it runs a program in the root file system of a container
// image (enter.go), as init it gives such a root processes of its own
// (init.go), as forward it takes the host's connections to addresses
// of the guest (forward.go), and as copy it carries files between the
// host and the guest (copy.go).
package main

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/goccy/go-linux/internal/hostprog/wire"
)

func main() {
	// The program is another under each of its names: the one the
	// kernel runs for a host program's file, enter, forward, init, copy
	// and killall.
	switch name := os.Args[0]; name[strings.LastIndexByte(name, '/')+1:] {
	case "enter":
		enter(os.Args[1:])
	case "forward":
		forward()
	case "init":
		startInit(os.Args[1:])
	case "copy":
		copyFiles(os.Args[1:])
	case "killall":
		killAll(os.Args[1:])
	}
	if len(os.Args) < 3 {
		fail("this is the guest's end of a host program: the kernel runs it for the program's file")
	}
	file, errno := programFile(os.Args[1])
	if errno != 0 {
		fail(os.Args[1] + ": " + errno.Error())
	}
	conn, errno := connect()
	if errno != 0 {
		fail("connect to the host: " + errno.Error())
	}
	start := wire.Encoder(nil).U32(wire.Version).String(string(file)).
		U32(uint32(os.Getpid())).U32(uint32(os.Getppid())).
		U32(uint32(os.Getuid())).U32(uint32(os.Geteuid())).
		U32(uint32(os.Getgid())).U32(uint32(os.Getegid())).
		Strings(os.Args[2:]).Strings(os.Environ())
	host := &host{fd: conn}
	if err := host.send(wire.AppendFrame(nil, wire.Start, 0, start)); err != nil {
		fail("the host is gone: " + err.Error())
	}
	// A request and its reply are small or a megabyte, and come by the
	// thousand: the requests carried out here, one after another, share
	// the memory of their frames.
	requests := &requests{fd: conn, buf: make([]byte, 64<<10)}
	var out []byte
	for {
		op, id, payload, err := requests.next()
		if err != nil {
			fail("the host is gone: " + err.Error())
		}
		if op == wire.Exit {
			d := wire.Decode(payload)
			status := d.U32()
			writeAll(2, d.Rest()) //nolint:errcheck // the standard error is the last place to tell
			os.Exit(int(status & 0xff))
		}
		// A request is carried out here, between two reads of the
		// connection, unless it has to wait: then it gets a goroutine of
		// its own, and holds up no other.
		reply, waits := serve(op, id, payload, out, false)
		out = reply
		// A reply that cannot be sent is to a host that is gone, which
		// the next read tells of.
		if !waits {
			host.send(reply) //nolint:errcheck // see above
			continue
		}
		waiting.Do(func() { runtime.GOMAXPROCS(waitingAtOnce) })
		payload = append([]byte(nil), payload...)
		go func() {
			reply, _ := serve(op, id, payload, nil, true)
			host.send(reply) //nolint:errcheck // as above
		}()
	}
}

// requests are the host's frames as they come from the connection, read
// into one buffer and handed out where the kernel put them.
type requests struct {
	fd int
	// buf grows to the largest frame that came; what is read and not
	// handed out yet is buf[start:end].
	buf        []byte
	start, end int
}

// next is the next frame. Its payload is good until the next call.
func (r *requests) next() (op, id uint32, payload []byte, err error) {
	for {
		have := r.buf[r.start:r.end]
		if len(have) >= wire.HeaderBytes {
			size := int(binary.LittleEndian.Uint32(have[8:]))
			if size > wire.MaxFrame {
				return 0, 0, nil, errors.New("a frame beyond the protocol's limit")
			}
			whole := wire.HeaderBytes + size
			if len(have) >= whole {
				r.start += whole
				return binary.LittleEndian.Uint32(have), binary.LittleEndian.Uint32(have[4:]), have[wire.HeaderBytes:whole], nil
			}
			if whole > len(r.buf) {
				r.buf = make([]byte, whole)
			}
		}
		// A frame that is not all there yet is completed at the
		// buffer's front, where it fits.
		r.end = copy(r.buf, have)
		r.start = 0
		n, errno := call(syscall.SYS_READ, num(r.fd), ptr(&r.buf[r.end]), num(len(r.buf)-r.end))
		switch {
		case errno != 0:
			return 0, 0, nil, errno
		case n == 0:
			return 0, 0, nil, io.EOF
		}
		r.end += int(n)
	}
}

// replyHead is what a reply's frame has before the result: the frame's
// header and the error number.
const replyHead = wire.HeaderBytes + 4

// serve carries out a request and returns the frame of its reply, made
// in the memory of out, unless the request has to wait and may not
// (carryOut): then what it returns is only that memory, to use again.
func serve(op, id uint32, payload, out []byte, mayWait bool) (reply []byte, waits bool) {
	out = append(out[:0], make([]byte, replyHead)...)
	result, errno, waits := carryOut(op, wire.Decode(payload), out, mayWait)
	if waits {
		return result, true
	}
	if errno != 0 {
		// A request that failed has no result.
		result = out
	}
	binary.LittleEndian.PutUint32(result[0:], wire.Reply)
	binary.LittleEndian.PutUint32(result[4:], id)
	binary.LittleEndian.PutUint32(result[8:], uint32(len(result)-wire.HeaderBytes))
	binary.LittleEndian.PutUint32(result[wire.HeaderBytes:], uint32(errno))
	return result, false
}

// waitingAtOnce is how many requests wait side by side at no cost to
// the others. This program reads the connection in a system call, and a
// request that waits does so in one too; each holds one of the Go
// runtime's processors, and a goroutine runs at once only while one is
// free. Past this many the runtime still frees one, after a delay. A
// program none of whose requests waits keeps the one processor it
// started with: waiting raises them when the first one does.
const waitingAtOnce = 8

var waiting sync.Once

// fail ends the process the way a program that could not be run ends.
func fail(text string) {
	writeAll(2, []byte("go-linux: "+text+"\n")) //nolint:errcheck // the standard error is the last place to tell
	os.Exit(wire.CannotRun)
}

// programFile reads the file the process was run for, and no more of
// it than a program's file can have and one byte.
func programFile(path string) ([]byte, syscall.Errno) {
	fd, errno := openat(wire.CurrentDir, path, syscall.O_RDONLY, 0)
	if errno != 0 {
		return nil, errno
	}
	defer syscall.Close(fd) //nolint:errcheck // only read: its close loses nothing
	file := make([]byte, wire.MaxProgramFile+1)
	n, err := io.ReadFull(descriptor(fd), file)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, syscall.EIO
	}
	return file[:n], 0
}

// errnoOf is the Linux error number of a failed system call's error, EIO
// for one that has none.
func errnoOf(err error) syscall.Errno {
	var errno syscall.Errno
	if errors.As(err, &errno) && errno != 0 {
		return errno
	}
	return syscall.EIO
}

// connect opens the connection to the host.
func connect() (int, syscall.Errno) {
	const afVsock = 40
	fd, err := syscall.Socket(afVsock, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return 0, errnoOf(err)
	}
	// struct sockaddr_vm: u16 family, u16 reserved, u32 port, u32 cid,
	// 4 bytes of flags and padding.
	var addr [16]byte
	*(*uint16)(unsafe.Pointer(&addr[0])) = afVsock
	*(*uint32)(unsafe.Pointer(&addr[4])) = wire.Port
	*(*uint32)(unsafe.Pointer(&addr[8])) = wire.HostCID
	if _, errno := call(syscall.SYS_CONNECT, num(fd), ptr(&addr), num(len(addr))); errno != 0 {
		syscall.Close(fd) //nolint:errcheck // not connected: the error is the connect's
		return 0, errno
	}
	return fd, 0
}

// host is the connection to the host.
type host struct {
	fd int
	// write keeps the frames of replies sent side by side apart.
	write sync.Mutex
}

// send sends a frame.
func (h *host) send(frame []byte) error {
	h.write.Lock()
	defer h.write.Unlock()
	return writeAll(h.fd, frame)
}

// descriptor reads a descriptor as an io.Reader.
type descriptor int

func (d descriptor) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, errno := call(syscall.SYS_READ, num(d), ptr(&p[0]), num(len(p)))
	if errno != 0 {
		return 0, errno
	}
	if n == 0 {
		return 0, io.EOF
	}
	return int(n), nil
}

func writeAll(fd int, b []byte) error {
	for len(b) > 0 {
		// The host takes what the guest sends as it comes: the write
		// does not wait for another process.
		n, errno := quick(syscall.SYS_WRITE, num(fd), ptr(&b[0]), num(len(b)))
		if errno != 0 {
			return errno
		}
		b = b[n:]
	}
	return nil
}

// arg is one argument of a system call: a number, or a pointer to
// memory of this program. A pointer stays a pointer until the call is
// made, so that what it points to is neither freed nor moved before.
type arg struct {
	n uintptr
	p unsafe.Pointer
}

func num[T ~int | ~int32 | ~uint32 | ~uint64 | ~uintptr](v T) arg { return arg{n: uintptr(v)} }

func ptr[T any](p *T) arg { return arg{p: unsafe.Pointer(p)} }

// text is a string as the kernel takes one.
func text(s string) arg { return ptr(unsafe.SliceData(append([]byte(s), 0))) }

// call makes a system call that may wait, again when a signal
// interrupted it. The result of a call that failed is zero.
func call(trap uintptr, args ...arg) (uintptr, syscall.Errno) {
	return system(trap, args, true)
}

// quick is call for a system call that does not wait for anything
// outside the kernel: the Go runtime is not told of it, which takes
// longer than such a call does, and runs nothing else of this program
// until it returns.
func quick(trap uintptr, args ...arg) (uintptr, syscall.Errno) {
	return system(trap, args, false)
}

func system(trap uintptr, args []arg, mayWait bool) (uintptr, syscall.Errno) {
	var a [6]arg
	copy(a[:], args)
	for {
		// The pointers become numbers in the call itself, which runs
		// without the goroutine's stack moving; a keeps what they point
		// to alive until the call is over.
		var r uintptr
		var errno syscall.Errno
		if mayWait {
			r, _, errno = syscall.Syscall6(trap,
				a[0].n|uintptr(a[0].p), a[1].n|uintptr(a[1].p), a[2].n|uintptr(a[2].p),
				a[3].n|uintptr(a[3].p), a[4].n|uintptr(a[4].p), a[5].n|uintptr(a[5].p))
		} else {
			r, _, errno = syscall.RawSyscall6(trap,
				a[0].n|uintptr(a[0].p), a[1].n|uintptr(a[1].p), a[2].n|uintptr(a[2].p),
				a[3].n|uintptr(a[3].p), a[4].n|uintptr(a[4].p), a[5].n|uintptr(a[5].p))
		}
		runtime.KeepAlive(&a)
		switch errno {
		case 0:
			return r, 0
		case syscall.EINTR:
		default:
			return 0, errno
		}
	}
}
