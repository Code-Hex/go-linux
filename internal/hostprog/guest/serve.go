//go:build linux && arm64

package main

import (
	"errors"
	"net"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/goccy/go-linux/internal/hostprog/wire"
)

// The system calls and the flag that read and write without waiting,
// as Linux numbers them on arm64.
const (
	sysPreadv2  = 286
	sysPwritev2 = 287
	rwfNowait   = 8
)

// carryOut carries out one request of the host and returns out with
// the request's result after it.
//
// Some requests may have to wait: for input, for room in a pipe, for a
// child to end, for a connection. Unless mayWait is set those are
// carried out only if they need no waiting; waits says that the request
// was not carried out because it has to wait.
func carryOut(op uint32, d *wire.Decoder, out wire.Encoder, mayWait bool) (result wire.Encoder, errno syscall.Errno, waits bool) {
	switch op {
	case wire.Read, wire.Pread, wire.Write, wire.Pwrite:
		return transfer(op, d, out, mayWait)
	case wire.Wait, wire.Dial:
		if !mayWait {
			return out, 0, true
		}
	}
	result, errno = carryOutAtOnce(op, d, out)
	return result, errno, false
}

// room is out with n more bytes of capacity, and those bytes.
func room(out wire.Encoder, n int) (wire.Encoder, []byte) {
	out = slices.Grow(out, n)
	return out, out[len(out) : len(out)+n]
}

// transfer reads or writes a descriptor. Reads and writes of one
// descriptor's position (Read, Write) take place in the order the host
// sent them as long as none has to wait.
func transfer(op uint32, d *wire.Decoder, out wire.Encoder, mayWait bool) (wire.Encoder, syscall.Errno, bool) {
	fd := d.U32()
	reads := op == wire.Read || op == wire.Pread
	var buf []byte
	if reads {
		out, buf = room(out, int(max(min(d.U32(), wire.IOChunk), 1)))
	}
	// Without an offset the descriptor's own position is used: the
	// offset that says so is -1.
	offset := ^uint64(0)
	if op == wire.Pread || op == wire.Pwrite {
		offset = d.U64()
	}
	if d.Short {
		return out, syscall.EINVAL, false
	}
	trap := uintptr(sysPreadv2)
	if !reads {
		buf = d.Rest()
		trap = sysPwritev2
	}
	flags := 0
	if !mayWait {
		// A regular file makes nobody wait for another process: what it
		// waits for is its storage, which every request on it waits
		// for. Another file is asked not to wait.
		var st syscall.Stat_t
		if _, errno := quick(syscall.SYS_FSTAT, num(fd), ptr(&st)); errno != 0 {
			return out, errno, false
		}
		if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
			flags = rwfNowait
		}
	}
	iov := syscall.Iovec{Base: unsafe.SliceData(buf), Len: uint64(len(buf))}
	n, errno := system(trap, []arg{num(fd), ptr(&iov), num(1), num(offset), num(0), num(flags)}, mayWait)
	runtime.KeepAlive(buf)
	// EOPNOTSUPP: the file is of a kind that cannot say whether it
	// would wait.
	if flags != 0 && (errno == syscall.EAGAIN || errno == syscall.EOPNOTSUPP) {
		return out, 0, true
	}
	if reads {
		return out[:len(out)+int(n)], errno, false
	}
	return out.U32(uint32(n)), errno, false
}

// carryOutAtOnce carries out a request.
func carryOutAtOnce(op uint32, d *wire.Decoder, out wire.Encoder) (wire.Encoder, syscall.Errno) {
	switch op {
	case wire.Seek:
		fd, whence, offset := d.U32(), d.U32(), d.U64()
		if d.Short {
			return nil, syscall.EINVAL
		}
		pos, errno := quick(syscall.SYS_LSEEK, num(fd), num(offset), num(whence))
		return out.U64(uint64(pos)), errno
	case wire.Close:
		return done(d, out, syscall.SYS_CLOSE, num(d.U32()))
	case wire.Fstat:
		var st syscall.Stat_t
		_, errno := quick(syscall.SYS_FSTAT, num(d.U32()), ptr(&st))
		return stat(out, &st), errno
	case wire.Ftruncate:
		return done(d, out, syscall.SYS_FTRUNCATE, num(d.U32()), num(d.U64()))
	case wire.Fsync:
		return done(d, out, syscall.SYS_FSYNC, num(d.U32()))
	case wire.Fchmod:
		return done(d, out, syscall.SYS_FCHMOD, num(d.U32()), num(d.U32()))
	case wire.Fchown:
		return done(d, out, syscall.SYS_FCHOWN, num(d.U32()), num(d.U32()), num(d.U32()))
	case wire.Getdents:
		fd, size := d.U32(), min(d.U32(), wire.IOChunk)
		if d.Short || size == 0 {
			return nil, syscall.EINVAL
		}
		out, buf := room(out, int(size))
		n, errno := quick(syscall.SYS_GETDENTS64, num(fd), ptr(&buf[0]), num(size))
		return out[:len(out)+int(n)], errno

	case wire.Openat:
		dirfd, flags, mode := d.U32(), d.U32(), d.U32()
		if d.Short {
			return nil, syscall.EINVAL
		}
		fd, errno := openat(dirfd, string(d.Rest()), int(flags), mode)
		return out.U32(uint32(fd)), errno
	case wire.Statat:
		dirfd, flags := d.U32(), d.U32()
		var st syscall.Stat_t
		_, errno := quick(syscall.SYS_FSTATAT, at(dirfd), pathOf(d), ptr(&st), num(flags))
		return stat(out, &st), errno
	case wire.Mkdirat:
		dirfd, mode := d.U32(), d.U32()
		return done(d, out, syscall.SYS_MKDIRAT, at(dirfd), pathOf(d), num(mode))
	case wire.Unlinkat:
		dirfd, flags := d.U32(), d.U32()
		return done(d, out, syscall.SYS_UNLINKAT, at(dirfd), pathOf(d), num(flags))
	case wire.Renameat:
		from, to := d.U32(), d.U32()
		return done(d, out, syscall.SYS_RENAMEAT, at(from), text(d.String()), at(to), text(d.String()))
	case wire.Linkat:
		from, to, flags := d.U32(), d.U32(), d.U32()
		return done(d, out, syscall.SYS_LINKAT, at(from), text(d.String()), at(to), text(d.String()), num(flags))
	case wire.Symlinkat:
		dirfd, target := d.U32(), d.String()
		return done(d, out, syscall.SYS_SYMLINKAT, text(target), at(dirfd), pathOf(d))
	case wire.Readlinkat:
		dirfd := d.U32()
		out, buf := room(out, 4096)
		n, errno := quick(syscall.SYS_READLINKAT, at(dirfd), pathOf(d), ptr(&buf[0]), num(len(buf)))
		return out[:len(out)+int(n)], errno
	case wire.Utimensat:
		dirfd, flags := d.U32(), d.U32()
		times := [2]syscall.Timespec{timespec(d.U64()), timespec(d.U64())}
		return done(d, out, syscall.SYS_UTIMENSAT, at(dirfd), pathOf(d), ptr(&times), num(flags))
	case wire.Fchmodat:
		dirfd, mode := d.U32(), d.U32()
		return done(d, out, syscall.SYS_FCHMODAT, at(dirfd), pathOf(d), num(mode))
	case wire.Fchownat:
		dirfd, flags, uid, gid := d.U32(), d.U32(), d.U32(), d.U32()
		return done(d, out, syscall.SYS_FCHOWNAT, at(dirfd), pathOf(d), num(uid), num(gid), num(flags))

	case wire.Chdir:
		return done(d, out, syscall.SYS_CHDIR, pathOf(d))
	case wire.Getcwd:
		out, buf := room(out, 4096)
		n, errno := quick(syscall.SYS_GETCWD, ptr(&buf[0]), num(len(buf)))
		// The kernel counts the path's terminator.
		return out[:len(out)+int(max(n, 1))-1], errno
	case wire.Umask:
		old, errno := quick(syscall.SYS_UMASK, num(d.U32()))
		return out.U32(uint32(old)), errno

	case wire.Spawn:
		return spawn(d, out)
	case wire.Wait:
		var status syscall.WaitStatus
		_, errno := call(syscall.SYS_WAIT4, num(d.U32()), ptr(&status))
		if errno != 0 {
			return nil, errno
		}
		if status.Signaled() {
			return out.U32(1).U32(uint32(status.Signal())), 0
		}
		return out.U32(0).U32(uint32(status.ExitStatus())), 0
	case wire.Kill:
		return done(d, out, syscall.SYS_KILL, num(d.U32()), num(d.U32()))
	case wire.Pipe:
		var fds [2]int32
		_, errno := quick(syscall.SYS_PIPE2, ptr(&fds), num(syscall.O_CLOEXEC))
		return out.U32(uint32(fds[0])).U32(uint32(fds[1])), errno
	case wire.Dial:
		return dial(d.String(), d.String(), time.Duration(d.U64()), out)
	}
	return out, syscall.ENOSYS
}

// done makes a system call whose result is only that it worked, unless
// the request was cut short.
func done(d *wire.Decoder, out wire.Encoder, trap uintptr, args ...arg) (wire.Encoder, syscall.Errno) {
	if d.Short {
		return out, syscall.EINVAL
	}
	_, errno := quick(trap, args...)
	return out, errno
}

// at is a descriptor a path starts from, as the kernel takes it.
func at(dirfd uint32) arg { return num(int32(dirfd)) }

// pathOf is the rest of a request as a path.
func pathOf(d *wire.Decoder) arg { return text(string(d.Rest())) }

func openat(dirfd uint32, name string, flags int, mode uint32) (int, syscall.Errno) {
	// A descriptor is this process's alone: a program the process
	// starts gets the ones it is given.
	fd, errno := quick(syscall.SYS_OPENAT, at(dirfd), text(name), num(flags|syscall.O_CLOEXEC), num(mode))
	return int(fd), errno
}

// timespec is a time of a times request.
func timespec(ns uint64) syscall.Timespec {
	if ns == wire.KeepTime {
		const utimeOmit = 1<<30 - 2
		return syscall.Timespec{Nsec: utimeOmit}
	}
	return syscall.NsecToTimespec(int64(ns))
}

func stat(out wire.Encoder, st *syscall.Stat_t) wire.Encoder {
	return out.U64(st.Dev).U64(st.Ino).U64(uint64(st.Nlink)).U64(st.Rdev).
		U64(uint64(st.Size)).U64(uint64(st.Blksize)).U64(uint64(st.Blocks)).
		U64(uint64(st.Atim.Nano())).U64(uint64(st.Mtim.Nano())).U64(uint64(st.Ctim.Nano())).
		U32(st.Mode).U32(st.Uid).U32(st.Gid)
}

// spawn starts a program as a child of the process.
func spawn(d *wire.Decoder, out wire.Encoder) (wire.Encoder, syscall.Errno) {
	files := []uintptr{uintptr(d.U32()), uintptr(d.U32()), uintptr(d.U32())}
	dir, args, env := d.String(), d.Strings(), d.Strings()
	if d.Short || len(args) == 0 {
		return out, syscall.EINVAL
	}
	program, errno := lookup(args[0], env)
	if errno != 0 {
		return out, errno
	}
	pid, err := syscall.ForkExec(program, args, &syscall.ProcAttr{Dir: dir, Env: env, Files: files})
	if err != nil {
		return out, errnoOf(err)
	}
	return out.U32(uint32(pid)), 0
}

// lookup is the file to execute for a program's name: the name if it
// has a slash, else the first executable file of that name in the
// directories of the environment's PATH.
func lookup(name string, env []string) (string, syscall.Errno) {
	if strings.Contains(name, "/") {
		return name, 0
	}
	var dirs string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			dirs = v
		}
	}
	failure := syscall.ENOENT
	for _, dir := range strings.Split(dirs, ":") {
		if dir == "" {
			dir = "."
		}
		file := dir + "/" + name
		var st syscall.Stat_t
		if err := syscall.Stat(file, &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFREG {
			continue
		}
		const (
			atFdcwd    = -100
			executable = 1
		)
		if err := syscall.Faccessat(atFdcwd, file, executable, 0); err != nil {
			failure = syscall.EACCES
			continue
		}
		return file, 0
	}
	return "", failure
}

// dial connects a socket and returns its descriptor.
func dial(network, address string, timeout time.Duration, out wire.Encoder) (wire.Encoder, syscall.Errno) {
	conn, err := (&net.Dialer{Timeout: timeout}).Dial(network, address)
	if err != nil {
		return out, dialErrno(err)
	}
	// The host gets a copy of the connection's descriptor, below.
	defer conn.Close() //nolint:errcheck // this copy is done with
	filer, ok := conn.(interface {
		SyscallConn() (syscall.RawConn, error)
	})
	if !ok {
		return out, syscall.EPROTONOSUPPORT
	}
	raw, err := filer.SyscallConn()
	if err != nil {
		return out, syscall.EBADF
	}
	// The connection's descriptor is the Go runtime's, which waits for
	// it without blocking; the host gets a copy that blocks, like any
	// other descriptor of the process.
	var fd uintptr
	var errno syscall.Errno
	if err := raw.Control(func(connFd uintptr) {
		fd, errno = call(syscall.SYS_FCNTL, num(connFd), num(syscall.F_DUPFD_CLOEXEC))
	}); err != nil {
		return out, syscall.EBADF
	}
	if errno != 0 {
		return out, errno
	}
	if err := syscall.SetNonblock(int(fd), false); err != nil {
		syscall.Close(int(fd)) //nolint:errcheck // the copy goes unused: the error is SetNonblock's
		return out, errnoOf(err)
	}
	return out.U32(uint32(fd)), 0
}

// dialErrno is the error number of a failed dial. Go's resolver and
// dialer give errors of their own for what no system call refused; each
// gets the number closest to it.
func dialErrno(err error) syscall.Errno {
	var errno syscall.Errno
	var timeout interface{ Timeout() bool }
	var unknown net.UnknownNetworkError
	var address *net.AddrError
	var name *net.DNSError
	switch {
	case errors.As(err, &errno):
		return errno
	case errors.As(err, &name):
		return syscall.EHOSTUNREACH
	case errors.As(err, &timeout) && timeout.Timeout():
		return syscall.ETIMEDOUT
	case errors.As(err, &unknown):
		return syscall.EPROTONOSUPPORT
	case errors.As(err, &address):
		return syscall.EINVAL
	}
	return syscall.EIO
}
