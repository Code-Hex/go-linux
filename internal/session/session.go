// Package session runs programs in the guest through the guest's
// session service (kwtty, AF_VSOCK port 1022 of the base initramfs): one
// connection is one program, here always on pipes (stdin, stdout and
// stderr), never on a pty.
//
// Frames, both directions: u8 type, u8 flags (bit 0: critical, a
// receiver that does not know the type must fail rather than skip it),
// u16 payload length, payload. Integers are little-endian.
package session

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
)

// Port is the AF_VSOCK port the guest's session service listens on.
const Port = 1022

const (
	frameHeaderSize = 4
	maxFramePayload = 0xffff

	flagCritical = 1

	// Frame types. OPEN, DATA, SIGNAL and EOF go to the guest; OPENED,
	// DATA, EXIT, ERROR and STDERR come from it.
	frameOpen   = 1 // to the guest
	frameOpened = 1 // from the guest
	frameData   = 2
	frameResize = 3 // to the guest
	frameExit   = 4
	frameError  = 5
	frameSignal = 6
	frameEOF    = 7
	frameStderr = 8

	protocolVersion = 1

	optionCritical = 0x80
	optionTerm     = 1
	optionEnv      = 2
	optionArg      = 3
	optionCwd      = 4
	optionPipes    = 5
	optionUser     = 7

	// featurePipes is the bit of OPENED's features that says the guest
	// runs programs on pipes.
	featurePipes = 1
	// featureUser says the guest honors the USER option.
	featureUser = 4

	exitedBySignal = 1
)

// Command describes the program to run.
type Command struct {
	// Args is the program and its arguments; the program is looked up
	// in the guest's PATH.
	Args []string
	// Env are KEY=VALUE entries set over the session's defaults.
	Env []string
	// Dir is the working directory. Empty is the user's home.
	Dir string
	// User is the account to run as: a name, or a uid in decimal. Empty
	// is the guest's default user.
	User string
	// Terminal, when set, runs the program on a terminal of the guest
	// (a pty) instead of pipes: its output and errors come as one
	// stream, Stdout, and its input has no end.
	Terminal *Terminal
}

// Terminal is the terminal a program runs on.
type Terminal struct {
	// Rows and Cols are the size of its window in characters.
	Rows, Cols uint16
	// Term is the kind of terminal, the program's TERM; empty is the
	// guest's default.
	Term string
}

// ExitStatus is how a program ended.
type ExitStatus struct {
	// Signaled says the program was ended by a signal; Code is then the
	// signal's number, else the exit code.
	Signaled bool
	Code     int
}

// ProtocolError reports a session the guest refused or broke: the text
// of its ERROR frame, or what was wrong with its frames.
type ProtocolError struct {
	Message string
}

func (e *ProtocolError) Error() string { return "session: " + e.Message }

// ErrTooLong is a request that does not fit the protocol's frames: an
// option or a payload of more than a frame holds.
var ErrTooLong = errors.New("session: too long for a frame")

// ErrClosed is what the output streams report after Close.
var ErrClosed = errors.New("session: closed")

// Conn is the connection a session runs on.
type Conn interface {
	io.ReadWriteCloser
}

// Process is a program running in the guest.
type Process struct {
	conn Conn
	// PID is the program's process id in the guest.
	PID uint32

	writeMu sync.Mutex

	stdout, stderr *pipe

	done   chan struct{}
	status ExitStatus
	err    error
}

// Start opens a session on conn and starts cmd in it. The process owns
// conn from here on.
func Start(conn Conn, cmd Command) (*Process, error) {
	if len(cmd.Args) == 0 {
		return nil, errors.Join(errors.New("session: no program to run"), conn.Close())
	}
	// OPEN: the protocol version, then the window's size in characters
	// and in pixels, which pipes ignore.
	open := binary.LittleEndian.AppendUint16(nil, protocolVersion)
	var window [8]byte
	if cmd.Terminal != nil {
		binary.LittleEndian.PutUint16(window[0:], cmd.Terminal.Rows)
		binary.LittleEndian.PutUint16(window[2:], cmd.Terminal.Cols)
	}
	open = append(open, window[:]...)
	var err error
	option := func(tag byte, value string) {
		if len(value) > maxFramePayload {
			err = fmt.Errorf("%w: an option of %d bytes", ErrTooLong, len(value))
			return
		}
		open = append(open, tag)
		open = binary.LittleEndian.AppendUint16(open, uint16(len(value)))
		open = append(open, value...)
	}
	if cmd.Terminal == nil {
		option(optionPipes|optionCritical, "")
	} else if cmd.Terminal.Term != "" {
		option(optionTerm, cmd.Terminal.Term)
	}
	option(optionUser|optionCritical, cmd.User)
	for _, kv := range cmd.Env {
		option(optionEnv|optionCritical, kv)
	}
	for _, arg := range cmd.Args {
		option(optionArg|optionCritical, arg)
	}
	if cmd.Dir != "" {
		option(optionCwd|optionCritical, cmd.Dir)
	}
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	p := &Process{conn: conn, stdout: newPipe(), stderr: newPipe(), done: make(chan struct{})}
	if err := p.writeFrame(frameOpen, open); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	typ, payload, err := readFrame(conn)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("session: waiting for the guest to open the session: %w", err), conn.Close())
	}
	switch typ {
	case frameOpened:
	case frameError:
		return nil, errors.Join(&ProtocolError{Message: string(payload)}, conn.Close())
	default:
		return nil, errors.Join(&ProtocolError{Message: fmt.Sprintf("the guest answered OPEN with a frame of type %d", typ)}, conn.Close())
	}
	if len(payload) < 14 {
		return nil, errors.Join(&ProtocolError{Message: "the guest's OPENED frame is short"}, conn.Close())
	}
	features := binary.LittleEndian.Uint32(payload[2:])
	if features&featurePipes == 0 || features&featureUser == 0 {
		return nil, errors.Join(&ProtocolError{Message: "the guest's session service cannot run programs on pipes as a given user"}, conn.Close())
	}
	p.PID = binary.LittleEndian.Uint32(payload[6:])
	go p.receive()
	return p, nil
}

func (p *Process) writeFrame(typ byte, payload []byte) error {
	if len(payload) > maxFramePayload {
		return fmt.Errorf("%w: a payload of %d bytes", ErrTooLong, len(payload))
	}
	frame := make([]byte, frameHeaderSize, frameHeaderSize+len(payload))
	frame[0] = typ
	frame[1] = flagCritical
	binary.LittleEndian.PutUint16(frame[2:], uint16(len(payload)))
	frame = append(frame, payload...)
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, err := p.conn.Write(frame)
	return err
}

func readFrame(r io.Reader) (typ byte, payload []byte, err error) {
	var head [frameHeaderSize]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	payload = make([]byte, binary.LittleEndian.Uint16(head[2:]))
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	// A frame of an unknown type is skipped by the caller, unless the
	// guest marked it critical.
	if head[1]&flagCritical != 0 && !knownFromGuest(head[0]) {
		return 0, nil, &ProtocolError{Message: fmt.Sprintf("the guest sent a critical frame of unknown type %d", head[0])}
	}
	return head[0], payload, nil
}

func knownFromGuest(typ byte) bool {
	switch typ {
	case frameOpened, frameData, frameExit, frameError, frameStderr:
		return true
	}
	return false
}

// receive reads the guest's frames until the program's exit or the end
// of the connection.
func (p *Process) receive() {
	err := p.receiveFrames()
	p.err = err
	p.stdout.close(err)
	p.stderr.close(err)
	p.conn.Close() //nolint:errcheck // the frames have ended: the session's error is theirs
	close(p.done)
}

func (p *Process) receiveFrames() error {
	for {
		typ, payload, err := readFrame(p.conn)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return &ProtocolError{Message: "the connection ended before the program's exit status"}
			}
			return err
		}
		switch typ {
		case frameData:
			p.stdout.write(payload)
		case frameStderr:
			p.stderr.write(payload)
		case frameExit:
			if len(payload) < 2 {
				return &ProtocolError{Message: "the guest's EXIT frame is short"}
			}
			p.status = ExitStatus{Signaled: payload[0] == exitedBySignal, Code: int(payload[1])}
			return nil
		case frameError:
			return &ProtocolError{Message: string(payload)}
		}
	}
}

// Stdout is the program's standard output. It ends when the program
// has exited and its output was read.
func (p *Process) Stdout() io.Reader { return p.stdout }

// Stderr is the program's standard error.
func (p *Process) Stderr() io.Reader { return p.stderr }

// Write sends bytes to the program's standard input.
func (p *Process) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		n := min(len(data), maxFramePayload)
		if err := p.writeFrame(frameData, data[:n]); err != nil {
			return written, err
		}
		data = data[n:]
		written += n
	}
	return written, nil
}

// Resize tells the program's terminal the new size of its window. A
// program on pipes has none: the guest takes no notice.
func (p *Process) Resize(rows, cols uint16) error {
	size := binary.LittleEndian.AppendUint16(nil, rows)
	size = binary.LittleEndian.AppendUint16(size, cols)
	return p.writeFrame(frameResize, append(size, 0, 0, 0, 0))
}

// CloseStdin closes the program's standard input. A program that has
// already exited has no standard input left to close: a connection that
// ended under the request is not an error here, and Wait reports a
// session that broke.
func (p *Process) CloseStdin() {
	p.writeFrame(frameEOF, nil) //nolint:errcheck // see above: Wait reports a session that broke
}

// Signal sends the program a signal, named without "SIG" ("TERM",
// "KILL"). The guest ignores names it does not know.
func (p *Process) Signal(name string) error { return p.writeFrame(frameSignal, []byte(name)) }

// Wait waits for the program's exit and returns how it ended.
func (p *Process) Wait() (ExitStatus, error) {
	<-p.done
	return p.status, p.err
}

// Done is closed when the program has exited or the session broke.
func (p *Process) Done() <-chan struct{} { return p.done }

// Close hangs the session up: a program that still runs gets SIGHUP.
func (p *Process) Close() error {
	err := p.conn.Close()
	// The frame reader may be stalled on a pipe nobody reads any more.
	p.stdout.close(ErrClosed)
	p.stderr.close(ErrClosed)
	<-p.done
	return err
}

// pipeCapacity bounds what a pipe holds for a reader that is behind.
const pipeCapacity = 256 << 10

// pipe carries one output stream from the frame reader to its reader.
// It holds at most pipeCapacity bytes: a full pipe stalls the frame
// reader, the connection's flow control then stalls the guest, and the
// program blocks in its write, as on a pipe of its own. Both output
// streams share the frame reader, so a caller must read both.
type pipe struct {
	mu   sync.Mutex
	cond *sync.Cond
	buf  []byte
	done bool
	err  error
}

func newPipe() *pipe {
	p := &pipe{}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *pipe) write(data []byte) {
	p.mu.Lock()
	for len(data) > 0 && !p.done {
		room := pipeCapacity - len(p.buf)
		if room <= 0 {
			p.cond.Wait()
			continue
		}
		n := min(room, len(data))
		p.buf = append(p.buf, data[:n]...)
		data = data[n:]
		p.cond.Broadcast()
	}
	p.mu.Unlock()
}

// close ends the stream: what is buffered stays readable, then readers
// get err, or io.EOF for nil.
func (p *pipe) close(err error) {
	p.mu.Lock()
	p.done = true
	p.err = err
	p.mu.Unlock()
	p.cond.Broadcast()
}

func (p *pipe) Read(out []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.buf) == 0 {
		if p.done {
			if p.err != nil {
				return 0, p.err
			}
			return 0, io.EOF
		}
		p.cond.Wait()
	}
	n := copy(out, p.buf)
	p.buf = p.buf[n:]
	if len(p.buf) == 0 {
		p.buf = nil
	}
	p.cond.Broadcast()
	return n, nil
}
