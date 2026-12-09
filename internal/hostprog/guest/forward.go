//go:build linux && arm64

package main

import (
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/goccy/go-linux/internal/hostprog/wire"
)

// forward takes the host's connections to addresses of the guest: it
// listens on the guest's ForwardPort (AF_VSOCK), and each connection of
// the host names an address, as Go's net.Dial takes one, which forward
// connects to and then carries the bytes of both ways.
//
// It runs until it is killed, apart from any session. A second one
// finds the port taken and leaves.
func forward() {
	const afVsock, anyCID = 40, ^uint32(0)
	listener, err := syscall.Socket(afVsock, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC|syscall.SOCK_NONBLOCK, 0)
	if err != nil {
		fail("forward: " + err.Error())
	}
	// struct sockaddr_vm: u16 family, u16 reserved, u32 port, u32 cid,
	// 4 bytes of flags and padding.
	var addr [16]byte
	le := func(at int, v uint32) {
		for i := range 4 {
			addr[at+i] = byte(v >> (8 * i))
		}
	}
	addr[0] = afVsock
	le(4, wire.ForwardPort)
	le(8, anyCID)
	if _, errno := call(syscall.SYS_BIND, num(listener), ptr(&addr), num(len(addr))); errno != 0 {
		if errno == syscall.EADDRINUSE {
			os.Exit(0)
		}
		fail("forward: " + errno.Error())
	}
	if err := syscall.Listen(listener, 128); err != nil {
		fail("forward: " + err.Error())
	}
	// The sockets wait in the Go runtime's poller, like the
	// connections to the guest's addresses: no thread waits for one.
	accepting, err := os.NewFile(uintptr(listener), "listener").SyscallConn()
	if err != nil {
		fail("forward: " + err.Error())
	}
	for {
		var fd uintptr
		var errno syscall.Errno
		err := accepting.Read(func(listener uintptr) bool {
			fd, errno = quick(syscall.SYS_ACCEPT4, num(listener), num(0), num(0), num(syscall.SOCK_CLOEXEC|syscall.SOCK_NONBLOCK))
			return errno != syscall.EAGAIN
		})
		if err != nil {
			fail("forward: " + err.Error())
		}
		if errno != 0 {
			// A connection that ended before it was taken.
			continue
		}
		go carry(os.NewFile(fd, "host"))
	}
}

// carry serves one connection of the host.
func carry(host *os.File) {
	defer host.Close() //nolint:errcheck // the connection has ended: nobody is left to tell
	op, _, payload, err := wire.ReadFrame(host)
	if err != nil || op != wire.Dial {
		return
	}
	d := wire.Decode(payload)
	network, address, timeout := d.String(), d.String(), time.Duration(d.U64())
	answer := func(errno syscall.Errno) error {
		_, err := host.Write(wire.AppendFrame(nil, wire.Reply, 0, wire.Encoder(nil).U32(uint32(errno))))
		return err
	}
	if d.Short {
		answer(syscall.EINVAL) //nolint:errcheck // the connection ends with the answer, sent or not
		return
	}
	guest, err := (&net.Dialer{Timeout: timeout}).Dial(network, address)
	if err != nil {
		answer(dialErrno(err)) //nolint:errcheck // the connection ends with the answer, sent or not
		return
	}
	defer guest.Close() //nolint:errcheck // the connection has ended: nobody is left to tell
	if answer(0) != nil {
		return
	}
	if _, datagrams := guest.(net.PacketConn); datagrams {
		carryDatagrams(host, guest)
		return
	}
	// Each way is carried until its source ends, and its end is passed
	// on: the other way goes on until its own.
	var ways sync.WaitGroup
	ways.Go(func() {
		// The carrying ends with either side, whose failure ends it.
		io.Copy(guest, host) //nolint:errcheck // see above
		if half, ok := guest.(interface{ CloseWrite() error }); ok {
			half.CloseWrite() //nolint:errcheck // see above
		} else {
			guest.Close() //nolint:errcheck // see above
		}
	})
	ways.Go(func() {
		io.Copy(host, guest) //nolint:errcheck // as above
		if raw, err := host.SyscallConn(); err == nil {
			raw.Control(func(fd uintptr) { syscall.Shutdown(int(fd), syscall.SHUT_WR) }) //nolint:errcheck // as above
		}
	})
	ways.Wait()
}

// carryDatagrams carries datagrams between the host, where each comes
// behind its length, and a socket of the guest, until either ends.
func carryDatagrams(host *os.File, guest net.Conn) {
	go func() {
		// The host's end ends the socket, which ends the other way.
		defer guest.Close() //nolint:errcheck // the connection has ended: nobody is left to tell
		buf := make([]byte, wire.MaxDatagram)
		for {
			n, err := wire.ReadDatagram(host, buf)
			if err != nil {
				return
			}
			// A datagram the guest's kernel refuses is one that is
			// lost, as datagrams are.
			guest.Write(buf[:n]) //nolint:errcheck // see above
		}
	}()
	buf := make([]byte, wire.MaxDatagram)
	for {
		n, err := guest.Read(buf)
		if err != nil {
			var refused syscall.Errno
			if errors.As(err, &refused) && refused == syscall.ECONNREFUSED {
				// Nobody took an earlier datagram: later ones may be
				// taken.
				continue
			}
			return
		}
		if wire.WriteDatagram(host, buf[:n]) != nil {
			return
		}
	}
}
