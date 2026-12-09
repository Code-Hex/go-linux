package linux_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	stdnet "net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/net"
)

// listen puts a server of this process on a network, closed with the
// test.
func listen(t *testing.T, network *linux.Network, address string) stdnet.Listener {
	t.Helper()
	l, err := network.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	})
	return l
}

// A network's addresses are "name:port" with a name a machine could
// have; it carries tcp to the servers of the process, and a name and a
// port are one server's. A server's address is the one its name
// resolves to, in the network's range.
func TestNetworkRefusesWhatIsNoMemberAddress(t *testing.T) {
	var network linux.Network
	l := listen(t, &network, "api:80")
	ctx := context.Background()
	for name, err := range map[string]error{
		"Listen on udp":               errorOf(network.Listen("udp", "api:81")),
		"Listen without a port":       errorOf(network.Listen("tcp", "api")),
		"Listen on port 0":            errorOf(network.Listen("tcp", "api:0")),
		"Listen on a port of letters": errorOf(network.Listen("tcp", "api:http")),
		"Listen on a name of a space": errorOf(network.Listen("tcp", "api test:80")),
		"Listen where a server is":    errorOf(network.Listen("tcp", "API:80")),
		"Dial without a port":         errorOf(network.Dial(ctx, "tcp", "api")),
		"Dial of no member":           errorOf(network.Dial(ctx, "tcp", "other:80")),
		"Dial of a server over udp":   errorOf(network.Dial(ctx, "udp", "api:80")),
		"Dial of a port of nobody":    errorOf(network.Dial(ctx, "tcp", "api:81")),
	} {
		if err == nil {
			t.Errorf("%s succeeded", name)
		}
	}
	addr, ok := l.Addr().(*stdnet.TCPAddr)
	if !ok || addr.Port != 80 || !netip.MustParsePrefix("198.18.0.0/15").Contains(addr.AddrPort().Addr()) {
		t.Errorf("the server's address: %v", l.Addr())
	}
}

// A server of the process has a backlog of connections that wait for
// Accept: a Dial past it waits for a place until its context ends.
// Those waiting when the server closes are ended, and the name is free
// again.
func TestNetworkServerBacklogAndClose(t *testing.T) {
	var network linux.Network
	l, err := network.Listen("tcp", "api:80")
	if err != nil {
		t.Fatal(err)
	}
	waiting, err := network.Dial(context.Background(), "tcp", "api:80")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := waiting.Close(); err != nil {
			t.Error(err)
		}
	})
	// The backlog takes connections until it is full; one more waits
	// for a place, which nobody makes, until its context ends.
	for range linux.Backlog - 1 {
		conn, err := network.Dial(context.Background(), "tcp", "api:80")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := conn.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	short, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if conn, err := network.Dial(short, "tcp", "api:80"); !errors.Is(err, context.DeadlineExceeded) {
		if err == nil {
			closeNow(t, conn)
		}
		t.Fatalf("a Dial past the backlog: %v, want its context's end", err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := waiting.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("a connection that waited for Accept when the server closed: %d bytes, %v", n, err)
	}
	if conn, err := network.Dial(context.Background(), "tcp", "api:80"); err == nil {
		t.Errorf("Dial of a closed server: %v", conn.RemoteAddr())
	}
	listen(t, &network, "api:80")
}

// A connection to a server of the process keeps deadlines as a TCP
// connection does.
func TestNetworkConnectionHasDeadlines(t *testing.T) {
	var network linux.Network
	l := listen(t, &network, "api:80")
	client, err := network.Dial(context.Background(), "tcp", "api:80")
	if err != nil {
		t.Fatal(err)
	}
	server, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	for _, conn := range []stdnet.Conn{client, server} {
		t.Cleanup(func() {
			if err := conn.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	if err := server.SetDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := server.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("a read past the deadline: %v", err)
	}
	if _, err := server.Write([]byte("x")); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("a write past the deadline: %v", err)
	}
	if err := server.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if client.RemoteAddr().String() != l.Addr().String() || server.LocalAddr().String() != l.Addr().String() {
		t.Errorf("the addresses: client to %v, server at %v, listening at %v", client.RemoteAddr(), server.LocalAddr(), l.Addr())
	}
}

// An address of the network's range that no member has leads nowhere,
// and is not looked for outside, though the machine's rules allow every
// address; datagrams to outside go as those rules allow.
func TestMachineOnANetworkReachesNoAddressOfTheRangeWithoutAMember(t *testing.T) {
	var dialed struct {
		sync.Mutex
		addrs []netip.AddrPort
	}
	recording := func(ctx context.Context, network string, addr netip.AddrPort) (stdnet.Conn, error) {
		dialed.Lock()
		dialed.addrs = append(dialed.addrs, addr)
		dialed.Unlock()
		return worldDial(ctx, network, addr)
	}
	udp, err := stdnet.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := udp.Close(); err != nil {
			t.Error(err)
		}
	})
	port := udp.LocalAddr().(*stdnet.UDPAddr).Port
	var network linux.Network
	vm, err := linux.NewOnNetwork(linux.Config{
		Limits: linux.Limits{MemoryBytes: 128 << 20},
		Network: linux.NetworkConfig{
			Join: &network, Name: "box",
			Allow: []*net.AllowPolicy{net.AllowAll().AllowPrivateIP()},
		},
	}, worldLookup, recording)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := vm.Close(); err != nil {
			t.Error(err)
		}
	})
	fails(t, vm, "echo x | nc -w 5 198.18.255.254 80", "x")
	dialed.Lock()
	for _, addr := range dialed.addrs {
		if netip.MustParsePrefix("198.18.0.0/15").Contains(addr.Addr()) {
			t.Errorf("an address of the network's range was looked for outside: %v", addr)
		}
	}
	dialed.Unlock()
	sh(t, vm, fmt.Sprintf("echo datagram | nc -u -w 1 service.test %d", port))
	if err := udp.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, _, err := udp.ReadFrom(buf)
	if err != nil || strings.TrimSpace(string(buf[:n])) != "datagram" {
		t.Errorf("the datagram the guest sent: %q, %v", buf[:n], err)
	}
}

// Each half of a connection to a server of the process takes a
// deadline after its direction ended, the other end's CloseWrite or its
// own, as a TCP connection's does; a closed connection takes none.
func TestNetworkConnectionTakesDeadlinesAfterAHalfClose(t *testing.T) {
	var network linux.Network
	l, err := network.Listen("tcp", "api:80")
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, l)
	accepted := make(chan stdnet.Conn, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			t.Error(err)
		}
		accepted <- c
	}()
	client, err := network.Dial(context.Background(), "tcp", "api:80")
	if err != nil {
		t.Fatal(err)
	}
	server := received(t, accepted)
	if server == nil {
		t.FailNow()
	}
	closeAtEnd(t, server)
	if err := client.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	soon := time.Now().Add(time.Minute)
	for name, err := range map[string]error{
		"the server's read deadline after the client's CloseWrite": server.SetReadDeadline(soon),
		"the server's deadline after the client's CloseWrite":      server.SetDeadline(soon),
		"the client's deadline after its own CloseWrite":           client.SetDeadline(soon),
		"the client's write deadline after its own CloseWrite":     client.SetWriteDeadline(soon),
	} {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.SetDeadline(soon); !errors.Is(err, stdnet.ErrClosed) {
		t.Errorf("the deadline of a closed connection: %v, want net.ErrClosed", err)
	}
}
