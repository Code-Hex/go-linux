//go:build linux && arm64

package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"syscall"

	"github.com/goccy/go-linux/internal/hostprog/wire"
)

// initSocket is where the init of an image's root takes requests to
// start programs: a socket beside the root, outside it.
func initSocket(root string) string { return root + ".sock" }

// startInit gives the root file system of a container image processes
// of its own:
//
//	init ROOT
//
// It starts the first process of a new PID namespace, which mounts the
// namespace's /proc in the root, takes care of the processes that lose
// their parents, as the init of a system does, and starts the image's
// programs on request (enter): they are its children, see each other
// and nothing of the guest's own processes.
//
// It returns once the namespace's first process takes requests.
func startInit(args []string) {
	if len(args) != 1 {
		fail("init: the root is missing")
	}
	root := args[0]
	if os.Getpid() == 1 {
		// The first process of the namespace: this is the copy started
		// below.
		runInit(root)
	}
	var ready [2]int
	if err := syscall.Pipe2(ready[:], syscall.O_CLOEXEC); err != nil {
		fail("init: " + err.Error())
	}
	null, err := syscall.Open("/dev/null", syscall.O_RDWR, 0)
	if err != nil {
		fail("init: " + err.Error())
	}
	// The copy has the pipe as its descriptor 3 and nothing of the
	// session that starts it: it lives on when the session ends.
	_, err = syscall.ForkExec(os.Args[0], []string{os.Args[0], root}, &syscall.ProcAttr{
		Dir:   "/",
		Env:   []string{},
		Files: []uintptr{uintptr(null), uintptr(null), uintptr(null), uintptr(ready[1])},
		Sys:   &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWPID, Setsid: true},
	})
	if err != nil {
		fail("init: " + err.Error())
	}
	// This process's copy of the pipe's other end goes, so that the
	// pipe ends when the namespace's first process gives up.
	if err := syscall.Close(ready[1]); err != nil {
		fail("init: " + err.Error())
	}
	// One byte says the namespace is ready; the pipe's end without one,
	// that its first process gave up.
	var said [1]byte
	if n, err := syscall.Read(ready[0], said[:]); err != nil || n != 1 {
		fail("init: the namespace's first process could not start")
	}
	os.Exit(0)
}

// The messages between enter and init, each a frame of package wire.
const (
	// initStart, to init, with the program's standard input, output
	// and error as descriptors beside it: string file, strings
	// arguments, strings environment, string directory, u32 user, u32
	// group, u32 1 if the standard input is a terminal the program is
	// to have as its own, then the user's other groups as u32s.
	initStart = 1
	// initStarted, from init: u32 the error number the start failed
	// with, or zero.
	initStarted = 2
	// initSignal, to init: u32 a signal for the program.
	initSignal = 3
	// initEnded, from init: u32 1 if a signal ended the program, u32
	// its exit code or that signal.
	initEnded = 4
	// initKillAll, to init, as a connection's first frame in place of
	// initStart: every process of the namespace but init is killed, and
	// initKilled answers once they are sent SIGKILL.
	initKillAll = 5
	initKilled  = 6
)

// request is one request to start a program, from its connection's
// arrival to the program's end.
type request struct {
	conn int
	// pid is the program, zero until it is started; watch is the
	// descriptor that tells of its end.
	pid, watch int
	// gone says that the connection has ended: nobody is told of the
	// program's end.
	gone bool
}

// initLoop is the first process of an image's PID namespace at work.
// It waits in one place for all it serves (the kernel's epoll): new
// connections, the requests and signals they bring, and the ends of
// the programs it started. One thread does it all, with the system
// calls themselves: the ways of the Go runtime to wait for several
// things take longer on the guest's processor than starting a program
// does.
type initLoop struct {
	root     string
	listener int
	poll     int
	// names is the socket on which a machine without a network is told
	// that no name exists, or -1.
	names int
	// byConn and byPid are the requests by their connections and by
	// their programs.
	byConn map[int]*request
	byPid  map[int]*request
}

// maxOpenFiles is the limit of open files of an image's programs.
const maxOpenFiles = 1 << 20

// sweep is how often init looks for processes that ended without
// anybody waiting for them, when nothing else wakes it.
const sweepMillis = 1000

// runInit is the first process of an image root's PID namespace.
func runInit(root string) {
	const ready = 3
	if err := syscall.Mount("proc", root+"/proc", "proc", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, ""); err != nil {
		os.Exit(1)
	}
	// The programs may open as many files as docker lets a container's:
	// servers ask for more than a session's few thousand.
	// A limit that cannot be raised leaves the programs the one they
	// have, as a host's docker would.
	syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: maxOpenFiles, Max: maxOpenFiles}) //nolint:errcheck // see above
	// The socket of an earlier namespace of the root, if any, goes.
	if err := os.Remove(initSocket(root)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		os.Exit(1)
	}
	listener, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err == nil {
		err = syscall.Bind(listener, &syscall.SockaddrUnix{Name: initSocket(root)})
	}
	if err == nil {
		err = syscall.Listen(listener, 128)
	}
	poll, pollErr := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil || pollErr != nil {
		os.Exit(1)
	}
	l := &initLoop{root: root, listener: listener, poll: poll, byConn: map[int]*request{}, byPid: map[int]*request{}}
	if l.watch(listener) != nil {
		os.Exit(1)
	}
	l.names = noNames(root)
	if l.names >= 0 && l.watch(l.names) != nil {
		syscall.Close(l.names) //nolint:errcheck // given up: the machine goes without the answers
		l.names = -1
	}
	// A byte that cannot be written leaves the pipe to end without one,
	// which tells of the failure.
	if _, err := syscall.Write(ready, []byte{1}); err != nil {
		os.Exit(1)
	}
	syscall.Close(ready) //nolint:errcheck // the byte is written: the pipe has said all it says
	events := make([]syscall.EpollEvent, 64)
	for {
		n, err := syscall.EpollWait(poll, events, sweepMillis)
		if err != nil && err != syscall.EINTR {
			os.Exit(1)
		}
		for _, event := range events[:max(n, 0)] {
			fd := int(event.Fd)
			if fd == listener {
				l.accept()
			} else if fd == l.names {
				answerNoName(fd)
			} else if r := l.byConn[fd]; r != nil {
				l.serve(r)
			}
			// A program's watch says only that there is an end to
			// take, which is done below for every wake.
		}
		l.reap()
	}
}

// watch has the loop wake when a descriptor can be read.
func (l *initLoop) watch(fd int) error {
	return syscall.EpollCtl(l.poll, syscall.EPOLL_CTL_ADD, fd, &syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(fd)})
}

func (l *initLoop) accept() {
	conn, _, err := syscall.Accept4(l.listener, syscall.SOCK_CLOEXEC)
	if err != nil {
		return
	}
	if l.watch(conn) != nil {
		syscall.Close(conn) //nolint:errcheck // refused: the enter at its other end sees it end
		return
	}
	l.byConn[conn] = &request{conn: conn}
}

// answer sends a frame on a request's connection.
//
// An answer that cannot be sent is to a connection that has ended, which
// the loop learns of when it reads it.
func (r *request) answer(op uint32, payload wire.Encoder) {
	writeAll(r.conn, wire.AppendFrame(nil, op, 0, payload)) //nolint:errcheck // see above
}

// serve takes what a request's connection brings: the request itself,
// then signals for its program, and in the end the connection's end,
// which is the end of whoever asked for the program: the program does
// not outlive it.
func (l *initLoop) serve(r *request) {
	if r.pid == 0 {
		if !l.start(r) {
			l.forget(r)
		}
		return
	}
	op, _, payload, err := wire.ReadFrame(descriptor(r.conn))
	if err != nil {
		// A program that has ended takes no signal.
		syscall.Kill(r.pid, syscall.SIGKILL) //nolint:errcheck // see above
		l.forget(r)
		return
	}
	if op == initSignal {
		syscall.Kill(r.pid, syscall.Signal(wire.Decode(payload).U32())) //nolint:errcheck // as above
	}
}

// forget lets go of a request's connection. Its program, if it runs,
// stays on the list until its end is taken.
func (l *initLoop) forget(r *request) {
	delete(l.byConn, r.conn)
	syscall.Close(r.conn) //nolint:errcheck // the connection has ended: nobody is left to tell
	r.gone = true
}

// start reads a request and starts its program, and reports whether
// the program runs.
func (l *initLoop) start(r *request) bool {
	// The request's three descriptors come with its first bytes; the
	// rest of a long request follows.
	message := make([]byte, 64<<10)
	rights := make([]byte, syscall.CmsgSpace(3*4))
	n, rightsN, _, _, err := syscall.Recvmsg(r.conn, message, rights, syscall.MSG_CMSG_CLOEXEC)
	if err != nil || n < wire.HeaderBytes {
		return false
	}
	var files []int
	if controls, err := syscall.ParseSocketControlMessage(rights[:rightsN]); err == nil {
		for _, control := range controls {
			if fds, err := syscall.ParseUnixRights(&control); err == nil {
				files = append(files, fds...)
			}
		}
	}
	// The descriptors are the program's: this process lets go of them
	// once the program has them, or cannot be started.
	defer func() {
		for _, fd := range files {
			syscall.Close(fd) //nolint:errcheck // the program has its own copies: these are done with
		}
	}()
	// The end of every program of the namespace, as the end of a
	// container's first process is: kill(-1) from the namespace's
	// first process reaches every other process of the namespace.
	if op := uint32(message[0]) | uint32(message[1])<<8 | uint32(message[2])<<16 | uint32(message[3])<<24; op == initKillAll {
		// ESRCH: no other process is left, which is the end asked for.
		if err := syscall.Kill(-1, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			r.answer(initKilled, wire.Encoder(nil).U32(uint32(errnoOf(err))))
			return false
		}
		r.answer(initKilled, wire.Encoder(nil).U32(0))
		return false
	}
	size := int(uint32(message[8]) | uint32(message[9])<<8 | uint32(message[10])<<16 | uint32(message[11])<<24)
	if size > wire.MaxFrame || n-wire.HeaderBytes > size {
		return false
	}
	payload := append(make([]byte, 0, size), message[wire.HeaderBytes:n]...)
	if _, err := io.ReadFull(descriptor(r.conn), payload[len(payload):size]); err != nil {
		return false
	}
	d := wire.Decode(payload[:size])
	file, args, env, dir := d.String(), d.Strings(), d.Strings(), d.String()
	uid, gid, terminal := d.U32(), d.U32(), d.U32()
	var groups []uint32
	for rest := d.Rest(); len(rest) >= 4; rest = rest[4:] {
		groups = append(groups, uint32(rest[0])|uint32(rest[1])<<8|uint32(rest[2])<<16|uint32(rest[3])<<24)
	}
	if d.Short || len(files) != 3 || len(args) == 0 {
		r.answer(initStarted, wire.Encoder(nil).U32(uint32(syscall.EINVAL)))
		return false
	}
	pid, err := syscall.ForkExec(file, args, &syscall.ProcAttr{
		Dir:   dir,
		Env:   env,
		Files: []uintptr{uintptr(files[0]), uintptr(files[1]), uintptr(files[2])},
		Sys: &syscall.SysProcAttr{
			Chroot:     l.root,
			Credential: &syscall.Credential{Uid: uid, Gid: gid, Groups: groups},
			// A terminal becomes the program's own, in a session of
			// the program's: it gets the terminal's signals.
			Setsid:  terminal != 0,
			Setctty: terminal != 0,
			Ctty:    0,
		},
	})
	if err != nil {
		r.answer(initStarted, wire.Encoder(nil).U32(uint32(errnoOf(err))))
		return false
	}
	r.pid = pid
	l.byPid[pid] = r
	// The program's end wakes the loop through a descriptor of the
	// program; without one, the loop's own time does.
	const sysPidfdOpen = 434
	if watch, errno := call(sysPidfdOpen, num(pid), num(0)); errno == 0 {
		r.watch = int(watch)
		if l.watch(r.watch) != nil {
			syscall.Close(r.watch) //nolint:errcheck // given up: the sweep finds the program's end
			r.watch = 0
		}
	}
	r.answer(initStarted, wire.Encoder(nil).U32(0))
	return true
}

// reap takes the end of every process that has ended: of a program
// started here, whose end is told to who asked for it, and of the
// processes whose parents ended before them, of which nothing is to
// stay behind.
func (l *initLoop) reap() {
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
		if pid <= 0 || err != nil {
			return
		}
		r := l.byPid[pid]
		if r == nil {
			continue
		}
		delete(l.byPid, pid)
		if r.watch != 0 {
			syscall.Close(r.watch) //nolint:errcheck // the program has ended: its descriptor is done with
		}
		if r.gone {
			continue
		}
		told := wire.Encoder(nil).U32(0).U32(uint32(status.ExitStatus()))
		if status.Signaled() {
			told = wire.Encoder(nil).U32(1).U32(uint32(status.Signal()))
		}
		r.answer(initEnded, told)
		l.forget(r)
	}
}

// groupsOf are group ids as the bytes of a request.
func groupsOf(groups []int) wire.Encoder {
	var out wire.Encoder
	for _, gid := range groups {
		out = out.U32(uint32(gid))
	}
	return out
}

// noNames makes a machine that has no name server answer its programs'
// questions for names itself, with "no such name": it listens where
// the root's resolver configuration then points, on the loopback
// interface's port for names, and returns the socket, or -1 for a
// machine that has a name server (a network's) or whose port is taken.
//
// Without it a program that asks for a name, its own host's among them
// as many do when they start, waits for an answer that does not come
// until its resolver gives up, seconds later.
func noNames(root string) int {
	const configuration = "/etc/resolv.conf"
	if st, err := os.Stat(configuration); err == nil && st.Size() > 0 {
		return -1
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC|syscall.SOCK_NONBLOCK, 0)
	if err != nil {
		return -1
	}
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Port: 53, Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		syscall.Close(fd) //nolint:errcheck // given up: the machine goes without the answers
		return -1
	}
	if err := os.WriteFile(root+configuration, []byte("nameserver 127.0.0.1\n"), 0o644); err != nil {
		syscall.Close(fd) //nolint:errcheck // as above
		return -1
	}
	return fd
}

// answerNoName answers one question for a name with "no such name": the
// question's own message with the bits of an answer and that result
// (RFC 1035: the header's third byte gets QR, its fourth RA and RCODE
// 3; the counts of records after the question become zero).
func answerNoName(fd int) {
	const headerBytes = 12
	message := make([]byte, 512)
	n, from, err := syscall.Recvfrom(fd, message, 0)
	if err != nil || n < headerBytes {
		return
	}
	message[2] |= 0x80
	message[3] = 0x80 | 3
	for i := 6; i < headerBytes; i++ {
		message[i] = 0
	}
	// An answer that is not sent is lost, as datagrams are.
	syscall.Sendto(fd, message[:n], 0, from) //nolint:errcheck // see above
}

// killAll ends every program of a container image's root, as the end of
// a container's first process ends its others:
//
//	killall ROOT
//
// The root's init kills them; this program waits for its answer.
func killAll(args []string) {
	if len(args) != 1 {
		fail("killall: the root is missing")
	}
	conn, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err == nil {
		err = syscall.Connect(conn, &syscall.SockaddrUnix{Name: initSocket(args[0])})
	}
	if err == nil {
		err = writeAll(conn, wire.AppendFrame(nil, initKillAll, 0, nil))
	}
	if err != nil {
		fail("killall: reach the image's first process: " + err.Error())
	}
	op, _, payload, err := wire.ReadFrame(descriptor(conn))
	if err != nil || op != initKilled {
		fail("killall: the image's first process is gone")
	}
	if errno := syscall.Errno(wire.Decode(payload).U32()); errno != 0 {
		fail("killall: " + errno.Error())
	}
	os.Exit(0)
}
