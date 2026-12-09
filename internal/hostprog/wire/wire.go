// Package wire is the protocol between a guest process that has its
// program run by the host and the host: what the guest's end
// (internal/hostprog/guest) and the host's end (internal/hostprog) both
// speak.
//
// The guest's kernel runs the guest's end for an executable file that
// starts with Magic (binfmt_misc). It connects to the host's Port
// (AF_VSOCK) and sends Start: who the process is and the file it was
// run for. From then on the host sends requests, each an operation the
// guest's end carries out as the process it is, with its descriptors,
// working directory and credentials, and answers with one Reply. A
// request that has to wait (a read for input that has not come, a write
// to a full pipe, Wait, Dial) holds up no other; the others are carried
// out one after another, in the order they were sent. (Opening a FIFO
// waits for its other end like any open, and does hold up the rest.)
// Exit ends the process.
//
// A frame is a u32 operation, a u32 request number, a u32 payload
// length and the payload. A reply has the number of its request; Start
// and Exit have none. Integers are little-endian, a string is a u32
// length and its bytes, and "rest" is what remains of the payload.
package wire

import (
	"encoding/binary"
	"fmt"
	"io"
)

const (
	// Port is the AF_VSOCK port of the host the guest's end connects to.
	Port = 1019
	// ForwardPort is the AF_VSOCK port of the guest on which the
	// guest's end takes the host's connections to addresses of the
	// guest: the host sends one frame, Dial with its payload, gets one
	// Reply, and from there on the connection is the one to the
	// address: its bytes for a stream ("tcp", "unix"), and for
	// datagrams ("udp") each datagram behind its length as a u16.
	ForwardPort = 1018
	// MaxDatagram is the largest datagram a forwarded connection
	// carries.
	MaxDatagram = 0xffff
	// HostCID is the host's address for the guest.
	HostCID = 2
	// Version is the protocol's version, the first field of Start.
	Version = 1
	// Magic is how a program's file starts. The rest of the file names
	// the program to the host.
	Magic = "\x7fgo-linux-program\n"
	// MaxProgramFile is the largest file of a program: the guest's end sends
	// no more of a file than this and one byte, which makes it no
	// program's.
	MaxProgramFile = 8 << 10
	// IOChunk is the most one read or write request carries.
	IOChunk = 1 << 20
	// MaxFrame is the largest payload either side accepts.
	MaxFrame = IOChunk + 64<<10
	// CannotRun is the exit code of a process whose program could not
	// be run: the guest's end could not reach the host, or the host refused.
	CannotRun = 126
	// CopyErrnoBase and the Linux error number a copy of the guest's
	// end failed with are the copy's exit code, for error numbers below
	// CopyWithoutErrno-CopyErrnoBase; the codes below the base are those
	// a Go program ends with by itself (2 for a panic).
	CopyErrnoBase = 64
	// CopyWithoutErrno is the exit code of the guest's copy for a
	// failure without a Linux error number.
	CopyWithoutErrno = 255
	// CurrentDir is the descriptor that stands for the working
	// directory in path operations (AT_FDCWD).
	CurrentDir = ^uint32(99)
	// KeepID is the user or group id that leaves the owner as it is.
	KeepID = ^uint32(0)
	// KeepTime is the time, in nanoseconds, that leaves a file's time
	// as it is.
	KeepTime = ^uint64(1)
	// StatBytes is the size of a stat result: u64 device, inode, link
	// count, device number, size, block size, blocks, access,
	// modification and change time in nanoseconds, then u32 mode, user
	// and group.
	StatBytes = 92
)

// Operations of the connection itself.
const (
	// Start, from the guest: u32 version, string file, u32 pid, parent
	// pid, user, effective user, group, effective group, u32 argc,
	// strings, u32 envc, strings.
	Start = 1
	// Reply, from the guest: u32 Linux error number, then the result if
	// that is zero.
	Reply = 2
	// Exit, from the host: u32 status, then rest a message for the
	// process's standard error.
	Exit = 3
)

// Requests of the host. A descriptor is a u32; dirfd is one a path
// starts from when it is relative, CurrentDir for the working
// directory.
const (
	Read      = 16 // fd, u32 len -> bytes
	Pread     = 17 // fd, u32 len, u64 offset -> bytes
	Write     = 18 // fd, rest bytes -> u32 written
	Pwrite    = 19 // fd, u64 offset, rest bytes -> u32 written
	Seek      = 20 // fd, u32 whence, u64 offset -> u64 position
	Close     = 21 // fd
	Fstat     = 22 // fd -> stat
	Ftruncate = 23 // fd, u64 size
	Fsync     = 24 // fd
	Fchmod    = 25 // fd, u32 mode
	Fchown    = 26 // fd, u32 user, u32 group
	Getdents  = 27 // fd, u32 room -> the kernel's directory entries (linux_dirent64)

	Openat     = 32 // dirfd, u32 flags, u32 mode, rest path -> fd
	Statat     = 33 // dirfd, u32 at flags, rest path -> stat
	Mkdirat    = 34 // dirfd, u32 mode, rest path
	Unlinkat   = 35 // dirfd, u32 at flags, rest path
	Renameat   = 36 // old dirfd, new dirfd, string old, string new
	Linkat     = 37 // old dirfd, new dirfd, u32 at flags, string old, string new
	Symlinkat  = 38 // dirfd, string target, string path
	Readlinkat = 39 // dirfd, rest path -> bytes
	Utimensat  = 40 // dirfd, u32 at flags, u64 access time, u64 modification time, rest path
	Fchmodat   = 41 // dirfd, u32 mode, rest path
	Fchownat   = 42 // dirfd, u32 at flags, u32 user, u32 group, rest path

	Chdir  = 48 // rest path
	Getcwd = 49 // -> bytes
	Umask  = 50 // u32 mask -> u32 the mask before

	// Spawn starts a program as a child of the process: u32 stdin,
	// stdout and stderr descriptors, string working directory (empty:
	// the process's), u32 argc, strings, u32 envc, strings -> u32 pid.
	// A name without a slash is looked up in the PATH of the given
	// environment.
	Spawn = 56
	Wait  = 57 // u32 pid -> u32 1 if a signal ended it, u32 exit code or signal
	Kill  = 58 // u32 pid, u32 signal
	Pipe  = 59 // -> fd to read from, fd to write to
	// Dial connects a socket through the guest's network: string
	// network, string address (as Go's net.Dial takes them), u64
	// timeout in nanoseconds (zero: none) -> fd.
	Dial = 60
)

// HeaderBytes is the size of a frame's header.
const HeaderBytes = 12

// AppendFrame appends one frame to b.
func AppendFrame(b []byte, op, id uint32, payload []byte) []byte {
	b = binary.LittleEndian.AppendUint32(b, op)
	b = binary.LittleEndian.AppendUint32(b, id)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(payload)))
	return append(b, payload...)
}

// readAhead is how much memory a frame gets before any of its payload
// has arrived.
const readAhead = 64 << 10

// ReadFrame reads one frame. The sender names the payload's size: its
// memory is taken as its bytes arrive, not on the sender's word.
func ReadFrame(r io.Reader) (op, id uint32, payload []byte, err error) {
	op, id, size, err := ReadHeader(r)
	if err != nil {
		return 0, 0, nil, err
	}
	payload, err = ReadPayload(r, size, nil)
	return op, id, payload, err
}

// ReadHeader reads a frame's header: its operation, its request number
// and the size of the payload that follows.
func ReadHeader(r io.Reader) (op, id uint32, size int, err error) {
	var header [HeaderBytes]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, 0, 0, err
	}
	payload := binary.LittleEndian.Uint32(header[8:])
	if payload > MaxFrame {
		return 0, 0, 0, fmt.Errorf("a frame of %d bytes", payload)
	}
	return binary.LittleEndian.Uint32(header[:]), binary.LittleEndian.Uint32(header[4:]), int(payload), nil
}

// ReadPayload reads size bytes of a frame's payload, into buf if they
// fit there, and else into memory taken as the bytes arrive.
func ReadPayload(r io.Reader, size int, buf []byte) ([]byte, error) {
	// No further than buf's length: what lies behind it in its array is
	// not this function's to write.
	payload := buf[:0:len(buf)]
	if cap(payload) < min(size, readAhead) {
		payload = make([]byte, 0, min(size, readAhead))
	}
	for len(payload) < size {
		if len(payload) == cap(payload) {
			payload = append(payload, 0)[:len(payload)]
		}
		room := payload[len(payload):min(cap(payload), size)]
		n, err := io.ReadFull(r, room)
		payload = payload[:len(payload)+n]
		if err != nil {
			return nil, err
		}
	}
	return payload, nil
}

// Encoder builds a payload.
type Encoder []byte

func (e Encoder) U32(v uint32) Encoder  { return binary.LittleEndian.AppendUint32(e, v) }
func (e Encoder) U64(v uint64) Encoder  { return binary.LittleEndian.AppendUint64(e, v) }
func (e Encoder) Rest(s string) Encoder { return append(e, s...) }
func (e Encoder) String(s string) Encoder {
	return append(e.U32(uint32(len(s))), s...)
}

func (e Encoder) Strings(list []string) Encoder {
	e = e.U32(uint32(len(list)))
	for _, s := range list {
		e = e.String(s)
	}
	return e
}

// Decoder reads a payload front to back. Short is set once it was
// asked for more than there is, and what it gives from then on is zero.
type Decoder struct {
	rest  []byte
	Short bool
}

// Decode starts reading a payload.
func Decode(payload []byte) *Decoder { return &Decoder{rest: payload} }

// Bytes are the next n bytes.
func (d *Decoder) Bytes(n int) []byte {
	if n < 0 || len(d.rest) < n {
		d.Short = true
		d.rest = nil
		return nil
	}
	b := d.rest[:n]
	d.rest = d.rest[n:]
	return b
}

func (d *Decoder) U32() uint32 {
	if b := d.Bytes(4); b != nil {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}

func (d *Decoder) U64() uint64 {
	if b := d.Bytes(8); b != nil {
		return binary.LittleEndian.Uint64(b)
	}
	return 0
}

func (d *Decoder) String() string {
	n := d.U32()
	if uint64(n) > uint64(len(d.rest)) {
		d.Short = true
		d.rest = nil
		return ""
	}
	return string(d.Bytes(int(n)))
}

// Strings is a counted list of strings.
func (d *Decoder) Strings() []string {
	n := d.U32()
	var out []string
	for range n {
		s := d.String()
		if d.Short {
			return nil
		}
		out = append(out, s)
	}
	return out
}

// Rest is what remains.
func (d *Decoder) Rest() []byte {
	b := d.rest
	d.rest = nil
	return b
}

// WriteDatagram writes one datagram of a forwarded connection, in one
// write.
func WriteDatagram(w io.Writer, datagram []byte) error {
	if len(datagram) > MaxDatagram {
		return fmt.Errorf("a datagram of %d bytes", len(datagram))
	}
	framed := make([]byte, 2, 2+len(datagram))
	binary.LittleEndian.PutUint16(framed, uint16(len(datagram)))
	_, err := w.Write(append(framed, datagram...))
	return err
}

// ReadDatagram reads one datagram of a forwarded connection into buf,
// which has room for the largest, and returns its length.
func ReadDatagram(r io.Reader, buf []byte) (int, error) {
	var length [2]byte
	if _, err := io.ReadFull(r, length[:]); err != nil {
		return 0, err
	}
	n := int(binary.LittleEndian.Uint16(length[:]))
	if n > len(buf) {
		return 0, fmt.Errorf("a datagram of %d bytes for a buffer of %d", n, len(buf))
	}
	if _, err := io.ReadFull(r, buf[:n]); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, err
	}
	return n, nil
}
