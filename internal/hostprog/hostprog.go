// Package hostprog is the host's end of the connection a guest process
// opens to have its program run by the host (the protocol: package
// wire; the guest's end: the program in guest, which the machine
// carries built for the guest's processor as Guest).
package hostprog

import (
	"bufio"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/goccy/go-linux/internal/hostprog/wire"
)

// Guest is the guest's end, an executable for the guest (Linux on
// arm64) built from the package guest: `make guest`.
//
//go:embed guest.linux-arm64
var Guest []byte

// ErrClosed reports a connection that has ended: the guest process is
// gone, or the machine is.
var ErrClosed = errors.New("hostprog: the guest process is gone")

// ErrTooLong is a request larger than a frame holds (wire.MaxFrame),
// which Request refuses without sending it.
var ErrTooLong = errors.New("hostprog: larger than a frame")

// Session is one guest process that waits for its program to run.
type Session struct {
	// File is the content of the file the process was run for.
	File []byte
	// Args are the program's arguments, the first the name it was
	// called by.
	Args []string
	// Env is the process's environment, KEY=VALUE entries.
	Env []string
	// Who the process is to the guest.
	Pid, ParentPid, Uid, EffectiveUid, Gid, EffectiveGid uint32

	conn io.ReadWriteCloser
	r    *bufio.Reader

	// requests guards the requests that wait for their reply, by their
	// number, and the number of the last one.
	requests sync.Mutex
	waiting  map[uint32]request
	last     uint32
	// done is closed when the connection has ended, with why in cause.
	done  chan struct{}
	cause error
	// write keeps frames sent from several goroutines apart.
	write sync.Mutex
}

// request is a request that waits for its reply.
type request struct {
	// into is where the caller wants the reply's result.
	into  []byte
	reply chan reply
}

type reply struct {
	errno  uint32
	result []byte
}

// Accept reads the start of a connection the guest's end opened.
func Accept(conn io.ReadWriteCloser) (*Session, error) {
	s := &Session{conn: conn, r: bufio.NewReader(conn), waiting: map[uint32]request{}, done: make(chan struct{})}
	op, _, payload, err := wire.ReadFrame(s.r)
	if err != nil {
		return nil, fmt.Errorf("hostprog: %w", err)
	}
	if op != wire.Start {
		return nil, fmt.Errorf("hostprog: the connection starts with operation %d", op)
	}
	d := wire.Decode(payload)
	if v := d.U32(); v != wire.Version && !d.Short {
		return nil, fmt.Errorf("hostprog: protocol version %d, not %d", v, wire.Version)
	}
	s.File = []byte(d.String())
	s.Pid, s.ParentPid = d.U32(), d.U32()
	s.Uid, s.EffectiveUid = d.U32(), d.U32()
	s.Gid, s.EffectiveGid = d.U32(), d.U32()
	s.Args, s.Env = d.Strings(), d.Strings()
	if d.Short {
		return nil, errors.New("hostprog: the start of the connection is cut short")
	}
	return s, nil
}

// Serve starts taking the guest's replies. Requests come after it.
func (s *Session) Serve() {
	go func() {
		s.cause = s.serve()
		close(s.done)
		s.conn.Close() //nolint:errcheck // the replies have ended: the session's error is theirs (cause)
	}()
}

// serve hands each reply to its request, until the connection ends or
// the guest sends what is no reply to a request.
func (s *Session) serve() error {
	for {
		op, id, size, err := wire.ReadHeader(s.r)
		if err != nil {
			return fmt.Errorf("hostprog: %w", err)
		}
		if op != wire.Reply {
			return fmt.Errorf("hostprog: operation %d where a reply belongs", op)
		}
		s.requests.Lock()
		asked, ok := s.waiting[id]
		delete(s.waiting, id)
		s.requests.Unlock()
		if !ok {
			return errors.New("hostprog: a reply to no request")
		}
		// The error number, then the result, read where the request
		// wants it.
		var errno [4]byte
		if size < len(errno) {
			return errors.New("hostprog: a reply without its error number")
		}
		if _, err := io.ReadFull(s.r, errno[:]); err != nil {
			return fmt.Errorf("hostprog: %w", err)
		}
		result, err := wire.ReadPayload(s.r, size-len(errno), asked.into)
		if err != nil {
			return fmt.Errorf("hostprog: %w", err)
		}
		asked.reply <- reply{errno: binary.LittleEndian.Uint32(errno[:]), result: result}
	}
}

// Done is closed when the connection has ended.
func (s *Session) Done() <-chan struct{} { return s.done }

// Request has the guest process do one operation and returns its
// result, or the Linux error number the operation failed with. The
// error is ErrClosed once the guest process is gone, and ErrTooLong for
// a request larger than a frame, which is not sent. Requests made side
// by side are carried out side by side.
//
// The request's payload is payload and then data, and its result is in
// into when it fits there: what a write writes and what a read reads
// are not copied on their way.
func (s *Session) Request(op uint32, payload, data, into []byte) (result []byte, errno uint32, err error) {
	// A request that cannot go out leaves the session as it is.
	if err := frameFits(payload, data); err != nil {
		return nil, 0, err
	}
	asked := request{into: into, reply: make(chan reply, 1)}
	s.requests.Lock()
	s.last++
	id := s.last
	s.waiting[id] = asked
	s.requests.Unlock()
	if err := s.writeFrame(op, id, payload, data); err != nil {
		s.requests.Lock()
		delete(s.waiting, id)
		s.requests.Unlock()
		return nil, 0, s.closed()
	}
	select {
	case reply := <-asked.reply:
		return reply.result, reply.errno, nil
	case <-s.done:
		return nil, 0, s.closed()
	}
}

// closed is why requests fail from now on.
func (s *Session) closed() error {
	<-s.done
	return fmt.Errorf("%w: %w", ErrClosed, s.cause)
}

// Exit ends the guest process with a status, after it wrote message, if
// not empty, to its standard error. It ends the connection.
func (s *Session) Exit(status uint32, message string) error {
	err := s.writeFrame(wire.Exit, 0, wire.Encoder(nil).U32(status), []byte(message))
	if closeErr := s.conn.Close(); err == nil {
		err = closeErr
	}
	return err
}

// frameFits says why a frame of payload and then data cannot be sent,
// if it cannot.
func frameFits(payload, data []byte) error {
	if n := len(payload) + len(data); n > wire.MaxFrame {
		return fmt.Errorf("%w: %d bytes", ErrTooLong, n)
	}
	return nil
}

// frames are the buffers frames are put together in on their way out.
var frames = sync.Pool{New: func() any { return new([]byte) }}

// writeFrame sends one frame, whose payload is payload and then data,
// in one write.
func (s *Session) writeFrame(op, id uint32, payload, data []byte) error {
	if err := frameFits(payload, data); err != nil {
		return err
	}
	buf := frames.Get().(*[]byte)
	defer frames.Put(buf)
	frame := binary.LittleEndian.AppendUint32((*buf)[:0], op)
	frame = binary.LittleEndian.AppendUint32(frame, id)
	frame = binary.LittleEndian.AppendUint32(frame, uint32(len(payload)+len(data)))
	frame = append(append(frame, payload...), data...)
	*buf = frame
	s.write.Lock()
	defer s.write.Unlock()
	_, err := s.conn.Write(frame)
	return err
}
