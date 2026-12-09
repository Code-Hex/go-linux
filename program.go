package linux

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/goccy/go-linux/internal/hostprog"
	"github.com/goccy/go-linux/internal/hostprog/wire"
	"github.com/goccy/go-linux/internal/vsock"
)

// Program is a program of the host that the guest runs as one of its
// own: the guest has an executable file at Path, and each process that
// executes it runs Run on the host, at the host's speed instead of the
// emulated processor's.
//
// To the guest the process is an ordinary one, with its pid, user,
// working directory and open files, and it ends as soon as Run returns;
// a signal that kills it cancels Run's context. Run reaches the guest
// only through its Process, whose operations (on files, child processes
// and connections) the guest's kernel carries out for that process,
// under its permissions: a Program gives the guest nothing of the host
// but what Run itself hands over.
//
// A machine with programs has one more file of this package's: the
// guest's end of host programs, /usr/lib/go-linux/hostprog, an
// executable for the guest that its kernel runs for a program's file
// (binfmt_misc) and that stands for the process in the guest.
//
// What Run uses of the host is the host's: its memory is not within
// Limits.MemoryBytes, and its time is not the guest's processor time.
// Limits.MaxHostPrograms bounds how many run at once. A Snapshot does
// not hold running host programs: in a restored machine their processes
// end with exit code 126.
type Program struct {
	// Path is the absolute guest path of the program's executable
	// file. What was there is replaced, and directories above it are
	// made.
	Path string
	// Run is the program. Its result is the process's exit code, of
	// which the guest sees the low 8 bits. It may be called from many
	// goroutines at once, one per process.
	Run func(ctx context.Context, p *Process) int
}

// DefaultMaxHostPrograms is how many processes may run a Program at
// once in a machine whose Config sets no Limits.MaxHostPrograms.
const DefaultMaxHostPrograms = 32

// programFile is the content of the guest's executable file for the
// Program at path: the mark the guest's kernel knows a host program's
// file by, then the path. The kernel runs such a file through the
// guest's end of host programs, which sends the file to the host; the
// host runs the Program whose file it is.
func programFile(path string) []byte {
	return []byte(wire.Magic + path + "\n")
}

// maxGuestPath is the longest path Linux takes.
const maxGuestPath = 4096

// programSet is the Config's programs by the content of their files.
type programSet map[string]Program

// resolvePrograms validates the Config's programs before anything
// boots, and returns them with their paths clean and in order.
func resolvePrograms(programs []Program) (programSet, []string, error) {
	set := make(programSet, len(programs))
	paths := make([]string, 0, len(programs))
	for _, p := range programs {
		clean, err := guestProgramPath(p.Path)
		if err != nil {
			return nil, nil, err
		}
		if p.Run == nil {
			return nil, nil, fmt.Errorf("linux: program %q: no Run", clean)
		}
		file := string(programFile(clean))
		if _, twice := set[file]; twice {
			return nil, nil, fmt.Errorf("linux: program path %q: given twice", clean)
		}
		p.Path = clean
		set[file] = p
		paths = append(paths, clean)
	}
	return set, paths, nil
}

// guestProgramPath is the clean form of a program's guest path, or why
// it cannot be one.
func guestProgramPath(p string) (string, error) {
	if !strings.HasPrefix(p, "/") || strings.ContainsRune(p, 0) || len(p) >= maxGuestPath {
		return "", fmt.Errorf("linux: program path %q: not an absolute guest path", p)
	}
	clean := path.Clean(p)
	if clean == "/" {
		return "", errors.New("linux: a program cannot replace the guest's root")
	}
	return clean, nil
}

// The guest's end of this package (internal/hostprog/guest): where its
// executable is, under the name the guest's kernel runs a host
// program's file through; the name of the rule that has the kernel do
// so; and the executable's other names, under which it runs a program
// in an image's root, takes the host's connections to the guest's
// addresses, gives an image's root processes of its own, and carries
// files between the host and the guest.
const (
	guestEnd     = "/usr/lib/go-linux/hostprog"
	guestEndRule = "go-linux"
	guestEnter   = "/usr/lib/go-linux/enter"
	guestForward = "/usr/lib/go-linux/forward"
	guestInit    = "/usr/lib/go-linux/init"
	guestKillAll = "/usr/lib/go-linux/killall"
	guestCopy    = "/usr/lib/go-linux/copy"
)

// guestEndRegistration is the rule in the form binfmt_misc registers
// one: files that start with the mark run through the guest's end, with
// the name they were called by kept (P), and with the executable held
// open from now on (F), so that the rule works wherever a process has
// its root.
func guestEndRegistration() string {
	var mark strings.Builder
	for _, b := range []byte(wire.Magic) {
		fmt.Fprintf(&mark, `\x%02x`, b)
	}
	return ":" + guestEndRule + ":M::" + mark.String() + "::" + guestEnd + ":PF"
}

// The scripts that put the guest's end in place and take it away; $1
// is its path and $2 the rule's name, and the first reads the
// executable from its standard input and has the rule as $3. The rule
// goes to the kernel in one write, which is what the kernel takes for
// one rule: no line end follows it, which a shell may write apart.
const (
	removeGuestEnd = `d=/proc/sys/fs/binfmt_misc
[ ! -e "$d/$2" ] || echo -1 > "$d/$2"
cd "$(dirname "$1")" && rm -f "$(basename "$1")" enter forward init copy killall`
	installGuestEnd = `set -e
d=/proc/sys/fs/binfmt_misc
mountpoint -q $d || mount -t binfmt_misc binfmt_misc $d
[ ! -e "$d/$2" ] || echo -1 > "$d/$2"
mkdir -p "$(dirname "$1")"
rm -f "$1"
cat > "$1"
chmod 755 "$1"
for name in enter forward init copy killall; do ln -sf "$(basename "$1")" "$(dirname "$1")/$name"; done
printf '%s' "$3" > $d/register`
)

// installGuestEnd gives the guest this package's end, once for a
// machine. A restored guest may have the end of another version of this
// package: it is replaced, like the rule that holds it open.
func (vm *Machine) installGuestEnd(ctx context.Context) error {
	vm.guest.Lock()
	defer vm.guest.Unlock()
	if vm.guestDone {
		return nil
	}
	err := vm.runSystemInput(ctx, bytes.NewReader(hostprog.Guest), "sh", "-c", installGuestEnd, "sh", guestEnd, guestEndRule, guestEndRegistration())
	if err != nil {
		return fmt.Errorf("linux: install the guest's end: %w", err)
	}
	vm.guestDone = true
	return nil
}

// installPrograms gives the guest this package's end, when the machine
// needs it, and the executable files of the Config's programs, and
// serves the processes that execute them. stale are the program paths
// of the machine a restored guest was saved from.
func (vm *Machine) installPrograms(ctx context.Context, stale, paths []string, programs programSet) error {
	// The programs' files are in the root the machine's programs see.
	root := vm.root()
	// A saved machine's program the Config does not have is taken away,
	// unless the guest has put something else at its path since.
	for _, old := range stale {
		if _, kept := programs[string(programFile(old))]; kept {
			continue
		}
		err := vm.runSystemInput(ctx, bytes.NewReader(programFile(old)), "sh", "-c", `cmp -s "$1" - && rm -f "$1"`, "sh", root+old)
		var differs *ExitError
		if err != nil && !errors.As(err, &differs) {
			return fmt.Errorf("linux: remove the saved program %s: %w", old, err)
		}
	}
	if len(programs) == 0 && root == "" {
		if len(stale) > 0 {
			if err := vm.runSystem(ctx, "sh", "-c", removeGuestEnd, "sh", guestEnd, guestEndRule); err != nil {
				return fmt.Errorf("linux: remove the saved machine's end of host programs: %w", err)
			}
		}
		return nil
	}
	err := vm.installGuestEnd(ctx)
	if err != nil {
		return err
	}
	if len(programs) == 0 {
		return nil
	}
	limit := vm.config.Limits.MaxHostPrograms
	if limit <= 0 {
		limit = DefaultMaxHostPrograms
	}
	vm.guest.Lock()
	vm.programs, vm.slots = programs, make(chan struct{}, limit)
	vm.guest.Unlock()
	if err := vm.serveHostPrograms(); err != nil {
		return err
	}
	for _, p := range paths {
		// The path is removed first: writing through a symbolic link
		// there would replace the file it points to.
		const install = `mkdir -p "$(dirname "$1")" && rm -f "$1" && cat > "$1" && chmod 755 "$1"`
		if err := vm.runSystemInput(ctx, bytes.NewReader(programFile(p)), "sh", "-c", install, "sh", root+p); err != nil {
			return fmt.Errorf("linux: program %s: %w", p, err)
		}
	}
	return nil
}

// serveHostPrograms has the host serve the guest processes that run
// its programs, once for a machine.
func (vm *Machine) serveHostPrograms() error {
	vm.guest.Lock()
	defer vm.guest.Unlock()
	if vm.serving {
		return nil
	}
	if err := vm.kernel.ListenVsock(wire.Port, vm.runProgram); err != nil {
		return fmt.Errorf("linux: %w", err)
	}
	vm.serving = true
	return nil
}

// runProgram serves one guest process that executed a file the guest's
// kernel hands to the host: the process an FS started, or the Program
// whose file it is.
func (vm *Machine) runProgram(conn *vsock.Conn) {
	s, err := hostprog.Accept(conn)
	if err != nil {
		conn.Reset()
		return
	}
	vm.guest.Lock()
	session, own := vm.sessions[string(s.File)]
	// An FS's file starts one process: any later one is refused.
	delete(vm.sessions, string(s.File))
	program, ok := vm.programs[string(s.File)]
	slots := vm.slots
	vm.guest.Unlock()
	if own {
		session.serve(s)
		return
	}
	if !ok {
		s.Exit(wire.CannotRun, "go-linux: the file is not a program of this machine's host\n") //nolint:errcheck // the guest process ends: nothing on the host waits for it
		return
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		s.Exit(wire.CannotRun, fmt.Sprintf("go-linux: %s: the machine runs as many host programs as Limits.MaxHostPrograms allows\n", program.Path)) //nolint:errcheck // as above
		return
	}
	s.Serve()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-s.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	code := program.Run(ctx, newProcess(s))
	s.Exit(uint32(code), "") //nolint:errcheck // as above
}

// Process is the guest process a Program runs as: the Program's way to
// the machine. Its methods are carried out by the guest's kernel for
// that process: paths are the guest's, relative ones start at the
// process's working directory, and the process's user decides what is
// permitted. Files, child processes and connections made through it are
// the guest's, inside the machine's Config; what a Program does without
// it is the host's.
//
// The methods may be called from several goroutines, and one that
// waits (a read of a terminal nobody types on, the end of a child)
// holds up no other. They fail with an error that wraps ErrProcessGone
// once the process has ended, which also cancels the context of Run.
type Process struct {
	session *hostprog.Session
	// std are the standard input, output and error: one File each,
	// whose Close is remembered, as any File's is (the guest gives a
	// closed descriptor to the next file it opens).
	std [3]*File
}

// newProcess is the Process of a guest process's session.
func newProcess(s *hostprog.Session) *Process {
	p := &Process{session: s}
	for fd, name := range []string{"/dev/stdin", "/dev/stdout", "/dev/stderr"} {
		p.std[fd] = &File{process: p, fd: uint32(fd), name: name}
	}
	return p
}

// ErrProcessGone reports an operation on a Process whose guest process
// has ended: it was killed, or its machine stopped.
var ErrProcessGone = errors.New("linux: the guest process is gone")

// Errno is a Linux error number: why the guest's kernel refused an
// operation of a Process. It matches the io/fs errors with errors.Is
// (ENOENT is fs.ErrNotExist, EEXIST fs.ErrExist, EACCES and EPERM
// fs.ErrPermission, EINVAL fs.ErrInvalid).
type Errno uint32

// The error numbers this package names. Others compare by number.
const (
	EPERM        Errno = 1
	ENOENT       Errno = 2
	ESRCH        Errno = 3
	EINTR        Errno = 4
	EIO          Errno = 5
	E2BIG        Errno = 7
	EBADF        Errno = 9
	ECHILD       Errno = 10
	EAGAIN       Errno = 11
	ENOMEM       Errno = 12
	EACCES       Errno = 13
	EBUSY        Errno = 16
	EEXIST       Errno = 17
	EXDEV        Errno = 18
	ENOTDIR      Errno = 20
	EISDIR       Errno = 21
	EINVAL       Errno = 22
	ENFILE       Errno = 23
	EMFILE       Errno = 24
	ENOTTY       Errno = 25
	EFBIG        Errno = 27
	ENOSPC       Errno = 28
	ESPIPE       Errno = 29
	EROFS        Errno = 30
	EMLINK       Errno = 31
	EPIPE        Errno = 32
	ENAMETOOLONG Errno = 36
	ENOSYS       Errno = 38
	ENOTEMPTY    Errno = 39
	ELOOP        Errno = 40
	ENETUNREACH  Errno = 101
	ETIMEDOUT    Errno = 110
	ECONNREFUSED Errno = 111
	EHOSTUNREACH Errno = 113
)

var errnoText = map[Errno]string{
	EPERM: "operation not permitted", ENOENT: "no such file or directory", ESRCH: "no such process",
	EINTR: "interrupted system call", EIO: "input/output error", E2BIG: "argument list too long",
	EBADF:  "bad file descriptor",
	ECHILD: "no child processes", EAGAIN: "resource temporarily unavailable",
	ENOMEM: "cannot allocate memory", EACCES: "permission denied", EBUSY: "device or resource busy",
	EEXIST: "file exists", EXDEV: "invalid cross-device link", ENOTDIR: "not a directory",
	EISDIR: "is a directory", EINVAL: "invalid argument", ENFILE: "too many open files in system",
	EMFILE: "too many open files", ENOTTY: "inappropriate ioctl for device", EFBIG: "file too large",
	ENOSPC: "no space left on device", ESPIPE: "illegal seek", EROFS: "read-only file system",
	EMLINK: "too many links", EPIPE: "broken pipe", ENAMETOOLONG: "file name too long",
	ENOSYS: "function not implemented", ENOTEMPTY: "directory not empty",
	ELOOP: "too many levels of symbolic links", ENETUNREACH: "network is unreachable",
	ETIMEDOUT: "connection timed out", ECONNREFUSED: "connection refused", EHOSTUNREACH: "no route to host",
}

func (e Errno) Error() string {
	if text, ok := errnoText[e]; ok {
		return text
	}
	return fmt.Sprintf("Linux error %d", uint32(e))
}

// Is reports whether the error number is the io/fs error target.
func (e Errno) Is(target error) bool {
	switch target {
	case fs.ErrNotExist:
		return e == ENOENT
	case fs.ErrExist:
		return e == EEXIST
	case fs.ErrPermission:
		return e == EACCES || e == EPERM
	case fs.ErrInvalid:
		return e == EINVAL
	}
	return false
}

// The flags of the path operations, as Linux numbers them.
const (
	atSymlinkNofollow = 0x100
	atRemovedir       = 0x200
)

// request has the guest process do one operation.
func (p *Process) request(op uint32, payload []byte) (*wire.Decoder, error) {
	return p.transfer(op, payload, nil, nil)
}

// transfer is request for a read or a write: data comes behind the
// request's payload, and the result is in into if it fits there.
func (p *Process) transfer(op uint32, payload, data, into []byte) (*wire.Decoder, error) {
	result, errno, err := p.session.Request(op, payload, data, into)
	switch {
	case errors.Is(err, hostprog.ErrClosed):
		return nil, fmt.Errorf("%w: %w", ErrProcessGone, err)
	case errors.Is(err, hostprog.ErrTooLong):
		// What the guest's system calls refuse as too long: an
		// argument list, an address, a link's target.
		return nil, E2BIG
	case err != nil:
		return nil, err
	case errno != 0:
		return nil, Errno(errno)
	}
	return wire.Decode(result), nil
}

// pathRequest is request for an operation on a path, whose failure is
// an *fs.PathError.
func (p *Process) pathRequest(name string, op uint32, verb string, payload []byte) (*wire.Decoder, error) {
	result, err := p.request(op, payload)
	if err != nil {
		return nil, &fs.PathError{Op: verb, Path: name, Err: err}
	}
	return result, nil
}

// short is the failure of a request whose answer was cut short.
func short(verb, name string) error { return &fs.PathError{Op: verb, Path: name, Err: EIO} }

// pathError is why name cannot be a path of the guest, if it cannot.
func pathError(name string) error {
	switch {
	case name == "":
		return ENOENT
	case len(name) >= maxGuestPath:
		return ENAMETOOLONG
	case strings.ContainsRune(name, 0):
		return EINVAL
	}
	return nil
}

// onPath has the guest do an operation on a path: before is what the
// request has ahead of the path.
func (p *Process) onPath(name string, op uint32, verb string, before wire.Encoder) (*wire.Decoder, error) {
	if err := pathError(name); err != nil {
		return nil, &fs.PathError{Op: verb, Path: name, Err: err}
	}
	return p.pathRequest(name, op, verb, before.Rest(name))
}

// fromDir starts a request on a path that starts at the working
// directory.
func fromDir() wire.Encoder { return wire.Encoder(nil).U32(wire.CurrentDir) }

// linuxMode is a mode's permission bits as Linux has them.
func linuxMode(mode fs.FileMode) uint32 {
	bits := uint32(mode.Perm())
	for _, bit := range modeBits {
		if mode&bit.mode != 0 {
			bits |= bit.linux
		}
	}
	return bits
}

var modeBits = []struct {
	linux uint32
	mode  fs.FileMode
}{{0o4000, fs.ModeSetuid}, {0o2000, fs.ModeSetgid}, {0o1000, fs.ModeSticky}}

// Args are the program's arguments. The first is the name the program
// was called by.
func (p *Process) Args() []string { return append([]string(nil), p.session.Args...) }

// Env is the environment the process started with, KEY=VALUE entries.
func (p *Process) Env() []string { return append([]string(nil), p.session.Env...) }

// Pid is the process's id in the guest.
func (p *Process) Pid() int { return int(p.session.Pid) }

// ParentPid is the id of the process that started this one.
func (p *Process) ParentPid() int { return int(p.session.ParentPid) }

// Uid is the guest user the process runs as: the effective one, who
// decides what the process may do.
func (p *Process) Uid() int { return int(p.session.EffectiveUid) }

// Gid is the guest group the process runs as, the effective one.
func (p *Process) Gid() int { return int(p.session.EffectiveGid) }

// Stdin is the process's standard input.
func (p *Process) Stdin() *File { return p.std[0] }

// Stdout is the process's standard output.
func (p *Process) Stdout() *File { return p.std[1] }

// Stderr is the process's standard error.
func (p *Process) Stderr() *File { return p.std[2] }

// Dir is the process's working directory.
func (p *Process) Dir() (string, error) {
	result, err := p.request(wire.Getcwd, nil)
	if err != nil {
		return "", &fs.PathError{Op: "getwd", Path: ".", Err: err}
	}
	return string(result.Rest()), nil
}

// Chdir changes the process's working directory, where its relative
// paths start and which the programs it starts get.
func (p *Process) Chdir(dir string) error {
	_, err := p.onPath(dir, wire.Chdir, "chdir", nil)
	return err
}

// Umask sets the permission bits the process's new files and
// directories do not get, and returns the ones before.
func (p *Process) Umask(mask fs.FileMode) (fs.FileMode, error) {
	result, err := p.request(wire.Umask, wire.Encoder(nil).U32(uint32(mask.Perm())))
	if err != nil {
		return 0, err
	}
	return fs.FileMode(result.U32()).Perm(), nil
}

// The flags of OpenFile: one of O_RDONLY, O_WRONLY and O_RDWR, with any
// of the others. They are the guest's, not those of package os, whose
// numbers are the host's.
const (
	O_RDONLY    = 0x0
	O_WRONLY    = 0x1
	O_RDWR      = 0x2
	O_CREATE    = 0x40
	O_EXCL      = 0x80
	O_TRUNC     = 0x200
	O_APPEND    = 0x400
	O_NONBLOCK  = 0x800
	O_DSYNC     = 0x1000
	O_DIRECTORY = 0x4000
	O_NOFOLLOW  = 0x8000
	O_SYNC      = 0x101000
)

// OpenFile opens a file of the guest as open(2) does for the process.
// A file it creates has the permission bits of perm, less the
// process's umask.
func (p *Process) OpenFile(name string, flag int, perm fs.FileMode) (*File, error) {
	result, err := p.onPath(name, wire.Openat, "open", fromDir().U32(uint32(flag)).U32(linuxMode(perm)))
	if err != nil {
		return nil, err
	}
	return p.opened(result, "open", name)
}

// opened is the File of a descriptor a request answered with.
func (p *Process) opened(result *wire.Decoder, verb, name string) (*File, error) {
	fd := result.U32()
	if result.Short {
		return nil, short(verb, name)
	}
	return &File{process: p, fd: fd, name: name}, nil
}

// Open opens a file of the guest for reading.
func (p *Process) Open(name string) (*File, error) { return p.OpenFile(name, O_RDONLY, 0) }

// Stat describes the file a path leads to.
func (p *Process) Stat(name string) (fs.FileInfo, error) { return p.stat(name, 0) }

// Lstat describes the file at a path, without following a symbolic
// link there.
func (p *Process) Lstat(name string) (fs.FileInfo, error) { return p.stat(name, atSymlinkNofollow) }

func (p *Process) stat(name string, flags uint32) (fs.FileInfo, error) {
	result, err := p.onPath(name, wire.Statat, "stat", fromDir().U32(flags))
	if err != nil {
		return nil, err
	}
	return decodeStat(path.Base(name), result)
}

// Mkdir makes a directory with the permission bits of perm, less the
// process's umask.
func (p *Process) Mkdir(name string, perm fs.FileMode) error {
	_, err := p.onPath(name, wire.Mkdirat, "mkdir", fromDir().U32(linuxMode(perm)))
	return err
}

// Unlink removes the name of a file that is not a directory, as
// unlink(2) does.
func (p *Process) Unlink(name string) error { return p.unlink(name, "unlink", 0) }

// Rmdir removes an empty directory, as rmdir(2) does.
func (p *Process) Rmdir(name string) error { return p.unlink(name, "rmdir", atRemovedir) }

// Remove removes a file or an empty directory, as os.Remove does.
func (p *Process) Remove(name string) error {
	err := p.unlink(name, "remove", 0)
	if errors.Is(err, EISDIR) {
		err = p.unlink(name, "remove", atRemovedir)
	}
	return err
}

func (p *Process) unlink(name, verb string, flags uint32) error {
	_, err := p.onPath(name, wire.Unlinkat, verb, fromDir().U32(flags))
	return err
}

// Rename moves a file to a new path, replacing what is there.
func (p *Process) Rename(oldname, newname string) error {
	return p.pair(wire.Renameat, "rename", oldname, newname, nil)
}

// Link makes newname another name of the file oldname.
func (p *Process) Link(oldname, newname string) error {
	return p.pair(wire.Linkat, "link", oldname, newname, wire.Encoder(nil).U32(0))
}

// pair is an operation on an old and a new path; flags, if any, come
// between the descriptors and the paths.
func (p *Process) pair(op uint32, verb, oldname, newname string, flags wire.Encoder) error {
	err := pathError(oldname)
	if err == nil {
		err = pathError(newname)
	}
	if err == nil {
		payload := append(fromDir().U32(wire.CurrentDir), flags...).String(oldname).String(newname)
		_, err = p.request(op, payload)
	}
	if err != nil {
		return &os.LinkError{Op: verb, Old: oldname, New: newname, Err: err}
	}
	return nil
}

// Symlink makes newname a symbolic link to oldname.
func (p *Process) Symlink(oldname, newname string) error {
	err := pathError(newname)
	switch {
	case err != nil:
	case len(oldname) >= maxGuestPath:
		// Linux takes a link's target of less than PATH_MAX bytes.
		err = ENAMETOOLONG
	case strings.ContainsRune(oldname, 0):
		err = EINVAL
	}
	if err == nil {
		_, err = p.request(wire.Symlinkat, fromDir().String(oldname).Rest(newname))
	}
	if err != nil {
		return &os.LinkError{Op: "symlink", Old: oldname, New: newname, Err: err}
	}
	return nil
}

// Readlink is what the symbolic link at a path points to.
func (p *Process) Readlink(name string) (string, error) {
	result, err := p.onPath(name, wire.Readlinkat, "readlink", fromDir())
	if err != nil {
		return "", err
	}
	return string(result.Rest()), nil
}

// Chmod sets the permission bits of the file a path leads to.
func (p *Process) Chmod(name string, mode fs.FileMode) error {
	_, err := p.onPath(name, wire.Fchmodat, "chmod", fromDir().U32(linuxMode(mode)))
	return err
}

// Chown sets the user and group that own the file a path leads to, as
// the guest numbers them; -1 leaves one as it is.
func (p *Process) Chown(name string, uid, gid int) error { return p.chown(name, "chown", 0, uid, gid) }

// Lchown is Chown for the file at a path, without following a symbolic
// link there.
func (p *Process) Lchown(name string, uid, gid int) error {
	return p.chown(name, "lchown", atSymlinkNofollow, uid, gid)
}

func (p *Process) chown(name, verb string, flags uint32, uid, gid int) error {
	_, err := p.onPath(name, wire.Fchownat, verb, fromDir().U32(flags).U32(ownerOnWire(uid)).U32(ownerOnWire(gid)))
	return err
}

// ownerOnWire is a user or group id for a request: -1 is the id that
// leaves the owner as it is.
func ownerOnWire(id int) uint32 {
	if id < 0 {
		return wire.KeepID
	}
	return uint32(id)
}

// Chtimes sets the access and modification times of the file a path
// leads to. A zero time leaves that one as it is.
func (p *Process) Chtimes(name string, atime, mtime time.Time) error {
	return p.chtimes(name, 0, atime, mtime)
}

// Lchtimes is Chtimes for the file at a path, without following a
// symbolic link there.
func (p *Process) Lchtimes(name string, atime, mtime time.Time) error {
	return p.chtimes(name, atSymlinkNofollow, atime, mtime)
}

func (p *Process) chtimes(name string, flags uint32, atime, mtime time.Time) error {
	_, err := p.onPath(name, wire.Utimensat, "chtimes", fromDir().U32(flags).U64(timeOnWire(atime)).U64(timeOnWire(mtime)))
	return err
}

// timeOnWire is a time for the times request: nanoseconds, or the one
// that leaves a time as it is.
func timeOnWire(t time.Time) uint64 {
	if t.IsZero() {
		return wire.KeepTime
	}
	return uint64(t.UnixNano())
}

// Pipe makes a pipe in the guest process: what is written to w is read
// from r. With Start it connects the process to a program it starts.
func (p *Process) Pipe() (r, w *File, err error) {
	result, err := p.request(wire.Pipe, nil)
	if err != nil {
		return nil, nil, &os.SyscallError{Syscall: "pipe", Err: err}
	}
	read, write := result.U32(), result.U32()
	if result.Short {
		return nil, nil, &os.SyscallError{Syscall: "pipe", Err: EIO}
	}
	return &File{process: p, fd: read, name: "|0"}, &File{process: p, fd: write, name: "|1"}, nil
}

// Dial connects to an address through the guest's network, as the
// process: the machine's NetworkConfig decides what it reaches, and a
// name is resolved by the guest's resolver. Network and address are
// those of Go's net.Dial ("tcp", "example.com:443"; "unix", a guest
// path). It waits as long as the guest's kernel does.
//
// The connection is a File of the process: Read, Write and Close.
func (p *Process) Dial(network, address string) (*File, error) {
	return p.DialTimeout(network, address, 0)
}

// DialTimeout is Dial with a timeout, as net.DialTimeout is: the guest
// gives up connecting after it (zero: no timeout of its own).
func (p *Process) DialTimeout(network, address string, timeout time.Duration) (*File, error) {
	failed := func(err error) error {
		return &net.OpError{Op: "dial", Net: network, Addr: dialAddress(address), Err: err}
	}
	if strings.ContainsRune(network, 0) || strings.ContainsRune(address, 0) {
		return nil, failed(EINVAL)
	}
	result, err := p.request(wire.Dial, wire.Encoder(nil).String(network).String(address).U64(uint64(max(timeout, 0))))
	if err != nil {
		return nil, failed(err)
	}
	fd := result.U32()
	if result.Short {
		return nil, failed(EIO)
	}
	return &File{process: p, fd: fd, name: address}, nil
}

// dialAddress is an address the guest was asked to connect to, for an
// error.
type dialAddress string

func (a dialAddress) Network() string { return "guest" }
func (a dialAddress) String() string  { return string(a) }

// Spawn describes a program for Start.
type Spawn struct {
	// Args is the program and its arguments. A program named without a
	// slash is looked up in the PATH of the program's environment.
	Args []string
	// Env is the program's environment, KEY=VALUE entries; nil is the
	// environment the process started with.
	Env []string
	// Dir is the program's working directory; empty is the process's.
	Dir string
	// Stdin, Stdout and Stderr are files of the process the program
	// gets as its standard input, output and error; nil is the
	// process's own.
	Stdin, Stdout, Stderr *File
}

// Child is a program the process started: a child process of it in the
// guest.
type Child struct {
	process *Process
	pid     uint32
}

// Start starts a program of the guest as a child of the process, with
// the process's user. It runs on the guest's processor like any program
// the guest starts, unless it is a host program itself.
//
// The child lives on when Run returns without waiting for it, as the
// children of any process that exits do.
func (p *Process) Start(spawn Spawn) (*Child, error) {
	name := ""
	if len(spawn.Args) > 0 {
		name = spawn.Args[0]
	}
	failed := func(err error) error { return &fs.PathError{Op: "exec", Path: name, Err: err} }
	if name == "" {
		return nil, failed(ENOENT)
	}
	env := spawn.Env
	if env == nil {
		env = p.session.Env
	}
	payload := wire.Encoder(nil)
	for fd, file := range []*File{spawn.Stdin, spawn.Stdout, spawn.Stderr} {
		switch {
		case file == nil:
			payload = payload.U32(uint32(fd))
		case file.process != p, file.closed.Load():
			// A closed file's descriptor is another file's now.
			return nil, failed(EBADF)
		default:
			payload = payload.U32(file.fd)
		}
	}
	for _, list := range [][]string{{spawn.Dir}, spawn.Args, env} {
		for _, s := range list {
			if strings.ContainsRune(s, 0) {
				return nil, failed(EINVAL)
			}
		}
	}
	result, err := p.request(wire.Spawn, payload.String(spawn.Dir).Strings(spawn.Args).Strings(env))
	if err != nil {
		return nil, failed(err)
	}
	pid := result.U32()
	if result.Short {
		return nil, failed(EIO)
	}
	return &Child{process: p, pid: pid}, nil
}

// Pid is the child's process id in the guest.
func (c *Child) Pid() int { return int(c.pid) }

// Wait waits for the child to end. It returns nil when the child
// exited with code 0 and an *ExitError when it ended otherwise. A child
// is waited for once.
func (c *Child) Wait() error {
	result, err := c.process.request(wire.Wait, wire.Encoder(nil).U32(c.pid))
	if err != nil {
		return &os.SyscallError{Syscall: "wait", Err: err}
	}
	signaled, code := result.U32(), int(result.U32())
	switch {
	case result.Short:
		return &os.SyscallError{Syscall: "wait", Err: EIO}
	case signaled != 0:
		return &ExitError{code: -1, signal: Signal(code)}
	case code != 0:
		return &ExitError{code: code}
	}
	return nil
}

// Signal sends the child a signal.
func (c *Child) Signal(sig Signal) error {
	if _, err := c.process.request(wire.Kill, wire.Encoder(nil).U32(c.pid).U32(uint32(sig))); err != nil {
		return &os.SyscallError{Syscall: "kill", Err: err}
	}
	return nil
}

// File is an open file of the guest process: a descriptor of that
// process, which the guest's kernel reads and writes for it.
type File struct {
	process *Process
	fd      uint32
	name    string
	// listed is what ReadDir has taken from the guest and not given
	// out yet, and ended that the guest has no more: ReadDir gives
	// entries in counts of its caller's choosing, the guest in
	// buffers.
	listed []fs.DirEntry
	ended  bool
	// closed is set by Close: the guest gives the descriptor to another
	// file then, and what is asked of this one is refused, as an
	// os.File's is, rather than done to that other file.
	closed atomic.Bool
}

// closedError is the error of an operation on a closed file, nil while
// the file is open.
func (f *File) closedError(op string) error {
	if f.closed.Load() {
		return &fs.PathError{Op: op, Path: f.name, Err: fs.ErrClosed}
	}
	return nil
}

// Name is the path the file was opened with.
func (f *File) Name() string { return f.name }

func (f *File) request(op uint32, verb string, payload []byte) (*wire.Decoder, error) {
	if err := f.closedError(verb); err != nil {
		return nil, err
	}
	return f.process.pathRequest(f.name, op, verb, payload)
}

// on starts a request on the file.
func (f *File) on() wire.Encoder { return wire.Encoder(nil).U32(f.fd) }

// Read reads from the file, at most 1 MiB at a time.
func (f *File) Read(b []byte) (int, error) {
	return f.read(b, wire.Read, f.on().U32(uint32(min(len(b), wire.IOChunk))))
}

// ReadAt reads from the file at an offset.
func (f *File) ReadAt(b []byte, off int64) (int, error) {
	done := 0
	for done < len(b) {
		want := uint32(min(len(b)-done, wire.IOChunk))
		n, err := f.read(b[done:], wire.Pread, f.on().U32(want).U64(uint64(off)+uint64(done)))
		done += n
		if err != nil {
			return done, err
		}
	}
	return done, nil
}

func (f *File) read(b []byte, op uint32, payload []byte) (int, error) {
	if err := f.closedError("read"); err != nil {
		return 0, err
	}
	if len(b) == 0 {
		return 0, nil
	}
	result, err := f.process.transfer(op, payload, nil, b)
	if err != nil {
		return 0, &fs.PathError{Op: "read", Path: f.name, Err: err}
	}
	data := result.Rest()
	if len(data) == 0 {
		return 0, io.EOF
	}
	// What was read is in b already, unless the guest gave more than
	// it was asked for.
	return copy(b, data), nil
}

// Write writes to the file.
func (f *File) Write(b []byte) (int, error) {
	return f.write(b, func(int) (uint32, []byte) { return wire.Write, f.on() })
}

// WriteAt writes to the file at an offset.
func (f *File) WriteAt(b []byte, off int64) (int, error) {
	return f.write(b, func(done int) (uint32, []byte) {
		return wire.Pwrite, f.on().U64(uint64(off) + uint64(done))
	})
}

// write sends b in requests, until all of it is written: to is the
// request for what comes after the first done bytes.
func (f *File) write(b []byte, to func(done int) (uint32, []byte)) (int, error) {
	if err := f.closedError("write"); err != nil {
		return 0, err
	}
	done := 0
	for done < len(b) {
		op, payload := to(done)
		result, err := f.process.transfer(op, payload, b[done:min(len(b), done+wire.IOChunk)], nil)
		if err != nil {
			return done, &fs.PathError{Op: "write", Path: f.name, Err: err}
		}
		n := int(result.U32())
		if result.Short {
			return done, short("write", f.name)
		}
		if n == 0 {
			return done, io.ErrShortWrite
		}
		done += n
	}
	return done, nil
}

// Seek sets the offset of the next Read or Write, as io.Seeker does.
func (f *File) Seek(offset int64, whence int) (int64, error) {
	result, err := f.request(wire.Seek, "seek", f.on().U32(uint32(whence)).U64(uint64(offset)))
	if err != nil {
		return 0, err
	}
	pos := result.U64()
	if result.Short {
		return 0, short("seek", f.name)
	}
	// A directory is read from its new position.
	f.listed, f.ended = nil, false
	return int64(pos), nil
}

// Close closes the file in the guest process.
func (f *File) Close() error {
	if f.closed.Swap(true) {
		return &fs.PathError{Op: "close", Path: f.name, Err: fs.ErrClosed}
	}
	_, err := f.process.pathRequest(f.name, wire.Close, "close", f.on())
	return err
}

// Stat describes the file.
func (f *File) Stat() (fs.FileInfo, error) {
	result, err := f.request(wire.Fstat, "stat", f.on())
	if err != nil {
		return nil, err
	}
	return decodeStat(path.Base(f.name), result)
}

// Sync has the guest commit the file to its storage.
func (f *File) Sync() error {
	_, err := f.request(wire.Fsync, "sync", f.on())
	return err
}

// Truncate changes the file's size.
func (f *File) Truncate(size int64) error {
	_, err := f.request(wire.Ftruncate, "truncate", f.on().U64(uint64(size)))
	return err
}

// Chmod sets the file's permission bits.
func (f *File) Chmod(mode fs.FileMode) error {
	_, err := f.request(wire.Fchmod, "chmod", f.on().U32(linuxMode(mode)))
	return err
}

// Chown sets the user and group that own the file, as the guest
// numbers them; -1 leaves one as it is.
func (f *File) Chown(uid, gid int) error {
	_, err := f.request(wire.Fchown, "chown", f.on().U32(ownerOnWire(uid)).U32(ownerOnWire(gid)))
	return err
}

// ReadDir reads the entries of a directory as fs.ReadDirFile does: at
// most n of them, or with n <= 0 all that are left. "." and ".." are
// left out.
func (f *File) ReadDir(n int) ([]fs.DirEntry, error) {
	if err := f.closedError("readdir"); err != nil {
		return nil, err
	}
	for !f.ended && (n <= 0 || len(f.listed) < n) {
		if err := f.list(); err != nil {
			return nil, err
		}
	}
	take := len(f.listed)
	if n > 0 {
		take = min(take, n)
		if take == 0 {
			return nil, io.EOF
		}
	}
	out := f.listed[:take:take]
	f.listed = f.listed[take:]
	return out, nil
}

// list takes the next entries of the directory from the guest, as its
// kernel gives them (struct linux_dirent64: u64 inode, u64 offset, u16
// the entry's whole length, u8 type, the name with its terminator).
func (f *File) list() error {
	const (
		room  = 64 << 10
		fixed = 19
	)
	result, err := f.request(wire.Getdents, "readdir", f.on().U32(room))
	if err != nil {
		return err
	}
	entries := result.Rest()
	f.ended = len(entries) == 0
	for len(entries) > 0 {
		if len(entries) < fixed {
			return short("readdir", f.name)
		}
		length := int(binary.LittleEndian.Uint16(entries[16:]))
		if length < fixed || length > len(entries) {
			return short("readdir", f.name)
		}
		name, _, _ := bytes.Cut(entries[fixed:length], []byte{0})
		if string(name) != "." && string(name) != ".." {
			f.listed = append(f.listed, &dirEntry{dir: f, name: string(name), kind: entries[18]})
		}
		entries = entries[length:]
	}
	return nil
}

// dirEntry is one entry ReadDir found.
type dirEntry struct {
	dir  *File
	name string
	// kind is the entry's type as the guest's kernel numbers it (d_type).
	kind byte
}

// The types of directory entries, as Linux numbers them.
const (
	dtFifo      = 1
	dtCharacter = 2
	dtDirectory = 4
	dtBlock     = 6
	dtRegular   = 8
	dtLink      = 10
	dtSocket    = 12
)

func (e *dirEntry) Name() string { return e.name }
func (e *dirEntry) IsDir() bool  { return e.kind == dtDirectory }

// Type is the entry's type. A file system that does not tell the type
// of its entries gives fs.ModeIrregular: Info tells.
func (e *dirEntry) Type() fs.FileMode {
	switch e.kind {
	case dtFifo:
		return fs.ModeNamedPipe
	case dtCharacter:
		return fs.ModeDevice | fs.ModeCharDevice
	case dtDirectory:
		return fs.ModeDir
	case dtBlock:
		return fs.ModeDevice
	case dtRegular:
		return 0
	case dtLink:
		return fs.ModeSymlink
	case dtSocket:
		return fs.ModeSocket
	}
	return fs.ModeIrregular
}

// Info describes the entry as Lstat does: through its directory while
// that is open, and by its path, the directory's name and the entry's,
// once it is closed (fs.ReadDir closes it before it returns), as os's
// entries do. The path is not cleaned: a ".." of the directory's name
// is the guest's kernel's to resolve, after the links before it.
func (e *dirEntry) Info() (fs.FileInfo, error) {
	if e.dir.closed.Load() {
		return e.dir.process.Lstat(e.dir.name + "/" + e.name)
	}
	payload := e.dir.on().U32(atSymlinkNofollow).Rest(e.name)
	result, err := e.dir.process.pathRequest(path.Join(e.dir.name, e.name), wire.Statat, "stat", payload)
	if err != nil {
		return nil, err
	}
	return decodeStat(e.name, result)
}

// FileStat is what the guest's kernel says about a file: the Sys of the
// fs.FileInfo a Process gives.
type FileStat struct {
	Dev, Ino, Nlink uint64
	// Mode is the file's type and permission bits as Linux has them
	// (st_mode).
	Mode uint32
	// Uid and Gid are the user and group that own the file, as the
	// guest numbers them.
	Uid, Gid uint32
	// Rdev is the device a device file stands for.
	Rdev uint64
	Size int64
	// Blksize is the block size the file system prefers, and Blocks the
	// number of 512-byte blocks the file takes.
	Blksize, Blocks     int64
	Atime, Mtime, Ctime time.Time
}

type fileInfo struct {
	name string
	stat FileStat
}

func (i *fileInfo) Name() string       { return i.name }
func (i *fileInfo) Size() int64        { return i.stat.Size }
func (i *fileInfo) ModTime() time.Time { return i.stat.Mtime }
func (i *fileInfo) IsDir() bool        { return i.Mode().IsDir() }
func (i *fileInfo) Sys() any           { return &i.stat }

// Mode is the Linux mode in the bits of io/fs.
func (i *fileInfo) Mode() fs.FileMode {
	mode := fs.FileMode(i.stat.Mode & 0o777)
	switch i.stat.Mode & 0o170000 {
	case 0o040000:
		mode |= fs.ModeDir
	case 0o120000:
		mode |= fs.ModeSymlink
	case 0o010000:
		mode |= fs.ModeNamedPipe
	case 0o140000:
		mode |= fs.ModeSocket
	case 0o060000:
		mode |= fs.ModeDevice
	case 0o020000:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	}
	for _, bit := range modeBits {
		if i.stat.Mode&bit.linux != 0 {
			mode |= bit.mode
		}
	}
	return mode
}

// decodeStat reads the answer of a stat request (wire.StatBytes).
func decodeStat(name string, d *wire.Decoder) (fs.FileInfo, error) {
	at := func() time.Time { return time.Unix(0, int64(d.U64())) }
	stat := FileStat{Dev: d.U64(), Ino: d.U64(), Nlink: d.U64(), Rdev: d.U64()}
	stat.Size, stat.Blksize, stat.Blocks = int64(d.U64()), int64(d.U64()), int64(d.U64())
	stat.Atime, stat.Mtime, stat.Ctime = at(), at(), at()
	stat.Mode, stat.Uid, stat.Gid = d.U32(), d.U32(), d.U32()
	if d.Short {
		return nil, short("stat", name)
	}
	return &fileInfo{name: name, stat: stat}, nil
}
