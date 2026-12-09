// Package linux runs a Linux system inside the Go process: a real Linux
// kernel translated to Go, with nothing of the host visible to it but
// what the Config grants.
package linux

import (
	"context"
	"errors"
	"fmt"
	"io"
	stdnet "net"
	"os"
	"sync"
	"time"

	"github.com/goccy/go-linux/internal/egress"
	"github.com/goccy/go-linux/internal/kernel"
	"github.com/goccy/go-linux/internal/netrule"
	"github.com/goccy/go-linux/internal/netstack"
	"github.com/goccy/go-linux/internal/session"
	"github.com/goccy/go-linux/internal/vsock"
	"github.com/goccy/go-linux/net"
)

// Config configures a machine. Each field is one domain of the
// machine's behavior, and the zero value is a machine that can do
// nothing outside itself: the small base system of the kernel bundle
// (BusyBox), no host files, no network, no host programs, and default
// limits.
//
// Mounts, Network and Programs are the only ways a machine reaches
// outside itself, each as far as it is given: files, connections and
// Go code of the host. Limits bounds what the machine may use, CPU.JIT
// lets the host map executable memory for the guest's code, and
// System.RandomizeAddresses hardens the guest's programs; the rest
// (Image, Process) is what the machine is and how its programs run.
type Config struct {
	// Image is the machine's root file system, read-only, under an
	// overlay that keeps the machine's changes in its memory: a
	// distribution the machine boots, or an OCI image whose
	// programs it runs (an OCIImage, from package oci). Nil boots the
	// base system.
	Image Image
	// Mounts are the host file systems the guest sees. Without any,
	// the machine has no access to the host's files.
	Mounts []Mount
	// Programs are programs of the host the guest runs as its own.
	// Without any, every program of the guest runs on its emulated
	// processor.
	Programs []Program
	// Network is what the machine may reach. Its zero value is no
	// network at all: the guest has only its loopback interface.
	Network NetworkConfig
	// Process is the environment programs run in.
	Process ProcessConfig
	// Limits bounds the machine and its programs.
	Limits Limits
	// CPU is how the guest's processor runs.
	CPU CPUConfig
	// System is how the guest's system is set up when it boots.
	System SystemConfig
}

// SystemConfig is how the guest's system is set up when it boots: for
// the whole machine, from its boot on. A machine restored from a
// snapshot keeps the settings of the one the snapshot was taken of.
type SystemConfig struct {
	// RandomizeAddresses lays out each process's address space anew
	// (Linux's address space layout randomization). It is off by
	// default: a program then maps where it did in earlier processes,
	// and the emulated processor reuses the code it decoded for them,
	// which starts processes and runs Exec about a quarter faster, at
	// the cost of a hardening of the guest's programs against attacks
	// from their input (not of the sandbox: the guest reaches nothing of
	// the host either way).
	RandomizeAddresses bool
}

// CPUConfig is how the guest's emulated processor runs.
type CPUConfig struct {
	// JIT lets the processor compile the guest's hot code to native
	// code of the host, which runs CPU-bound programs about 1.7 to 6
	// times as fast. It is off by default: it maps executable memory into this
	// process, and the compiler it runs takes code the guest chooses.
	// Every compiled function is proved safe on its machine code before
	// it runs (each memory access within the guest's memory, each
	// branch within the code, only the instructions the compiler emits,
	// and a return to Go within a bounded time), and the processor
	// interprets what is refused. It takes effect on arm64 Linux and
	// macOS, in a process that may map memory executable; elsewhere the
	// processor stays on its interpreter.
	JIT bool
}

// NetworkConfig is the network access of a machine: allow rules and
// deny rules, built with the net package of this module. It is
// deny-by-default: the zero value permits nothing, a matching Deny rule
// always wins, and what no Allow rule matches is denied.
//
// With at least one Allow rule the guest gets a network interface on a
// virtual subnet of its own, with a DNS server that answers for the
// names the rules allow. Its TCP connections and UDP flows leave
// through the host's sockets, each one judged by the rules; nothing
// comes in from outside but the answers. The rules see names, addresses
// and ports, not what is said inside a connection.
type NetworkConfig struct {
	// Allow lists the permitted destinations, each built with
	// net.Allow(host) or net.AllowAll and narrowed with Port.
	Allow []*net.AllowPolicy
	// Deny lists destinations to block, each built with net.Deny(host).
	Deny []*net.DenyPolicy
	// Permit decides, in Go, about the destinations no rule decides:
	// what no Allow rule matches (or an Allow rule matches but that is
	// a private address it does not allow) and no Deny rule blocks. It
	// is asked when the guest resolves a name (to.Names holds the name,
	// to.Addr and to.Port are zero), where false makes the name not
	// exist for the guest, and when it opens a TCP connection or a UDP
	// flow, where false refuses it. Nil denies them all. It may be
	// called from several goroutines at once, and may take its time:
	// the guest's connection waits (a name lookup gives up after 10 s).
	Permit func(ctx context.Context, to net.Destination) bool
	// Connect makes the host's end of a TCP connection or UDP flow the
	// rules or Permit allowed: a connection of the host's network, or
	// one to a server in this process. A UDP flow's Conn has to keep
	// datagrams apart: each Write sends one, each Read returns one. Nil
	// connects through the host's sockets.
	Connect func(ctx context.Context, to net.Destination) (stdnet.Conn, error)
	// Join is a network of machines the machine is on, and Name
	// what the others call it there, which is also the host name its
	// own programs see: letters, digits, '-', '_' and '.', 63 bytes at
	// most. A machine on a Join has a network interface whatever the
	// rules allow.
	Join *Network
	Name string
	// Aliases are other names the machine has on Join, as a docker
	// container's network aliases are (compose's service names among
	// them): letters, digits, '-', '_' and '.'. Several machines may
	// share one, which then resolves to the address of each; a member's
	// own name comes before an alias.
	Aliases []string
	// Disconnected has the machine join Join taken off it, as after
	// Network.Disconnect, until Network.Connect: from the start, none
	// finds it, not even while it boots.
	Disconnected bool
}

// ProcessConfig is the environment of the programs Exec and Command
// run. A Cmd may override each of them.
type ProcessConfig struct {
	// Env are KEY=VALUE entries set over the guest's defaults (HOME,
	// USER, PATH, ...), which for an OCI image are its own
	// environment. The host's environment is never passed on.
	Env []string
	// WorkDir is the working directory. Empty is the user's home, or
	// for an OCI image its working directory.
	WorkDir string
	// User is the account programs run as: a name, or a uid in
	// decimal. Empty is the image's default user ("user" on the distro
	// images, root on the base system, the image's own user on a
	// OCI image, where "user:group" names a group too).
	User string
}

// Limits bounds a machine.
type Limits struct {
	// MemoryBytes is the machine's RAM. Zero is DefaultMemoryBytes. The
	// kernel never gets more, and the host commits it only as the guest
	// touches it.
	MemoryBytes uint64
	// ExecTimeout, if non-zero, bounds the wall-clock time of one Exec or
	// Cmd.Run: a program still running at the deadline is hung up.
	ExecTimeout time.Duration
	// MaxExecOutputBytes, if non-zero, caps the standard output and error
	// Exec collects, together: a program that writes more is hung up.
	MaxExecOutputBytes int64
	// MaxHostPrograms is how many guest processes may run one of the
	// Config's Programs at once. Zero is DefaultMaxHostPrograms. A
	// process over the limit ends with exit code 126.
	MaxHostPrograms int
}

// DefaultMemoryBytes is the RAM of a machine whose Config sets none.
const DefaultMemoryBytes = 256 << 20

// Image is a file system image: a distribution's (an erofs or ext4
// file system labelled kwroot, as the unkernel project publishes them),
// or an OCIImage.
type Image interface {
	io.ReaderAt
	// Size is the image's size in bytes.
	Size() int64
}

// OCIImage is an Image that is not a system to boot but the root file
// system the machine's programs run in, with what it says about them:
// what an OCI image is (package oci makes them). The machine boots
// its base system and runs every program of Exec and Command in the
// image's root, as the image's user, with its environment and in its
// working directory, each of which Config.Process and a Cmd override.
//
// The image's programs are processes among themselves: they see each
// other and not the base system's, and the first process they see is an
// init that takes care of processes whose parents have ended, as with
// docker run --init.
type OCIImage interface {
	Image
	// Config is what the image says about the programs run from it.
	Config() ImageConfig
}

// ImageConfig is what an OCI image says about the programs run
// from it.
type ImageConfig struct {
	// Entrypoint and Cmd are the image's own program: the program and
	// its first arguments, and the arguments it gets when none are
	// given.
	Entrypoint []string
	Cmd        []string
	// Env are the KEY=VALUE entries of the programs' environment.
	Env []string
	// WorkingDir is the programs' working directory; empty is the
	// root.
	WorkingDir string
	// User is who the programs run as: a user's name or number, with
	// ":" and a group's if not the user's own. Empty is root.
	User string
	// ExposedPorts are the ports the image says its program listens
	// on, as the image names them ("5432/tcp"), in order. Nothing is
	// done with them: Publish makes a port reachable.
	ExposedPorts []string
	// Volumes are the directories the image says hold data that
	// outlives it. A machine keeps them like every other directory, in
	// its memory; a Mount at one keeps its files on the host.
	Volumes []string
	// StopSignal is the signal that asks the image's program to end; 0
	// is SIGTERM. Cmd.Stop sends it.
	StopSignal Signal
	// Healthcheck is how the image says to find out whether its
	// program works; nil is an image that does not say. WaitHealthy
	// runs it.
	Healthcheck *Healthcheck
}

// Healthcheck is the health check of an OCI image.
type Healthcheck struct {
	// Test is the check: "CMD" and a program with its arguments, or
	// "CMD-SHELL" and a command for the image's shell. It succeeds
	// with exit code 0.
	Test []string
	// Interval, Timeout, StartPeriod and Retries are how docker is to
	// run the check; zero is docker's default.
	Interval, Timeout, StartPeriod time.Duration
	Retries                        int
}

// ErrStopped reports use of a machine that has ended: it was closed,
// powered itself off, or its kernel panicked.
var ErrStopped = errors.New("linux: the machine has stopped")

// Machine is a running Linux machine: a Linux kernel in this process,
// with the Config it was made with.
type Machine struct {
	config Config
	kernel *kernel.Kernel

	// ran is closed when the kernel has ended; exit and fault say how.
	ran   chan struct{}
	exit  kernel.Result
	fault error

	closeOnce sync.Once
	closeErr  error

	// guest guards the guest's end of this package in the guest:
	// whether this machine has put it there, and the host's end, which
	// serves the guest processes that run it: whether it listens, the
	// Config's programs and the slots of Limits.MaxHostPrograms, and
	// the processes of FS, by their program files, until they start.
	guest     sync.Mutex
	guestDone bool
	serving   bool
	programs  programSet
	slots     chan struct{}
	sessions  map[string]*fsSession
	// imagePrograms are the sessions of the programs Cmd started in an
	// OCIImage, for KillImagePrograms: the image's init knows of a
	// program only once its session's process (enter) has asked for it,
	// which may come after the kill; ending that process ends the
	// program, or its start. Those that ended are let go as others come.
	imagePrograms []*session.Process
	// published guards the listeners of Publish, which end with the
	// machine.
	published sync.Mutex
	listeners []io.Closer
}

// New boots a machine. Without Config.Mounts, Config.Programs and
// Config.Network it returns as soon as the kernel runs, and the first
// program waits for the guest to finish booting; with them it returns
// once the guest has mounted the file systems, has the programs' files
// and configured its network.
func New(config Config) (*Machine, error) {
	return boot(config, nil, hostEgress)
}

// hostEgress carries a machine's traffic on the host's resolver and
// sockets, within the rules.
func hostEgress(access *netrule.Access, hooks egress.Hooks) netstack.Backend {
	return egress.New(access, hooks)
}

// boot is New, or Restore when a snapshot is given, with the way out of
// the machine's network given: egress makes, from the Config's rules,
// what carries the guest's traffic.
func boot(config Config, snapshot *Snapshot, carrier func(*netrule.Access, egress.Hooks) netstack.Backend) (*Machine, error) {
	cfg := kernel.Config{
		MemoryBytes:        config.Limits.MemoryBytes,
		JIT:                config.CPU.JIT,
		RandomizeAddresses: config.System.RandomizeAddresses,
	}
	if cfg.MemoryBytes == 0 && snapshot == nil {
		cfg.MemoryBytes = DefaultMemoryBytes
	}
	if config.Image != nil {
		cfg.Disks = append(cfg.Disks, kernel.Disk{Reader: config.Image, Size: config.Image.Size()})
	}
	mounts, err := resolveMounts(config.Mounts)
	if err != nil {
		return nil, err
	}
	programs, programPaths, err := resolvePrograms(config.Programs)
	if err != nil {
		return nil, err
	}
	access, err := netrule.CompilePolicies(config.Network.Allow, config.Network.Deny)
	if err != nil {
		return nil, fmt.Errorf("linux: %w", err)
	}
	peers := config.Network.Join
	if peers != nil {
		if err := validMemberName(config.Network.Name); err != nil {
			return nil, err
		}
		for _, alias := range config.Network.Aliases {
			if err := validAlias(alias); err != nil {
				return nil, err
			}
		}
	} else if config.Network.Name != "" || len(config.Network.Aliases) > 0 || config.Network.Disconnected {
		return nil, errors.New("linux: a NetworkConfig's Name, Aliases and Disconnected are of its Join, and the Config has none")
	}
	// A machine has a network device when its rules allow something,
	// Permit may, or it is on a Network. A restored machine has the one
	// it was saved with, whatever the Config says now.
	networked := !access.DeniesAll() || config.Network.Permit != nil || peers != nil
	if snapshot != nil {
		if err := snapshot.fits(config); err != nil {
			return nil, err
		}
		if networked && !snapshot.kernel.Network {
			return nil, errors.New("linux: the snapshot's machine had no network, so the restored one cannot be given one")
		}
		networked = snapshot.kernel.Network
	}
	if networked {
		cfg.Network = func(deliver func(frame []byte)) kernel.Network {
			backend := carrier(access, egress.Hooks{Permit: config.Network.Permit, Connect: config.Network.Connect})
			if peers != nil {
				backend = &networkBackend{Backend: backend, network: peers, name: config.Network.Name}
			}
			return netstack.New(backend, deliver)
		}
	}
	var k *kernel.Kernel
	var staleMounts, stalePrograms []string
	if snapshot != nil {
		k, err = kernel.Restore(cfg, snapshot.kernel)
		staleMounts, stalePrograms = snapshot.mounts, snapshot.programs
		// The saved guest configured its network when it booted.
		networked = false
	} else {
		k, err = kernel.New(cfg)
	}
	if err != nil {
		return nil, fmt.Errorf("linux: %w", err)
	}
	vm := &Machine{config: config, kernel: k, ran: make(chan struct{})}
	go func() {
		vm.exit, vm.fault = k.Run(context.Background())
		close(vm.ran)
	}()
	if peers != nil {
		if err := peers.join(config.Network.Name, config.Network.Disconnected, vm); err != nil {
			return nil, errors.Join(err, vm.Close())
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), prepareTimeout)
	defer cancel()
	// The order: the network, whose settings an image's root takes
	// over; the guest's end, which runs programs in that root; the
	// root; and in it the mounts and the programs' files.
	if networked {
		if err = vm.runSystem(ctx, networkHelper, "wait"); err != nil {
			err = fmt.Errorf("linux: network: %w", err)
		}
	}
	// A machine on a Network is called by its name there.
	if name := config.Network.Name; err == nil && name != "" {
		if err = vm.runSystem(ctx, "hostname", name); err != nil {
			err = fmt.Errorf("linux: the machine's name: %w", err)
		}
	}
	// A restored guest has its root as it was saved.
	if err == nil && snapshot == nil {
		err = vm.enterImage(ctx)
	}
	if err == nil {
		err = vm.mount(ctx, staleMounts, mounts)
	}
	if err == nil {
		err = vm.installPrograms(ctx, stalePrograms, programPaths, programs)
	}
	if err != nil {
		return nil, errors.Join(err, vm.Close())
	}
	return vm, nil
}

// fits reports why policy cannot be the Config of a machine restored
// from the snapshot, apart from its network.
func (s *Snapshot) fits(config Config) error {
	if size := config.Limits.MemoryBytes; size != 0 && size != s.kernel.MemoryBytes {
		return fmt.Errorf("linux: the snapshot's machine has %d bytes of memory, Limits.MemoryBytes asks for %d", s.kernel.MemoryBytes, size)
	}
	image, err := identify(config.Image)
	switch {
	case err != nil:
		return err
	case s.image == nil && image != nil:
		return errors.New("linux: the snapshot's machine booted the base system, the Config has an Image")
	case s.image != nil && image == nil:
		return errors.New("linux: the snapshot's machine booted an Image, the Config has none")
	case s.image != nil && *s.image != *image:
		return errors.New("linux: the Config's Image is not the one the snapshot's machine booted")
	}
	return nil
}

// Close stops the machine and releases it. Programs still running end
// with it.
func (vm *Machine) Close() error {
	vm.closeOnce.Do(func() {
		vm.closeErr = vm.kernel.Close()
		<-vm.ran
		vm.published.Lock()
		for _, listener := range vm.listeners {
			vm.closeErr = errors.Join(vm.closeErr, listener.Close())
		}
		vm.published.Unlock()
		if peers := vm.config.Network.Join; peers != nil {
			peers.leave(vm)
		}
	})
	return vm.closeErr
}

// stopped describes a machine that has ended, as an error wrapping
// ErrStopped.
func (vm *Machine) stopped() error {
	<-vm.ran
	switch {
	case vm.fault != nil:
		return fmt.Errorf("%w: %w", ErrStopped, vm.fault)
	case vm.exit.Kind == kernel.ExitPanic:
		return fmt.Errorf("%w: kernel panic: %s", ErrStopped, vm.exit.Message)
	case vm.exit.Kind == kernel.ExitHalt:
		return fmt.Errorf("%w: the guest powered off", ErrStopped)
	}
	return ErrStopped
}

// dialSession connects to the guest's session service, waiting for the
// guest to bring it up.
func (vm *Machine) dialSession(ctx context.Context) (*vsock.Conn, error) {
	const retry = 2 * time.Millisecond
	for {
		conn, err := vm.kernel.DialVsock(ctx, session.Port)
		switch {
		case err == nil:
			return conn, nil
		case errors.Is(err, vsock.ErrClosed):
			return nil, vm.stopped()
		case !errors.Is(err, vsock.ErrRefused):
			return nil, err
		}
		// Refused: the guest has not started its service yet.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-vm.kernel.Done():
			return nil, vm.stopped()
		case <-time.After(retry):
		}
	}
}

// Result is how a program run by Exec ended.
type Result struct {
	Stdout string
	Stderr string
	// ExitCode is the program's exit code, or -1 when a signal ended it.
	ExitCode int
	// Signal is the signal that ended the program, or 0.
	Signal Signal
}

// ErrOutputLimit reports a program hung up because it wrote more than
// Limits.MaxExecOutputBytes.
var ErrOutputLimit = errors.New("linux: the program's output exceeds Limits.MaxExecOutputBytes")

// Exec runs a program to its end and returns its output. A program
// that exits with a non-zero code is a Result, not an error.
func (vm *Machine) Exec(ctx context.Context, name string, args ...string) (Result, error) {
	cmd := vm.Command(name, args...)
	budget := &outputBudget{left: vm.config.Limits.MaxExecOutputBytes, limited: vm.config.Limits.MaxExecOutputBytes > 0}
	var stdout, stderr limitedBuffer
	stdout.budget, stderr.budget = budget, budget
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run(ctx)
	res := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	var exit *ExitError
	switch {
	case budget.exceeded():
		return res, ErrOutputLimit
	case errors.As(err, &exit):
		res.ExitCode, res.Signal = exit.ExitCode(), exit.Signal()
		return res, nil
	}
	return res, err
}

// OpenImageFile opens a distribution image file. Close it after the
// machines that use it.
func OpenImageFile(path string) (*ImageFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return &ImageFile{file: f, size: st.Size()}, nil
}

// ImageFile is an Image read from a file.
type ImageFile struct {
	file *os.File
	size int64
}

// ReadAt reads from the image file.
func (i *ImageFile) ReadAt(p []byte, off int64) (int, error) { return i.file.ReadAt(p, off) }

// Size is the image file's size.
func (i *ImageFile) Size() int64 { return i.size }

// Close closes the image file.
func (i *ImageFile) Close() error { return i.file.Close() }
