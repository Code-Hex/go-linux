package hostprog

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/goccy/go-linux/internal/hostprog/wire"
)

// guest is the other end of a connection: what the guest's end, or a
// guest process that pretends to be it, sends and receives.
type guest struct {
	t    *testing.T
	conn net.Conn
}

func connect(t *testing.T) (*guest, net.Conn) {
	t.Helper()
	near, far := net.Pipe()
	t.Cleanup(func() {
		if err := errors.Join(near.Close(), far.Close()); err != nil {
			t.Error(err)
		}
	})
	return &guest{t: t, conn: far}, near
}

func frame(op, id uint32, payload []byte) []byte {
	return wire.AppendFrame(nil, op, id, payload)
}

func (g *guest) send(op, id uint32, payload []byte) {
	go g.write(frame(op, id, payload))
}

// write sends p to the session. A session that has ended has closed
// its end, as some tests make it do: a write then fails by design.
func (g *guest) write(p []byte) {
	if _, err := g.conn.Write(p); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		g.t.Error(err)
	}
}

// receive reads the session's next frame. It runs in goroutines of the
// tests too, where Fatal would end only that goroutine: a frame that
// cannot be read is a failure the test is told of, and ends the
// connection, so that a request waiting for an answer fails rather than
// waiting for good.
func (g *guest) receive() (op, id uint32, payload []byte) {
	g.t.Helper()
	op, id, payload, err := wire.ReadFrame(g.conn)
	if err != nil {
		g.t.Error(err)
		if err := g.conn.Close(); err != nil {
			g.t.Error(err)
		}
	}
	return op, id, payload
}

// start is a Start payload for a process run for a file.
func start(file string, args, env []string) []byte {
	return wire.Encoder(nil).U32(wire.Version).String(file).
		U32(40).U32(1).U32(1000).U32(1001).U32(100).U32(101).
		Strings(args).Strings(env)
}

// accepted is a session whose guest sent a Start.
func accepted(t *testing.T) (*guest, *Session) {
	t.Helper()
	g, conn := connect(t)
	g.send(wire.Start, 0, start("file", []string{"tool"}, nil))
	s, err := Accept(conn)
	if err != nil {
		t.Fatal(err)
	}
	return g, s
}

func TestSessionFromStartToExit(t *testing.T) {
	g, conn := connect(t)
	g.send(wire.Start, 0, start("the file", []string{"tool", "arg"}, []string{"A=1"}))
	s, err := Accept(conn)
	if err != nil {
		t.Fatal(err)
	}
	if string(s.File) != "the file" || len(s.Args) != 2 || s.Args[1] != "arg" || len(s.Env) != 1 || s.Env[0] != "A=1" {
		t.Fatalf("session: %+v", s)
	}
	if s.Pid != 40 || s.ParentPid != 1 || s.Uid != 1000 || s.EffectiveUid != 1001 || s.Gid != 100 || s.EffectiveGid != 101 {
		t.Fatalf("who the process is: %+v", s)
	}

	s.Serve()
	go func() {
		// A reply with a result, then one with an error number.
		op, id, payload := g.receive()
		if op != wire.Read || !bytes.Equal(payload, []byte{7}) {
			t.Errorf("request: %d %x", op, payload)
		}
		g.write(frame(wire.Reply, id, append(make([]byte, 4), "data"...)))
		_, id, _ = g.receive()
		g.write(frame(wire.Reply, id, []byte{2, 0, 0, 0}))
	}()
	if result, errno, err := s.Request(wire.Read, []byte{7}, nil, nil); err != nil || errno != 0 || string(result) != "data" {
		t.Errorf("request: %q, %d, %v", result, errno, err)
	}
	if _, errno, err := s.Request(wire.Read, nil, nil, nil); err != nil || errno != 2 {
		t.Errorf("failed request: %d, %v", errno, err)
	}

	exited := make(chan error, 1)
	go func() { exited <- s.Exit(3, "bye") }()
	if op, _, payload := g.receive(); op != wire.Exit || binary.LittleEndian.Uint32(payload) != 3 || string(payload[4:]) != "bye" {
		t.Errorf("exit: %d %q", op, payload)
	}
	if err := <-exited; err != nil {
		t.Errorf("exit: %v", err)
	}
}

func TestRequestsAreAnsweredInAnyOrder(t *testing.T) {
	g, s := accepted(t)
	s.Serve()
	const count = 8
	go func() {
		// Every request is taken before any is answered, and the
		// answers go out last request first.
		var ids []uint32
		var asked [][]byte
		for range count {
			_, id, payload := g.receive()
			ids, asked = append(ids, id), append(asked, payload)
		}
		for i := count - 1; i >= 0; i-- {
			g.write(frame(wire.Reply, ids[i], append(make([]byte, 4), asked[i]...)))
		}
	}()
	var wg sync.WaitGroup
	for i := range count {
		wg.Go(func() {
			// The guest echoes: each request gets its own answer.
			result, _, err := s.Request(wire.Read, nil, []byte{byte(i)}, nil)
			if err != nil || !bytes.Equal(result, []byte{byte(i)}) {
				t.Errorf("request %d: %x, %v", i, result, err)
			}
		})
	}
	wg.Wait()
}

func TestRequestFailsOnceTheGuestIsGone(t *testing.T) {
	g, s := accepted(t)
	s.Serve()
	go func() {
		g.receive()
		if err := g.conn.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, _, err := s.Request(wire.Read, nil, nil, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("request to a guest that left: %v", err)
	}
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Error("the session did not end")
	}
	if _, _, err := s.Request(wire.Read, nil, nil, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("request after the session ended: %v", err)
	}
}

func TestAcceptRefusesWhatIsNotAStart(t *testing.T) {
	huge := frame(wire.Start, 0, nil)
	binary.LittleEndian.PutUint32(huge[8:], wire.MaxFrame+1)
	// A Start that names more arguments than it carries.
	lying := wire.Encoder(nil).U32(wire.Version).String("file").
		U32(40).U32(1).U32(0).U32(0).U32(0).U32(0).U32(1 << 30)
	wrongVersion := start("file", []string{"tool"}, nil)
	binary.LittleEndian.PutUint32(wrongVersion, wire.Version+1)
	for name, sent := range map[string][]byte{
		"another operation":        frame(wire.Reply, 0, nil),
		"a frame beyond the limit": huge,
		"an empty start":           frame(wire.Start, 0, nil),
		"a cut start":              frame(wire.Start, 0, start("file", []string{"tool"}, nil)[:20]),
		"a lying string count":     frame(wire.Start, 0, lying),
		"another version":          frame(wire.Start, 0, wrongVersion),
	} {
		g, conn := connect(t)
		go g.write(sent)
		if s, err := Accept(conn); err == nil {
			t.Errorf("%s: accepted as %+v", name, s)
		}
	}
}

func TestFrameMemoryFollowsWhatArrives(t *testing.T) {
	// A guest that announces a large frame and sends little of it is
	// refused when it leaves, having held the memory of what it sent.
	g, conn := connect(t)
	header := frame(wire.Start, 0, nil)
	binary.LittleEndian.PutUint32(header[8:], wire.MaxFrame)
	go func() {
		g.write(header)
		g.write(make([]byte, 200<<10))
		if err := g.conn.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err := Accept(conn); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a frame cut after part of its payload: %v", err)
	}
}

func TestRepliesToNoRequestEndTheSession(t *testing.T) {
	g, s := accepted(t)
	s.Serve()
	go func() {
		for id := range uint32(3) {
			g.write(frame(wire.Reply, id, make([]byte, 4)))
		}
	}()
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the session took replies nobody asked for")
	}
}

// A request larger than a frame is refused without being sent, and the
// session goes on.
func TestRequestLargerThanAFrameIsRefused(t *testing.T) {
	g, s := accepted(t)
	s.Serve()
	if _, _, err := s.Request(wire.Read, make([]byte, wire.MaxFrame), []byte{1}, nil); !errors.Is(err, ErrTooLong) {
		t.Fatalf("a request of a frame and a byte: %v, want ErrTooLong", err)
	}
	go func() {
		_, id, _ := g.receive()
		g.write(frame(wire.Reply, id, append(make([]byte, 4), "next"...)))
	}()
	if result, errno, err := s.Request(wire.Read, nil, nil, nil); err != nil || errno != 0 || string(result) != "next" {
		t.Errorf("the request after: %q, %d, %v", result, errno, err)
	}
}

func TestReplyWithoutItsErrorNumber(t *testing.T) {
	g, s := accepted(t)
	s.Serve()
	go func() {
		_, id, _ := g.receive()
		g.write(frame(wire.Reply, id, []byte{0, 0}))
	}()
	if result, _, err := s.Request(wire.Read, nil, nil, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("a reply of two bytes: %x, %v", result, err)
	}
}

func TestResultIsReadIntoTheRequestsMemory(t *testing.T) {
	g, s := accepted(t)
	s.Serve()
	go func() {
		for _, result := range []string{"fits", "does not fit here"} {
			_, id, _ := g.receive()
			g.write(frame(wire.Reply, id, append(make([]byte, 4), result...)))
		}
	}()
	array := make([]byte, 64)
	into := array[:8]
	result, _, err := s.Request(wire.Read, nil, nil, into)
	if err != nil || string(result) != "fits" || &result[0] != &into[0] {
		t.Errorf("a result that fits: %q, %v, in the memory given: %v", result, err, &result[0] == &into[0])
	}
	// A guest that answers with more than was asked for is given
	// memory of its answer's size, not the request's.
	if result, _, err := s.Request(wire.Read, nil, nil, into); err != nil || string(result) != "does not fit here" {
		t.Errorf("a result that does not fit: %q, %v", result, err)
	}
	if !bytes.Equal(array[8:], make([]byte, 56)) {
		t.Errorf("written behind the memory given: %q", array)
	}
}

func TestGuestIsAnExecutableForTheGuest(t *testing.T) {
	// ELF, 64-bit, little-endian, an executable for AArch64.
	const machineAArch64 = 183
	if len(Guest) < 20 || string(Guest[:4]) != "\x7fELF" || Guest[4] != 2 || Guest[5] != 1 {
		t.Fatalf("the guest's end is no 64-bit little-endian ELF file: % x", Guest[:min(len(Guest), 20)])
	}
	if machine := binary.LittleEndian.Uint16(Guest[18:]); machine != machineAArch64 {
		t.Errorf("the guest's end is built for machine %d: run `make guest`", machine)
	}
}
