package linux_test

import (
	"context"
	"errors"
	stdnet "net"
	"syscall"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
)

// A connection Dial makes has the guest's address it was made to as its
// remote address and the host as its local one, which are no addresses
// of a network; a deadline of the context is the guest's own limit for
// the connecting.
func TestDialConnectionNamesItsEnds(t *testing.T) {
	vm := boot(t, linux.Config{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// A datagram socket connects to any address: nothing has to listen.
	conn, err := vm.Dial(ctx, "udp", "127.0.0.1:9")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	})
	local, remote := conn.LocalAddr(), conn.RemoteAddr()
	if local.String() != "host" || remote.String() != "127.0.0.1:9" || remote.Network() != "guest" {
		t.Errorf("the ends: local %s %q, remote %s %q", local.Network(), local, remote.Network(), remote)
	}
}

// Publish reports an address of the host it cannot listen on.
func TestPublishReportsAnAddressItCannotListenOn(t *testing.T) {
	vm := boot(t, linux.Config{})
	taken, err := stdnet.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := taken.Close(); err != nil {
			t.Error(err)
		}
	})
	invalid := func(err error) bool {
		var addr *stdnet.AddrError
		return errors.As(err, &addr)
	}
	inUse := func(err error) bool { return errors.Is(err, syscall.EADDRINUSE) }
	for _, c := range []struct {
		network, address string
		kind             func(error) bool
	}{
		{"tcp", "127.0.0.1:99999", invalid},
		{"tcp", taken.Addr().String(), inUse},
		{"udp", "127.0.0.1:99999", invalid},
	} {
		port, err := vm.Publish(c.network, c.address, "127.0.0.1:80")
		if err == nil {
			closeNow(t, port)
			t.Errorf("Publish on %s %s succeeded", c.network, c.address)
		} else if !c.kind(err) {
			t.Errorf("Publish on %s %s: %v, an error of another kind", c.network, c.address, err)
		}
	}
}
