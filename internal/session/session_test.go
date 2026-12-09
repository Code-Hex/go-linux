package session_test

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/goccy/go-linux/internal/session"
)

// Frame types and flags of the protocol, as the guest's session
// service has them.
const (
	typeOpen     = 1
	typeOpened   = 1
	typeData     = 2
	typeExit     = 4
	typeError    = 5
	typeSignal   = 6
	typeEOF      = 7
	typeStderr   = 8
	flagCritical = 1

	featurePipes = 1
	featureUser  = 4
)

// fakeGuest plays the guest's session service on its end of a
// connection.
type fakeGuest struct {
	t    *testing.T
	conn net.Conn
}

// send writes one frame; it reports whether the host took it.
func (g *fakeGuest) send(typ, flags byte, payload []byte) bool {
	frame := []byte{typ, flags, 0, 0}
	binary.LittleEndian.PutUint16(frame[2:], uint16(len(payload)))
	_, err := g.conn.Write(append(frame, payload...))
	return err == nil
}

// receive reads one frame of the host.
func (g *fakeGuest) receive() (typ byte, payload []byte, err error) {
	var head [4]byte
	if _, err := io.ReadFull(g.conn, head[:]); err != nil {
		return 0, nil, err
	}
	payload = make([]byte, binary.LittleEndian.Uint16(head[2:]))
	if _, err := io.ReadFull(g.conn, payload); err != nil {
		return 0, nil, err
	}
	return head[0], payload, nil
}

// hangUp ends the guest's end of the connection.
func (g *fakeGuest) hangUp() {
	// A pipe's end closes without failing, however often it is closed.
	if err := g.conn.Close(); err != nil {
		g.t.Error(err)
	}
}

// open takes the host's OPEN frame.
func (g *fakeGuest) open() bool {
	typ, _, err := g.receive()
	if err != nil || typ != typeOpen {
		g.t.Errorf("the guest got frame %d (%v), want OPEN", typ, err)
		return false
	}
	return true
}

// openedPayload is an OPENED frame's payload: the protocol version,
// the features, the program's pid, and room the host does not read.
func openedPayload(features, pid uint32) []byte {
	p := binary.LittleEndian.AppendUint16(nil, 1)
	p = binary.LittleEndian.AppendUint32(p, features)
	p = binary.LittleEndian.AppendUint32(p, pid)
	return append(p, 0, 0, 0, 0)
}

// opened takes OPEN and answers that the program runs as pid.
func (g *fakeGuest) opened(pid uint32) bool {
	return g.open() && g.send(typeOpened, 0, openedPayload(featurePipes|featureUser, pid))
}

// startWith starts cmd on a connection whose other end guest plays; the
// guest is waited for when the test ends.
func startWith(t *testing.T, cmd session.Command, guest func(g *fakeGuest)) (*session.Process, error) {
	t.Helper()
	host, end := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		guest(&fakeGuest{t: t, conn: end})
	}()
	t.Cleanup(func() {
		// The guest may have hung up already: a pipe's end closes
		// again without failing.
		if err := end.Close(); err != nil {
			t.Error(err)
		}
		<-done
	})
	return session.Start(host, cmd)
}

var program = session.Command{Args: []string{"true"}}

// A command without a program is refused before anything is sent.
func TestStartRefusesACommandWithoutAProgram(t *testing.T) {
	host, end := net.Pipe()
	t.Cleanup(func() {
		if err := errors.Join(host.Close(), end.Close()); err != nil {
			t.Error(err)
		}
	})
	if _, err := session.Start(host, session.Command{}); err == nil {
		t.Fatal("Start ran a command without a program")
	}
	// The process owns the connection from Start on: a refused command
	// hangs it up too.
	if _, err := end.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("the guest's end read %v, want the end of the connection", err)
	}
}

// What does not fit the protocol's frames is refused, and the
// connection is hung up: an option longer than a frame holds, and
// options that each fit but together make an OPEN frame too long.
func TestStartRefusesACommandTooLongForItsFrames(t *testing.T) {
	for name, cmd := range map[string]session.Command{
		"an option too long": {Args: []string{"env"}, Env: []string{"HUGE=" + strings.Repeat("x", 0x10000)}},
		"an OPEN too long":   {Args: []string{"echo", strings.Repeat("a", 40000), strings.Repeat("b", 40000)}},
	} {
		t.Run(name, func(t *testing.T) {
			hungUp := make(chan error, 1)
			_, err := startWith(t, cmd, func(g *fakeGuest) {
				_, err := g.conn.Read(make([]byte, 1))
				hungUp <- err
			})
			if !errors.Is(err, session.ErrTooLong) {
				t.Fatalf("Start = %v, want ErrTooLong", err)
			}
			if err := <-hungUp; !errors.Is(err, io.EOF) {
				t.Errorf("the guest's end read %v, want the end of the connection", err)
			}
		})
	}
}

// Start fails, and hangs up, when the guest does not open the session:
// it ends the connection, sends a frame cut short, refuses with ERROR,
// answers with another frame, with an OPENED frame too short, or with
// one that lacks the features the host needs.
func TestStartFailsWhenTheGuestDoesNotOpenTheSession(t *testing.T) {
	is := func(target error) func(error) bool {
		return func(err error) bool { return errors.Is(err, target) }
	}
	// What the guest broke is told by the guest's scenario; the error is
	// the protocol's.
	broken := func(err error) bool {
		var protocol *session.ProtocolError
		return errors.As(err, &protocol)
	}
	refused := func(err error) bool {
		var protocol *session.ProtocolError
		return errors.As(err, &protocol) && protocol.Message == "no such user"
	}
	for _, c := range []struct {
		name  string
		guest func(g *fakeGuest)
		want  func(error) bool
	}{
		{"the connection ends", func(g *fakeGuest) { g.open(); g.hangUp() }, is(io.EOF)},
		{"a frame cut short", func(g *fakeGuest) {
			g.open()
			if _, err := g.conn.Write([]byte{typeOpened, 0, 14, 0, 1, 2}); err != nil {
				g.t.Error(err)
			}
			g.hangUp()
		}, is(io.ErrUnexpectedEOF)},
		{"a refusal", func(g *fakeGuest) { g.open(); g.send(typeError, 0, []byte("no such user")) }, refused},
		{"another frame", func(g *fakeGuest) { g.open(); g.send(typeData, 0, []byte("hi")) }, broken},
		{"a critical frame of an unknown type", func(g *fakeGuest) { g.open(); g.send(42, flagCritical, nil) }, broken},
		{"a short OPENED", func(g *fakeGuest) { g.open(); g.send(typeOpened, 0, make([]byte, 13)) }, broken},
		{"no pipes", func(g *fakeGuest) { g.open(); g.send(typeOpened, 0, openedPayload(featureUser, 7)) }, broken},
		{"no user", func(g *fakeGuest) { g.open(); g.send(typeOpened, 0, openedPayload(featurePipes, 7)) }, broken},
	} {
		t.Run(c.name, func(t *testing.T) {
			hungUp := make(chan error, 1)
			_, err := startWith(t, program, func(g *fakeGuest) {
				c.guest(g)
				_, err := g.conn.Read(make([]byte, 1))
				hungUp <- err
			})
			if !c.want(err) {
				t.Fatalf("Start = %v, want the guest's failure", err)
			}
			// The host's hang-up shows on a guest's end the guest kept,
			// which reads its end (io.EOF); one the guest closed itself
			// reads io.ErrClosedPipe, and shows nothing of the host.
			if err := <-hungUp; !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
				t.Errorf("the host did not hang up: the guest's end read %v", err)
			}
		})
	}
}

// A refusal of the guest is a ProtocolError with the guest's text.
func TestRefusalIsAProtocolError(t *testing.T) {
	_, err := startWith(t, program, func(g *fakeGuest) { g.open(); g.send(typeError, 0, []byte("no such user")) })
	var refused *session.ProtocolError
	if !errors.As(err, &refused) || refused.Message != "no such user" {
		t.Fatalf("Start = %v, want a ProtocolError with the guest's text", err)
	}
}

// Frames of a type the host does not know are passed over unless the
// guest marks them critical; a critical frame of a known type is read
// as usual.
func TestUnknownFramesArePassedOverUnlessCritical(t *testing.T) {
	p, err := startWith(t, program, func(g *fakeGuest) {
		if !g.opened(7) {
			return
		}
		g.send(42, 0, []byte("from a later protocol"))
		g.send(typeData, flagCritical, []byte("out"))
		g.send(typeStderr, 0, []byte("err"))
		g.send(typeExit, flagCritical, []byte{0, 3})
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.PID != 7 {
		t.Errorf("PID %d, want 7", p.PID)
	}
	stdout, err := io.ReadAll(p.Stdout())
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := io.ReadAll(p.Stderr())
	if err != nil {
		t.Fatal(err)
	}
	status, err := p.Wait()
	if err != nil || status != (session.ExitStatus{Code: 3}) || string(stdout) != "out" || string(stderr) != "err" {
		t.Errorf("status %+v (%v), stdout %q, stderr %q; want exit 3, %q, %q", status, err, stdout, stderr, "out", "err")
	}

	p, err = startWith(t, program, func(g *fakeGuest) {
		if g.opened(8) {
			g.send(43, flagCritical, nil)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	var broken *session.ProtocolError
	if _, err := p.Wait(); !errors.As(err, &broken) {
		t.Errorf("Wait after a critical frame of an unknown type = %v, want a ProtocolError", err)
	}
}

// A session that breaks before the program's exit status is reported
// by Wait and by the output streams: the connection ends, the EXIT
// frame is short, or the guest sends ERROR.
func TestBrokenSessionIsReportedByWait(t *testing.T) {
	// What broke is told by the guest's scenario; the error is the
	// protocol's, and an ERROR's carries the guest's own text.
	for _, c := range []struct {
		name  string
		guest func(g *fakeGuest)
		said  string
	}{
		{"the connection ends", func(g *fakeGuest) { g.hangUp() }, ""},
		{"a short EXIT", func(g *fakeGuest) { g.send(typeExit, 0, []byte{0}) }, ""},
		{"an ERROR", func(g *fakeGuest) { g.send(typeError, 0, []byte("out of memory")) }, "out of memory"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, err := startWith(t, program, func(g *fakeGuest) {
				if g.opened(9) {
					c.guest(g)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			var broken *session.ProtocolError
			if _, err := p.Wait(); !errors.As(err, &broken) || (c.said != "" && broken.Message != c.said) {
				t.Fatalf("Wait = %v, want a ProtocolError", err)
			}
			if _, err := p.Stdout().Read(make([]byte, 1)); !errors.As(err, &broken) {
				t.Errorf("stdout after the break: %v, want the ProtocolError", err)
			}
		})
	}
}

// Standard input goes to the guest in frames of at most 64 KiB, in
// order, and its end as EOF; a signal goes by its name.
func TestInputAndSignalsReachTheGuest(t *testing.T) {
	type frame struct {
		typ  byte
		size int
		text string
	}
	got := make(chan []frame, 1)
	p, err := startWith(t, program, func(g *fakeGuest) {
		if !g.opened(10) {
			return
		}
		var frames []frame
		for {
			typ, payload, err := g.receive()
			if err != nil {
				g.t.Errorf("the guest's read: %v", err)
				got <- frames
				return
			}
			f := frame{typ: typ, size: len(payload)}
			if typ != typeData {
				f.text = string(payload)
			}
			frames = append(frames, f)
			if typ == typeEOF {
				break
			}
		}
		got <- frames
		g.send(typeExit, 0, []byte{0, 0})
	})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := p.Write(make([]byte, 0x10000+10)); err != nil || n != 0x10000+10 {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if err := p.Signal("TERM"); err != nil {
		t.Fatal(err)
	}
	p.CloseStdin()
	want := []frame{{typeData, 0xffff, ""}, {typeData, 11, ""}, {typeSignal, 4, "TERM"}, {typeEOF, 0, ""}}
	if frames := <-got; len(frames) != len(want) || frames[0] != want[0] || frames[1] != want[1] || frames[2] != want[2] || frames[3] != want[3] {
		t.Errorf("the guest got frames %+v, want %+v", frames, want)
	}
	if _, err := p.Wait(); err != nil {
		t.Fatal(err)
	}
}

// What does not fit a frame, or goes to a session that has ended, fails
// to send.
func TestSendingFailsWhenItCannot(t *testing.T) {
	p, err := startWith(t, program, func(g *fakeGuest) {
		if g.opened(11) {
			g.send(typeExit, 0, []byte{0, 0})
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Signal(strings.Repeat("X", 0x10000)); !errors.Is(err, session.ErrTooLong) {
		t.Errorf("Signal of a name longer than a frame = %v, want an error", err)
	}
	if _, err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	// The session ended with the program, and its connection with it.
	if n, err := p.Write([]byte("late")); err == nil || n != 0 {
		t.Errorf("Write after the exit = %d, %v; want an error", n, err)
	}
}
