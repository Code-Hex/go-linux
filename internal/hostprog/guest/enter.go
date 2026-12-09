//go:build linux && arm64

package main

import (
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/goccy/go-linux/internal/hostprog/wire"
)

// The exit codes of a program that could not be started, as shells
// have them.
const (
	cannotExecute = 126
	notFound      = 127
)

// defaultPath is where programs are looked up when the environment
// names no PATH.
const defaultPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// enter runs a program in the root file system of a container image:
//
//	enter ROOT USER DIR COUNT ENV... PROGRAM ARGS...
//
// ROOT becomes the root directory. USER is who the program runs as, in
// the forms an image's configuration has (a name or number, with ":"
// and a group's if not the user's own; empty is root), looked up in
// the root's /etc/passwd and /etc/group. DIR is the working directory,
// made if it is missing (empty is the root). The program's environment
// is the COUNT entries ENV, of which a later one replaces an earlier of
// its name, with HOME and PATH added where they are not among them.
//
// The program is started by the init of the root's PID namespace
// (init.go), as a process there, on this process's standard input,
// output and error. This process stands for it outside: it passes the
// signals it gets on to the program and ends as the program ends, and
// when it is killed, init ends the program.
func enter(args []string) {
	stop := func(code int, text string) {
		writeAll(2, []byte("go-linux: "+text+"\n")) //nolint:errcheck // the standard error is the last place to tell
		os.Exit(code)
	}
	if len(args) < 4 {
		stop(cannotExecute, "enter: too few arguments")
	}
	root, user, dir := args[0], args[1], args[2]
	count, err := strconv.Atoi(args[3])
	if err != nil || count < 0 || len(args) < 4+count+1 {
		stop(cannotExecute, "enter: the environment's count does not fit the arguments")
	}
	environment, program := args[4:4+count], args[4+count:]

	// The way to init is outside the root: it is taken before the root
	// is entered.
	// (With system calls of its own, not through package net, whose
	// way of waiting for a socket takes this program as long to set up
	// as the rest of its work.)
	conn, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err == nil {
		err = syscall.Connect(conn, &syscall.SockaddrUnix{Name: initSocket(root)})
	}
	if err != nil {
		stop(cannotExecute, "reach the image's first process: "+err.Error())
	}
	if err := syscall.Chroot(root); err != nil {
		stop(cannotExecute, "enter the image's root: "+err.Error())
	}
	if err := syscall.Chdir("/"); err != nil {
		stop(cannotExecute, "enter the image's root: "+err.Error())
	}
	who, err := lookupUser(user)
	if err != nil {
		stop(cannotExecute, err.Error())
	}
	if dir == "" {
		dir = "/"
	}
	// The working directory is made by root, as the directories of an
	// image are, and belongs to the user it is made for.
	if made, err := makeDirs(dir); err != nil {
		stop(cannotExecute, "the working directory "+dir+": "+err.Error())
	} else if made != "" {
		if err := syscall.Chown(made, who.uid, who.gid); err != nil {
			stop(cannotExecute, "the working directory "+dir+": "+err.Error())
		}
	}
	syscall.Umask(0o022)
	env := environmentOf(environment, who.home)
	file, errno := lookup(program[0], env)
	if errno != 0 {
		code := notFound
		if errno != syscall.ENOENT {
			code = cannotExecute
		}
		stop(code, program[0]+": "+errno.Error())
	}
	// On a terminal the program is to have it as its own: the terminal
	// tells it of its window's size and of the keys that interrupt.
	terminal := uint32(0)
	var settings [64]byte // more than the kernel's struct termios
	if _, errno := quick(syscall.SYS_IOCTL, num(0), num(syscall.TCGETS), ptr(&settings)); errno == 0 {
		terminal = 1
		// It is this process's until now, and a terminal belongs to
		// one session: this one gives it up, which the kernel answers
		// with a hang-up that is not the program's to hear.
		signal.Ignore(syscall.SIGHUP)
		// A terminal that is not this process's controlling one has
		// nothing to give up (ENOTTY), and the program has it all the same.
		quick(syscall.SYS_IOCTL, num(0), num(syscall.TIOCNOTTY)) //nolint:errcheck // see above
	}
	// The signals that ask a program for something are passed on, from
	// before the program exists, so that none is lost in between. Any
	// other signal does to this process what it does to one that takes
	// no notice of it, and init ends the program with it: to tell the
	// Go runtime of every signal there is would take this program as
	// long as all the rest of its work.
	signals := make(chan os.Signal, 64)
	signal.Notify(signals, passedOn...)
	request := wire.Encoder(nil).String(file).Strings(program).Strings(env).String(dir).
		U32(uint32(who.uid)).U32(uint32(who.gid)).U32(terminal)
	request = append(request, groupsOf(who.groups)...)
	if err := syscall.Sendmsg(conn, wire.AppendFrame(nil, initStart, 0, request), syscall.UnixRights(0, 1, 2), nil, 0); err != nil {
		stop(cannotExecute, "reach the image's first process: "+err.Error())
	}
	op, _, payload, err := wire.ReadFrame(descriptor(conn))
	if err != nil || op != initStarted {
		stop(cannotExecute, "the image's first process is gone")
	}
	if errno := syscall.Errno(wire.Decode(payload).U32()); errno != 0 {
		code := cannotExecute
		if errno == syscall.ENOENT {
			code = notFound
		}
		stop(code, program[0]+": "+errno.Error())
	}
	var sending sync.Mutex
	go func() {
		for s := range signals {
			sending.Lock()
			// A signal init does not get is for a program that has
			// ended, which init tells of.
			writeAll(conn, wire.AppendFrame(nil, initSignal, 0, wire.Encoder(nil).U32(uint32(s.(syscall.Signal))))) //nolint:errcheck // see above
			sending.Unlock()
		}
	}()
	op, _, payload, err = wire.ReadFrame(descriptor(conn))
	if err != nil || op != initEnded {
		stop(cannotExecute, "the image's first process is gone")
	}
	d := wire.Decode(payload)
	signaled, code := d.U32(), d.U32()
	if signaled != 0 {
		// End as the program ended: by its signal, with its default
		// action, which the Go runtime's handler stands in place of
		// (SIGUSR1's is caught and does nothing).
		sig := syscall.Signal(code)
		// SIGKILL's action cannot be changed (EINVAL), and ends this
		// process all the same; any other failure leaves the exit
		// below.
		defaultAction(sig) //nolint:errcheck // see above
		if err := syscall.Kill(os.Getpid(), sig); err == nil {
			// The signal ends this process any moment now.
			time.Sleep(time.Second)
		}
		// The exit code of a shell for the signal, for one that does
		// not end this process.
		os.Exit(128 + int(code))
	}
	os.Exit(int(code))
}

// defaultAction gives sig its default action (SIG_DFL), in place of the
// handler the Go runtime installs for every signal.
func defaultAction(sig syscall.Signal) error {
	// struct sigaction of linux/arm64: the handler (SIG_DFL is 0), the
	// flags, the restorer and the mask, 8 bytes each.
	var action [4]uint64
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(sig), uintptr(unsafe.Pointer(&action)), 0, 8, 0, 0); errno != 0 {
		return errno
	}
	return nil
}

// passedOn are the signals a program gets when its stand-in in the
// base system does: those that ask it to end, to read its
// configuration again or to go on, a timer's, and the news of a
// terminal's new size.
var passedOn = []os.Signal{
	syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM,
	syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGALRM, syscall.SIGCONT, syscall.SIGWINCH,
}

// environmentOf is a program's environment: the entries given, the
// last of each name, then HOME and PATH if no entry sets them.
func environmentOf(entries []string, home string) []string {
	at := map[string]int{}
	var env []string
	set := func(entry string) {
		name, _, _ := strings.Cut(entry, "=")
		if i, ok := at[name]; ok {
			env[i] = entry
			return
		}
		at[name] = len(env)
		env = append(env, entry)
	}
	for _, entry := range entries {
		set(entry)
	}
	if _, ok := at["PATH"]; !ok {
		set("PATH=" + defaultPath)
	}
	if _, ok := at["HOME"]; !ok {
		set("HOME=" + home)
	}
	return env
}

// makeDirs makes a directory and those above it that are missing, and
// returns the directory if it had to be made.
func makeDirs(dir string) (made string, err error) {
	var st syscall.Stat_t
	if err := syscall.Stat(dir, &st); err == nil {
		return "", nil
	}
	path := ""
	if !strings.HasPrefix(dir, "/") {
		path = "."
	}
	for _, name := range strings.Split(dir, "/") {
		if name == "" {
			continue
		}
		path += "/" + name
		if err := syscall.Mkdir(path, 0o755); err != nil && err != syscall.EEXIST {
			return "", err
		}
	}
	return dir, nil
}

// account is who a program runs as.
type account struct {
	uid, gid int
	groups   []int
	home     string
}

// lookupUser reads a user of an image's configuration: USER or
// USER:GROUP, each a name or a number, in the root's /etc/passwd and
// /etc/group. A name is looked for first, so a user named like a
// number is that user; a number no user has is itself, with group 0.
// Without a group the user's own is taken, with the groups the user is
// a member of.
func lookupUser(spec string) (account, error) {
	who := account{home: "/"}
	if spec == "" {
		return who, nil
	}
	user, group, hasGroup := strings.Cut(spec, ":")
	name := ""
	found := false
	for _, fields := range records("/etc/passwd", 7) {
		uid, err := strconv.Atoi(fields[2])
		gid, gidErr := strconv.Atoi(fields[3])
		if err != nil || gidErr != nil {
			continue
		}
		if fields[0] == user || (!found && fields[2] == user) {
			// A user of that name wins over one of that number.
			byName := fields[0] == user
			who.uid, who.gid, who.home, name, found = uid, gid, fields[5], fields[0], true
			if byName {
				break
			}
		}
	}
	if !found {
		uid, err := strconv.Atoi(user)
		if err != nil || uid < 0 {
			return who, &lookupError{"the image has no user " + user}
		}
		who.uid = uid
	}
	if who.home == "" {
		who.home = "/"
	}
	groups := records("/etc/group", 4)
	if !hasGroup {
		for _, fields := range groups {
			gid, err := strconv.Atoi(fields[2])
			if err != nil || name == "" {
				continue
			}
			for _, member := range strings.Split(fields[3], ",") {
				if member == name {
					who.groups = append(who.groups, gid)
				}
			}
		}
		return who, nil
	}
	found = false
	for _, fields := range groups {
		gid, err := strconv.Atoi(fields[2])
		if err != nil {
			continue
		}
		if fields[0] == group || (!found && fields[2] == group) {
			who.gid, found = gid, true
			if fields[0] == group {
				break
			}
		}
	}
	if !found {
		gid, err := strconv.Atoi(group)
		if err != nil || gid < 0 {
			return who, &lookupError{"the image has no group " + group}
		}
		who.gid = gid
	}
	return who, nil
}

type lookupError struct{ text string }

func (e *lookupError) Error() string { return e.text }

// records are the lines of a file of colon-separated fields (passwd,
// group) that have the number of fields. A file that is missing has
// none.
func records(file string, fields int) [][]string {
	content, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	var out [][]string
	for _, line := range strings.Split(string(content), "\n") {
		if parts := strings.Split(line, ":"); len(parts) == fields && !strings.HasPrefix(line, "#") {
			out = append(out, parts)
		}
	}
	return out
}
