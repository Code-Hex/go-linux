package linux

import (
	"context"
	"errors"
	"fmt"
	"io"
	stdnet "net"
	"slices"
	"sync"
	"time"

	"github.com/goccy/go-linux/internal/hostprog/wire"
	"github.com/goccy/go-linux/internal/vsock"
)

// Dial connects to an address inside the machine, as a program of the
// guest would: "tcp" and "127.0.0.1:5432" for a server of the guest
// that listens on its port 5432, or "unix" and the guest path of a
// socket (in the base system's root: a socket of an OCI image is
// under the image's root). The network is "tcp", "tcp4", "tcp6" or
// "unix", or for datagrams "udp", "udp4" or "udp6": each Write of the
// connection is then one datagram to the address, and each Read one
// from it.
//
// The connection needs no network of the machine's: it reaches the
// guest's loopback interface of a machine whose Config allows no
// network at all. ctx bounds the connecting, not the connection.
func (vm *Machine) Dial(ctx context.Context, network, address string) (stdnet.Conn, error) {
	failed := func(err error) error {
		return &stdnet.OpError{Op: "dial", Net: network, Addr: dialAddress(address), Err: err}
	}
	datagrams := false
	switch network {
	case "tcp", "tcp4", "tcp6", "unix":
	case "udp", "udp4", "udp6":
		datagrams = true
	default:
		return nil, failed(stdnet.UnknownNetworkError(network))
	}
	conn, err := vm.dialForwarder(ctx)
	if err != nil {
		return nil, failed(err)
	}
	// ctx ends the wait for the guest's answer by ending the
	// connection; a deadline is also the guest's own time limit.
	var timeout time.Duration
	if deadline, ok := ctx.Deadline(); ok {
		timeout = max(time.Until(deadline), 1)
	}
	stop := context.AfterFunc(ctx, func() { conn.Reset() })
	errno, err := askForward(conn, wire.Encoder(nil).String(network).String(address).U64(uint64(timeout)))
	if !stop() {
		conn.Reset()
		return nil, failed(ctx.Err())
	}
	switch {
	case err != nil:
		conn.Reset()
		return nil, failed(err)
	case errno != 0:
		// The Errno itself is the error a caller looks at (an
		// OpError's Err), unless the close fails too.
		if err := conn.Close(); err != nil {
			return nil, failed(errors.Join(errno, err))
		}
		return nil, failed(errno)
	}
	guest := &guestConn{Conn: conn, network: network, address: address}
	if datagrams {
		return &datagramConn{guestConn: guest}, nil
	}
	return guest, nil
}

// datagramConn is a connection of datagrams to an address of the
// guest: on the connection to the guest's end each datagram comes
// behind its length.
type datagramConn struct {
	*guestConn
	// reading keeps the two reads of one datagram together.
	reading sync.Mutex
}

// Write sends p as one datagram.
func (c *datagramConn) Write(p []byte) (int, error) {
	if err := wire.WriteDatagram(c.Conn, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Read takes one datagram; what of it does not fit p is lost, as with
// any datagram socket.
func (c *datagramConn) Read(p []byte) (int, error) {
	c.reading.Lock()
	defer c.reading.Unlock()
	buf := make([]byte, wire.MaxDatagram)
	n, err := wire.ReadDatagram(c.Conn, buf)
	if err != nil {
		return 0, err
	}
	return copy(p, buf[:n]), nil
}

// askForward sends the guest's end the address to connect to and
// returns its answer.
func askForward(conn *vsock.Conn, request []byte) (Errno, error) {
	if _, err := conn.Write(wire.AppendFrame(nil, wire.Dial, 0, request)); err != nil {
		return 0, err
	}
	op, _, payload, err := wire.ReadFrame(conn)
	if err != nil {
		return 0, err
	}
	d := wire.Decode(payload)
	errno := d.U32()
	if op != wire.Reply || d.Short {
		return 0, errors.New("linux: the guest's end answered a connection with something else")
	}
	return Errno(errno), nil
}

// forwarderStart starts the guest's end in its role of taking the
// host's connections, apart from the session that starts it. $1 is its
// executable.
const forwarderStart = `setsid "$1" < /dev/null > /dev/null 2>&1 &`

// dialForwarder connects to the guest's end that takes the host's
// connections, starting it if the guest does not run it.
func (vm *Machine) dialForwarder(ctx context.Context) (*vsock.Conn, error) {
	const retry = 2 * time.Millisecond
	started := false
	for {
		conn, err := vm.kernel.DialVsock(ctx, wire.ForwardPort)
		switch {
		case err == nil:
			return conn, nil
		case errors.Is(err, vsock.ErrClosed):
			return nil, vm.stopped()
		case !errors.Is(err, vsock.ErrRefused):
			return nil, err
		}
		// Refused: nothing listens yet. A machine restored from a
		// snapshot has the one of the machine it was saved from.
		if !started {
			if err := vm.installGuestEnd(ctx); err != nil {
				return nil, err
			}
			if err := vm.runSystem(ctx, "sh", "-c", forwarderStart, "sh", guestForward); err != nil {
				return nil, fmt.Errorf("linux: start the guest's end for connections: %w", err)
			}
			started = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-vm.kernel.Done():
			return nil, vm.stopped()
		case <-time.After(retry):
		}
	}
}

// guestConn is a connection to an address of the guest.
type guestConn struct {
	*vsock.Conn
	network, address string
}

// LocalAddr is the host's end, which has no address of a network.
func (c *guestConn) LocalAddr() stdnet.Addr { return dialAddress("host") }

// RemoteAddr is the guest's address the connection was made to.
func (c *guestConn) RemoteAddr() stdnet.Addr { return dialAddress(c.address) }

// Publish makes an address of the guest reachable from outside the
// machine, as docker run -p does: it listens on hostAddress
// ("127.0.0.1:8080", or with port 0 for a free one) and carries each
// connection to guestAddress ("127.0.0.1:80") inside the machine. The
// network is "tcp" or "udp". It returns the port, whose Addr is the
// address it listens on; it is closed by its Close or the machine's.
//
// Who may connect is decided by hostAddress, like for any listener of
// the host's: "127.0.0.1" is this computer only. A TCP connection made
// while nothing listens at guestAddress yet is closed at once. With
// "udp" the datagrams of each sender are one flow to guestAddress, whose
// answers go back to that sender; a flow without datagrams for a minute
// is forgotten.
func (vm *Machine) Publish(network, hostAddress, guestAddress string) (*PublishedPort, error) {
	port := &PublishedPort{vm: vm}
	var serve func()
	switch network {
	case "tcp":
		listener, err := stdnet.Listen("tcp", hostAddress)
		if err != nil {
			return nil, fmt.Errorf("linux: %w", err)
		}
		port.listening, port.addr = listener, listener.Addr()
		serve = func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				port.carrying.Add(1)
				go vm.carry(conn, guestAddress, port.carrying.Done)
			}
		}
	case "udp":
		socket, err := stdnet.ListenPacket("udp", hostAddress)
		if err != nil {
			return nil, fmt.Errorf("linux: %w", err)
		}
		port.listening, port.addr = socket, socket.LocalAddr()
		serve = func() { vm.carryDatagrams(socket, guestAddress) }
	default:
		return nil, fmt.Errorf("linux: publish: %w", stdnet.UnknownNetworkError(network))
	}
	vm.published.Lock()
	select {
	case <-vm.kernel.Done():
		vm.published.Unlock()
		return nil, errors.Join(vm.stopped(), port.listening.Close())
	default:
	}
	vm.listeners = append(vm.listeners, port.listening)
	vm.published.Unlock()
	// The serving counts as carrying until it ends: what it accepts is
	// counted before Shutdown can see none.
	port.carrying.Add(1)
	go func() {
		defer port.carrying.Done()
		serve()
	}()
	return port, nil
}

// PublishedPort is an address of the guest that Publish made reachable
// from outside the machine.
type PublishedPort struct {
	vm        *Machine
	addr      stdnet.Addr
	listening io.Closer
	// carrying counts the connections whose guest's side has not ended
	// (and the serving, while it accepts), for Shutdown: what the
	// guest sends before its end has yet to reach the host.
	carrying sync.WaitGroup
}

// Addr is the address of the host it listens on.
func (p *PublishedPort) Addr() stdnet.Addr { return p.addr }

// Shutdown stops listening, as Close does, and waits until each
// connection it carries has had its guest's side end and what the guest
// sent before that has been passed on, or until ctx ends: a machine
// closed after it has lost nothing a server of the guest sent. A
// connection's other way goes on until the machine's Close.
func (p *PublishedPort) Shutdown(ctx context.Context) error {
	// A port that Close or the machine's Close closed already has its
	// carried connections to wait for all the same.
	err := p.Close()
	if errors.Is(err, stdnet.ErrClosed) {
		err = nil
	}
	carried := make(chan struct{})
	go func() {
		p.carrying.Wait()
		close(carried)
	}()
	select {
	case <-carried:
		return err
	case <-ctx.Done():
		return errors.Join(err, ctx.Err())
	}
}

// Close stops listening. Connections it carries go on until they end;
// the machine's Close ends them.
func (p *PublishedPort) Close() error {
	p.vm.published.Lock()
	p.vm.listeners = slices.DeleteFunc(p.vm.listeners, func(c io.Closer) bool { return c == p.listening })
	p.vm.published.Unlock()
	return p.listening.Close()
}

// publishTimeout is how long the guest gets to take a published
// address's connection.
const publishTimeout = 30 * time.Second

// carry connects a connection of a published address to the guest and
// carries the bytes of both ways until both have ended. guestSideEnded
// is called once what the guest sent has been passed on and its side
// has ended (or the guest could not be reached).
//
// Only Shutdown waits for the carrying: an error of either side ends
// it, and the errors of copying and closing are not reported.
func (vm *Machine) carry(outside stdnet.Conn, guestAddress string, guestSideEnded func()) {
	defer outside.Close() //nolint:errcheck // the end of a carried connection: either side's failure ends it, and no one waits for it
	ended := sync.OnceFunc(guestSideEnded)
	defer ended()
	ctx, cancel := context.WithTimeout(context.Background(), publishTimeout)
	inside, err := vm.Dial(ctx, "tcp", guestAddress)
	cancel()
	if err != nil {
		return
	}
	defer inside.Close() //nolint:errcheck // the end of a carried connection: either side's failure ends it, and no one waits for it
	done := make(chan struct{})
	go func() {
		defer close(done)
		io.Copy(inside, outside) //nolint:errcheck // the end of a carried connection: either side's failure ends it, and no one waits for it
		// The end of one way is passed on; the other goes on.
		inside.(*guestConn).CloseWrite() //nolint:errcheck // the end of a carried connection: either side's failure ends it, and no one waits for it
	}()
	io.Copy(outside, inside) //nolint:errcheck // the end of a carried connection: either side's failure ends it, and no one waits for it
	if half, ok := outside.(*stdnet.TCPConn); ok {
		half.CloseWrite() //nolint:errcheck // the end of a carried connection: either side's failure ends it, and no one waits for it
	}
	ended()
	<-done
}

// flowIdle is how long a published address remembers a sender of
// datagrams that sends none and gets none.
const flowIdle = time.Minute

// carryDatagrams carries the datagrams of a published address: each
// sender's to a connection of its own to the guest's address, and that
// connection's back to the sender.
func (vm *Machine) carryDatagrams(outside stdnet.PacketConn, guestAddress string) {
	var mu sync.Mutex
	flows := map[string]stdnet.Conn{}
	defer func() {
		mu.Lock()
		for _, flow := range flows {
			flow.Close() //nolint:errcheck // the end of a carried connection: either side's failure ends it, and no one waits for it
		}
		mu.Unlock()
	}()
	buf := make([]byte, wire.MaxDatagram)
	for {
		n, sender, err := outside.ReadFrom(buf)
		if err != nil {
			return
		}
		mu.Lock()
		flow := flows[sender.String()]
		mu.Unlock()
		if flow == nil {
			ctx, cancel := context.WithTimeout(context.Background(), publishTimeout)
			flow, err = vm.Dial(ctx, "udp", guestAddress)
			cancel()
			if err != nil {
				// The datagram is lost, as datagrams are.
				continue
			}
			mu.Lock()
			flows[sender.String()] = flow
			mu.Unlock()
			go func() {
				defer func() {
					mu.Lock()
					delete(flows, sender.String())
					mu.Unlock()
					flow.Close() //nolint:errcheck // the end of a carried connection: either side's failure ends it, and no one waits for it
				}()
				answer := make([]byte, wire.MaxDatagram)
				for {
					// The deadline is moved on by each datagram of
					// either way.
					n, err := flow.Read(answer)
					if err != nil {
						return
					}
					// A connection to the guest takes a deadline.
					flow.SetReadDeadline(time.Now().Add(flowIdle)) //nolint:errcheck // see above
					if _, err := outside.WriteTo(answer[:n], sender); err != nil {
						return
					}
				}
			}()
		}
		flow.SetReadDeadline(time.Now().Add(flowIdle)) //nolint:errcheck // a connection to the guest takes a deadline
		// A datagram the guest does not take is lost, as datagrams are.
		flow.Write(buf[:n]) //nolint:errcheck // see above
	}
}
