// Package kernel hosts the Linux kernel that linuxwasm2go carries: it
// provides every import the kernel module declares (a WASI preview 1
// subset, task switching, and the device hooks) and drives the boot.
package kernel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goccy/linuxwasm2go"
	"github.com/goccy/linuxwasm2go/base"
)

const pageSize = 65536

// Config describes one kernel instance.
type Config struct {
	// MemoryBytes is the guest RAM size, rounded up to the wasm page
	// size. The kernel image itself lives in this memory.
	MemoryBytes uint64
	// Cmdline is the kernel command line. Empty selects the one the
	// kernel bundle was built with.
	Cmdline string
	// RandomizeAddresses has the base initramfs's init turn the
	// guest's address space layout randomization on, which it otherwise
	// turns off (kw.aslr=1 on the command line). Restore does not use
	// it: the kernel has booted.
	RandomizeAddresses bool
	// Initrd is the initramfs (a cpio archive). Nil selects the base
	// initramfs of the kernel bundle.
	Initrd []byte
	// Disks are the guest's block devices, /dev/wda onwards. The base
	// initramfs boots the one whose volume is labelled kwroot as the
	// distro image, under an overlay kept in memory.
	Disks []Disk
	// Console receives everything the guest writes to its console. Nil
	// discards it.
	Console io.Writer
	// Network makes the host's end of the guest's network device; it
	// is given the function that queues an Ethernet frame for the
	// guest. Nil leaves the guest without a network device.
	Network func(deliver func(frame []byte)) Network
	// JIT lets the guest CPU compile its hot code to native code (see
	// jit.go). It takes effect only where package jit runs: arm64 on
	// Linux and macOS, in a process that may map memory executable.
	JIT bool
}

// ExitKind says how a kernel run ended.
type ExitKind int

const (
	// ExitHalt is an orderly end: power off, halt or restart.
	ExitHalt ExitKind = iota
	// ExitPanic is a kernel panic; Result.Message has its text.
	ExitPanic
	// ExitStopped is a stop requested by the host (context cancellation).
	ExitStopped
)

// Result is how a kernel run ended.
type Result struct {
	Kind ExitKind
	// Code is the kernel's exit code for ExitHalt and ExitPanic
	// (0 power off, 1 halt, 2 restart, 253 panic).
	Code int32
	// Message is the panic text for ExitPanic.
	Message string
}

// Kernel is one booted (or bootable) kernel instance.
type Kernel struct {
	cfg Config
	mod *base.Module
	// entry is where the kernel starts running: its boot, or the
	// resumption of a snapshot.
	entry func(*base.Module)
	// start is the host time of the kernel's monotonic clock's zero.
	start time.Time

	wasi  *wasi
	tasks *tasks
	jit   *jitHost
	vsock *vsockDevice
	net   *netDevice

	// pendingIRQs are interrupt bits raised by the host and not yet
	// written into the kernel's word (see raiseIRQ).
	pendingIRQs atomic.Uint32

	// done is closed once the kernel has exited or was stopped. Every
	// suspension point of the kernel watches it and unwinds its stack.
	done    chan struct{}
	started atomic.Bool
	// starting is held while Run starts the first task, so that Close
	// waits for the tasks only once that task is among them.
	starting sync.Mutex
	exitOnce sync.Once
	result   Result
	fault    error

	// wake ends an idle wait early (console input, a stop).
	wake chan struct{}

	// release gives the guest's memory back once, however many
	// callers close the kernel.
	release sync.Once

	// snapshots holds the Snapshot call that waits for the kernel's
	// snapshot point; it has room for one.
	snapshots chan *snapshotRequest

	inputMu sync.Mutex
	input   []byte
}

// New instantiates the kernel without running it.
func New(cfg Config) (*Kernel, error) {
	if cfg.MemoryBytes < linuxwasm2go.InitialMemoryBytes {
		return nil, fmt.Errorf("kernel: MemoryBytes %d is below the kernel image size %d", cfg.MemoryBytes, uint64(linuxwasm2go.InitialMemoryBytes))
	}
	size := (cfg.MemoryBytes + pageSize - 1) / pageSize * pageSize
	if len(cfg.Disks) > maxDisks {
		return nil, fmt.Errorf("kernel: %d disks given, the kernel takes at most %d", len(cfg.Disks), maxDisks)
	}
	for i, disk := range cfg.Disks {
		if disk.Reader == nil || disk.Size <= 0 || disk.Size%blockSectorSize != 0 {
			return nil, fmt.Errorf("kernel: disk %d needs a Reader and a size that is a positive multiple of %d bytes", i, blockSectorSize)
		}
	}
	if cfg.Cmdline == "" {
		cfg.Cmdline = linuxwasm2go.Cmdline
	}
	if cfg.RandomizeAddresses {
		// The base initramfs's /init reads kw.aslr from the command line
		// and writes kernel.randomize_va_space from it: 2 for 1, else 0.
		cfg.Cmdline += " kw.aslr=1"
	}
	if cfg.Initrd == nil {
		cfg.Initrd = linuxwasm2go.Initrd
	}
	if cfg.Console == nil {
		cfg.Console = io.Discard
	}
	k := &Kernel{
		cfg:       cfg,
		entry:     linuxwasm2go.Start,
		start:     time.Now(),
		done:      make(chan struct{}),
		wake:      make(chan struct{}, 1),
		snapshots: make(chan *snapshotRequest, 1),
	}
	k.wasi = newWASI(k)
	k.tasks = newTasks(k)
	k.jit = newJITHost(k)
	k.vsock = newVsockDevice(k)
	if cfg.Network != nil {
		k.net = &netDevice{k: k}
		k.net.attach(cfg.Network(k.net.deliver))
	}
	// The kernel imports its memory: the host decides its size, and the
	// kernel sizes its RAM from memory.size at boot. The instance starts
	// with the kernel image's pages and is grown to the configured size
	// before anything runs; MaxMem then keeps the guest from growing it.
	mod, err := instantiate(k, size)
	if err != nil {
		return nil, err
	}
	mod.MaxMem = size
	if grow := (size - linuxwasm2go.InitialMemoryBytes) / pageSize; linuxwasm2go.GrowMemory(mod, int32(grow)) < 0 {
		return nil, fmt.Errorf("kernel: cannot give the guest %d bytes of memory", size)
	}
	k.mod = mod
	return k, nil
}

// instantiate makes the kernel's module instance with room for size
// bytes of memory. The generated constructor panics when the host has
// no address space left for the memory; that is the caller's error to
// handle, not the end of the process.
func instantiate(k *Kernel, size uint64) (mod *base.Module, err error) {
	defer func() {
		if r := recover(); r != nil {
			mod, err = nil, fmt.Errorf("kernel: cannot make the guest's memory: %v", r)
		}
	}()
	return linuxwasm2go.NewWithWASIReserve(k.wasi, env{}, &devices{k: k}, int(size)), nil
}

// Run boots the kernel, or resumes the snapshot it was restored from,
// and returns when it exits, panics, is closed or ctx ends. A kernel
// runs once: a second Run reports an error.
func (k *Kernel) Run(ctx context.Context) (Result, error) {
	if !k.started.CompareAndSwap(false, true) {
		return Result{}, errors.New("kernel: Run called more than once")
	}
	stop := context.AfterFunc(ctx, func() {
		k.exit(Result{Kind: ExitStopped})
	})
	defer stop()
	k.starting.Lock()
	if !k.exited() {
		k.tasks.spawn(func() { k.entry(k.mod) })
	}
	k.starting.Unlock()
	<-k.done
	if k.fault != nil {
		return Result{}, k.fault
	}
	return k.result, nil
}

// Close stops the kernel if it still runs, waits until every kernel
// task has left guest code, after which nothing touches the guest
// memory any more, and gives the memory back. A running task leaves
// at its next entry into the host (a task switch, the idle wait, a
// yield or a clock read), or where the kernel's code next takes a
// slice of steps, within 65536 steps (base.Module.Interrupt): a
// kernel that runs a loop without entering the host, as one whose
// memory a guest program corrupted might, is stopped there too.
func (k *Kernel) Close() error {
	k.exit(Result{Kind: ExitStopped})
	k.mod.Interrupt()
	// A Run that is starting has started its first task or seen the
	// exit before the tasks are waited for.
	k.starting.Lock()
	k.starting.Unlock() //nolint:staticcheck // empty on purpose (SA2001): it waits for a Run that is starting
	k.tasks.running.Wait()
	// The guest's memory is address space reserved for its largest
	// size plus guard pages; it goes back now rather than when the
	// garbage collector gets to the instance.
	k.release.Do(func() {
		linuxwasm2go.ReleaseMemory(k.mod)
		k.jit.release()
	})
	return nil
}

// Done is closed once the kernel has exited, panicked or was stopped.
func (k *Kernel) Done() <-chan struct{} { return k.done }

// Input queues console input for the guest.
func (k *Kernel) Input(p []byte) {
	k.inputMu.Lock()
	k.input = append(k.input, p...)
	k.inputMu.Unlock()
	k.wakeIdle()
}

func (k *Kernel) wakeIdle() {
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

// exit records how the kernel ended. Only the first call counts.
func (k *Kernel) exit(r Result) {
	k.exitOnce.Do(func() {
		k.result = r
		close(k.done)
		k.closeDevices()
	})
}

// closeDevices ends the host's side of the devices that hold
// connections.
func (k *Kernel) closeDevices() {
	k.vsock.host.Close()
	if k.net != nil {
		k.net.host.Close()
	}
}

// fail records a host-side failure (a trap in the kernel or a broken
// host invariant) as the outcome of the run.
func (k *Kernel) fail(err error) {
	k.exitOnce.Do(func() {
		k.fault = err
		close(k.done)
		k.closeDevices()
	})
}

func (k *Kernel) exited() bool {
	select {
	case <-k.done:
		return true
	default:
		return false
	}
}

// monotonicNs is the kernel's monotonic clock: nanoseconds since the
// instance was made.
func (k *Kernel) monotonicNs() uint64 {
	return uint64(time.Since(k.start))
}

var errTrap = errors.New("kernel: trap")

type env struct{}
