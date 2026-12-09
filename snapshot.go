package linux

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"

	"github.com/goccy/go-linux/internal/kernel"
)

// Snapshot is a machine saved at one moment: its memory, which holds
// every process, every file the machine keeps in memory (the changes
// over its Image, /tmp) and the kernel itself. Restore continues it in
// a new machine, any number of times; each goes its own way.
//
// What lies outside the machine is not in it. The Image is not copied:
// Restore needs the same one. Mounts are not copied: Restore mounts
// what its Config names. Connections do not survive: a restored
// machine's network connections are reset, and so are the programs that
// Exec or a Cmd of the saved machine were running, whose output had
// nowhere to go. Programs the guest runs on its own (in the background,
// detached from the Cmd that started them) run on.
//
// A Snapshot is not changed once made and may be used from several
// goroutines.
type Snapshot struct {
	kernel *kernel.Snapshot
	// image identifies the Image the machine booted; nil is the base
	// system.
	image *imageIdentity
	// mounts are the guest paths the machine had host file systems at.
	mounts []string
	// programs are the guest paths the machine had files of host
	// programs at.
	programs []string
}

// imageIdentity tells one Image from another without reading all of
// it: its size and the SHA-256 of its first bytes, where a file system
// keeps its identifier, creation time and checksum.
type imageIdentity struct {
	Size int64  `json:"size"`
	Head string `json:"head"`
}

// imageHeadBytes is how much of an Image its identity covers.
const imageHeadBytes = 64 << 10

func identify(image Image) (*imageIdentity, error) {
	if image == nil {
		return nil, nil
	}
	head := make([]byte, min(image.Size(), imageHeadBytes))
	if _, err := io.ReadFull(io.NewSectionReader(image, 0, int64(len(head))), head); err != nil {
		return nil, fmt.Errorf("linux: read the image: %w", err)
	}
	sum := sha256.Sum256(head)
	return &imageIdentity{Size: image.Size(), Head: hex.EncodeToString(sum[:])}, nil
}

// ErrSnapshotBlocked reports a snapshot the machine gave up because
// something in the guest could not be paused within two seconds: a
// program that is stopped (SIGSTOP, a debugger), or work inside the
// kernel that waits for something that does not come while the rest is
// paused. The machine runs on as before. The second kind passes: a
// machine busy with its disks or mounts refuses now and then, and
// takes the snapshot when asked again.
var ErrSnapshotBlocked = errors.New("linux: a program of the guest could not be paused for the snapshot")

// Snapshot saves the machine and lets it run on. The guest is paused
// for the copy, a few milliseconds; a program may see one system call
// that cannot be restarted (epoll_wait, sigtimedwait, a socket call
// with a timeout) fail with EINTR.
//
// The snapshot holds the memory the guest uses, not the machine's
// whole size, and not the guest's cache of Image files, which the
// guest drops for it and reads again when it needs them.
func (vm *Machine) Snapshot(ctx context.Context) (*Snapshot, error) {
	image, err := identify(vm.config.Image)
	if err != nil {
		return nil, err
	}
	// The kernel takes a snapshot request only once it has booted; the
	// guest's session service answering says that it has.
	conn, err := vm.dialSession(ctx)
	if err != nil {
		return nil, err
	}
	if err := conn.Close(); err != nil {
		return nil, err
	}
	snap, err := vm.kernel.Snapshot(ctx)
	switch {
	case errors.Is(err, kernel.ErrNotParked):
		return nil, fmt.Errorf("%w: %w", ErrSnapshotBlocked, err)
	case err != nil:
		select {
		case <-vm.kernel.Done():
			return nil, vm.stopped()
		default:
		}
		return nil, err
	}
	s := &Snapshot{kernel: snap, image: image}
	for _, m := range vm.config.Mounts {
		s.mounts = append(s.mounts, path.Clean(m.Path))
	}
	for _, p := range vm.config.Programs {
		s.programs = append(s.programs, path.Clean(p.Path))
	}
	return s, nil
}

// MemoryBytes is the RAM of the saved machine, which a restored
// machine has too.
func (s *Snapshot) MemoryBytes() uint64 { return s.kernel.MemoryBytes }

// Restore boots a machine that continues a Snapshot. The Config is the
// new machine's own, with these ties to the saved one:
//
//   - Image must be the image the saved machine booted (nil for the
//     base system).
//   - Limits.MemoryBytes must be zero or the saved machine's RAM.
//   - Network may allow something only if the saved machine had a
//     network: the kernel cannot gain the device later. A machine
//     saved with a network keeps its interface, and reaches nothing
//     when the Config allows nothing.
//
// Mounts are free: the saved machine's mounts are detached, and the
// Config's are mounted, at the same paths or others. A program that
// had a file of an old mount open, or its working directory there,
// gets errors from it.
//
// Programs are free too: the files of the saved machine's host programs
// are removed where the Config has no program, and the Config's are
// put in place. No process of a host program is in a snapshot: one that
// ran when it was taken ends in the restored machine with exit code
// 126.
//
// The restored guest's wall clock is the host's and its random number
// generator is reseeded, so two machines restored from one Snapshot do
// not share their random numbers.
func Restore(s *Snapshot, config Config) (*Machine, error) {
	return boot(config, s, hostEgress)
}

const (
	snapshotMagic   = "go-linux snapshot\n"
	snapshotVersion = 1
	// maxSnapshotHeader bounds the header of a snapshot file.
	maxSnapshotHeader = 1 << 20
)

// snapshotHeader is the header of a snapshot file, as JSON: everything
// but the memory's content.
type snapshotHeader struct {
	Version     int               `json:"version"`
	Kernel      string            `json:"kernel"`
	MemoryBytes uint64            `json:"memoryBytes"`
	MonotonicNs uint64            `json:"monotonicNs"`
	Vsock       kernel.VsockState `json:"vsock"`
	Network     bool              `json:"network"`
	Image       *imageIdentity    `json:"image,omitempty"`
	Mounts      []string          `json:"mounts,omitempty"`
	Programs    []string          `json:"programs,omitempty"`
	// Runs is the number of memory runs that follow the header.
	Runs int `json:"runs"`
}

// WriteTo writes the snapshot: a header, then the memory the machine
// used, uncompressed. ReadSnapshot reads it back.
func (s *Snapshot) WriteTo(w io.Writer) (int64, error) {
	k := s.kernel
	header, err := json.Marshal(snapshotHeader{
		Version: snapshotVersion, Kernel: k.Kernel, MemoryBytes: k.MemoryBytes, MonotonicNs: k.MonotonicNs,
		Vsock: k.Vsock, Network: k.Network, Image: s.image, Mounts: s.mounts, Programs: s.programs, Runs: len(k.Pages),
	})
	if err != nil {
		return 0, err
	}
	var written int64
	write := func(p []byte) error {
		n, err := w.Write(p)
		written += int64(n)
		return err
	}
	head := append([]byte(snapshotMagic), binary.LittleEndian.AppendUint32(nil, uint32(len(header)))...)
	if err := write(append(head, header...)); err != nil {
		return written, err
	}
	for _, run := range k.Pages {
		var prefix [16]byte
		binary.LittleEndian.PutUint64(prefix[0:], run.Offset)
		binary.LittleEndian.PutUint64(prefix[8:], uint64(len(run.Data)))
		if err := write(prefix[:]); err != nil {
			return written, err
		}
		if err := write(run.Data); err != nil {
			return written, err
		}
	}
	return written, nil
}

// ReadSnapshot reads a snapshot WriteTo wrote. A file that is not one,
// or that another kernel build wrote, is an error.
//
// A snapshot is the whole guest: restoring one from an untrusted source
// runs that source's programs in the machine. The machine's Config
// confines them like any other guest.
func ReadSnapshot(r io.Reader) (*Snapshot, error) {
	magic := make([]byte, len(snapshotMagic)+4)
	if _, err := io.ReadFull(r, magic); err != nil || string(magic[:len(snapshotMagic)]) != snapshotMagic {
		return nil, errors.New("linux: not a snapshot")
	}
	size := binary.LittleEndian.Uint32(magic[len(snapshotMagic):])
	if size > maxSnapshotHeader {
		return nil, errors.New("linux: the snapshot's header is too large")
	}
	raw := make([]byte, size)
	if _, err := io.ReadFull(r, raw); err != nil {
		return nil, fmt.Errorf("linux: read the snapshot: %w", err)
	}
	var header snapshotHeader
	if err := json.Unmarshal(raw, &header); err != nil {
		return nil, fmt.Errorf("linux: the snapshot's header: %w", err)
	}
	if header.Version != snapshotVersion {
		return nil, fmt.Errorf("linux: snapshot version %d is not supported", header.Version)
	}
	k := &kernel.Snapshot{
		Kernel: header.Kernel, MemoryBytes: header.MemoryBytes, MonotonicNs: header.MonotonicNs,
		Vsock: header.Vsock, Network: header.Network,
	}
	if header.Runs < 0 || uint64(header.Runs) > header.MemoryBytes {
		return nil, errors.New("linux: the snapshot's run count is out of range")
	}
	left := header.MemoryBytes
	for range header.Runs {
		var prefix [16]byte
		if _, err := io.ReadFull(r, prefix[:]); err != nil {
			return nil, fmt.Errorf("linux: read the snapshot: %w", err)
		}
		length := binary.LittleEndian.Uint64(prefix[8:])
		if length > left {
			return nil, errors.New("linux: the snapshot holds more memory than its machine has")
		}
		left -= length
		// The buffer grows with what arrives, so a header that claims
		// a large run costs no more memory than the file has bytes.
		var data bytes.Buffer
		if _, err := io.CopyN(&data, r, int64(length)); err != nil {
			return nil, fmt.Errorf("linux: read the snapshot: %w", err)
		}
		k.Pages = append(k.Pages, kernel.PageRun{Offset: binary.LittleEndian.Uint64(prefix[0:]), Data: data.Bytes()})
	}
	if err := k.Validate(); err != nil {
		return nil, fmt.Errorf("linux: %w", err)
	}
	s := &Snapshot{kernel: k, image: header.Image}
	for _, m := range header.Mounts {
		if _, err := guestMountPath(m); err != nil {
			return nil, fmt.Errorf("linux: the snapshot's mounts: %w", err)
		}
		s.mounts = append(s.mounts, m)
	}
	for _, p := range header.Programs {
		if _, err := guestProgramPath(p); err != nil {
			return nil, fmt.Errorf("linux: the snapshot's programs: %w", err)
		}
		s.programs = append(s.programs, p)
	}
	return s, nil
}
