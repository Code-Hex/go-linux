package linux_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	stdnet "net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/net"
)

// The outside world of these tests: names with public addresses whose
// services really run on the host's loopback, so that the tests need
// no network. The rules judge the names and the public addresses.
var worldNames = map[string]string{
	"service.test":  "93.184.216.34",
	"intranet.test": "10.20.30.40",
}

func worldLookup(_ context.Context, name string) ([]netip.Addr, error) {
	addr, ok := worldNames[name]
	if !ok {
		return nil, &stdnet.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	return []netip.Addr{netip.MustParseAddr(addr)}, nil
}

func worldDial(ctx context.Context, network string, addr netip.AddrPort) (stdnet.Conn, error) {
	var d stdnet.Dialer
	return d.DialContext(ctx, network, fmt.Sprintf("127.0.0.1:%d", addr.Port()))
}

func bootOnWorld(t *testing.T, network linux.NetworkConfig) *linux.Machine {
	t.Helper()
	vm, err := linux.NewOnNetwork(linux.Config{
		Network: network,
		Limits:  linux.Limits{MemoryBytes: 128 << 20},
	}, worldLookup, worldDial)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := vm.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return vm
}

// serveHTTP serves body at every path of a new server on the host's
// loopback and returns its port.
func serveHTTP(t *testing.T, body string) int {
	t.Helper()
	l, err := stdnet.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writef(t, w, "%s", body)
	})}
	serveUntilEnd(t, server, l)
	return l.Addr().(*stdnet.TCPAddr).Port
}

// fails runs a script that the policy must stop, and fails the test if
// it succeeds or prints leak.
func fails(t *testing.T, vm *linux.Machine, script, leak string) {
	t.Helper()
	res, err := vm.Exec(context.Background(), "sh", "-c", script)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode == 0 || strings.Contains(res.Stdout, leak) {
		t.Errorf("%s: got through the network policy: %+v", script, res)
	}
}

// pipeListener hands a server in this process the connections Connect
// makes.
type pipeListener struct {
	conns chan stdnet.Conn
	done  chan struct{}
	once  sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan stdnet.Conn), done: make(chan struct{})}
}

func (l *pipeListener) Accept() (stdnet.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, stdnet.ErrClosed
	}
}
func (l *pipeListener) Close() error      { l.once.Do(func() { close(l.done) }); return nil }
func (l *pipeListener) Addr() stdnet.Addr { return &stdnet.TCPAddr{} }

// connect is a Connect function that carries every connection to l.
func (l *pipeListener) connect(ctx context.Context, _ net.Destination) (stdnet.Conn, error) {
	client, server := stdnet.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Permit decides, in Go, what no rule decides, and Connect carries the
// connection to a server of this process: no socket of the host.
func TestPermitAndConnectReachAServerInThisProcess(t *testing.T) {
	l := newPipeListener()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writef(t, w, "in-process %s", r.Host)
	})}
	serveUntilEnd(t, server, l)
	var mu sync.Mutex
	var asked []string
	vm := bootOnWorld(t, linux.NetworkConfig{
		Deny: []*net.DenyPolicy{net.Deny("intranet.test")},
		Permit: func(_ context.Context, to net.Destination) bool {
			mu.Lock()
			asked = append(asked, fmt.Sprintf("%s %v %d", to.Network, to.Names, to.Port))
			mu.Unlock()
			return slices.Contains(to.Names, "service.test")
		},
		Connect: l.connect,
	})
	res, err := vm.Exec(context.Background(), "sh", "-c", "wget -T 5 -qO- http://service.test/")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "in-process service.test" {
		t.Errorf("the guest got %+v", res)
	}
	// A Deny rule wins, and Permit is not asked.
	fails(t, vm, "wget -T 5 -qO- http://intranet.test/", "in-process")
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(asked, []string{" [service.test] 0", "tcp [service.test] 80"}) {
		t.Errorf("Permit was asked about %q", asked)
	}
}

func TestMachineHasNoNetworkByDefault(t *testing.T) {
	vm := boot(t, linux.Config{})
	if got := sh(t, vm, "ls /sys/class/net"); got != "lo\n" {
		t.Errorf("network interfaces of a machine without a network policy: %q", got)
	}
}

func TestNetworkPolicyDecidesWhatTheGuestReaches(t *testing.T) {
	allowed := serveHTTP(t, "allowed\n")
	other := serveHTTP(t, "other\n")
	fetch := func(host string, port int) string {
		return fmt.Sprintf("wget -T 5 -qO- http://%s:%d/", host, port)
	}

	t.Run("a name and a port", func(t *testing.T) {
		vm := bootOnWorld(t, linux.NetworkConfig{
			Allow: []*net.AllowPolicy{net.Allow("service.test").Port(allowed)},
		})
		if got := sh(t, vm, fetch("service.test", allowed)); got != "allowed\n" {
			t.Errorf("the allowed service answered %q", got)
		}
		fails(t, vm, fetch("service.test", other), "other")
		// A name outside the rules does not resolve, and its address
		// is not reachable by number either.
		fails(t, vm, fetch("intranet.test", allowed), "allowed")
		fails(t, vm, fetch("10.20.30.40", allowed), "allowed")
		fails(t, vm, fetch("93.184.216.35", allowed), "allowed")
	})

	t.Run("an address the guest did not resolve", func(t *testing.T) {
		vm := bootOnWorld(t, linux.NetworkConfig{
			Allow: []*net.AllowPolicy{net.Allow("service.test")},
		})
		// The name's address, before the guest asked for the name.
		fails(t, vm, fetch("93.184.216.34", allowed), "allowed")
		sh(t, vm, fetch("service.test", allowed))
		if got := sh(t, vm, fetch("93.184.216.34", allowed)); got != "allowed\n" {
			t.Errorf("the resolved address answered %q", got)
		}
	})

	t.Run("a private address", func(t *testing.T) {
		vm := bootOnWorld(t, linux.NetworkConfig{Allow: []*net.AllowPolicy{net.AllowAll()}})
		if got := sh(t, vm, fetch("service.test", allowed)); got != "allowed\n" {
			t.Errorf("AllowAll: the service answered %q", got)
		}
		fails(t, vm, fetch("intranet.test", allowed), "allowed")

		private := bootOnWorld(t, linux.NetworkConfig{
			Allow: []*net.AllowPolicy{net.Allow("intranet.test").AllowPrivateIP()},
		})
		if got := sh(t, private, fetch("intranet.test", allowed)); got != "allowed\n" {
			t.Errorf("AllowPrivateIP: the service answered %q", got)
		}
	})

	t.Run("a deny rule over an allow rule", func(t *testing.T) {
		vm := bootOnWorld(t, linux.NetworkConfig{
			Allow: []*net.AllowPolicy{net.AllowAll()},
			Deny:  []*net.DenyPolicy{net.Deny("service.test").Port(other)},
		})
		if got := sh(t, vm, fetch("service.test", allowed)); got != "allowed\n" {
			t.Errorf("the allowed port answered %q", got)
		}
		fails(t, vm, fetch("service.test", other), "other")
	})
}

func TestInvalidNetworkPolicyIsRefusedBeforeBoot(t *testing.T) {
	_, err := linux.New(linux.Config{Network: linux.NetworkConfig{
		Allow: []*net.AllowPolicy{net.Allow("a.*.example.com")},
	}})
	if err == nil {
		t.Fatal("New accepted a host pattern that is none")
	}
}

func TestMachinesOfANetworkReachEachOtherByName(t *testing.T) {
	var network linux.Network
	on := func(name string) *linux.Machine {
		return boot(t, linux.Config{Network: linux.NetworkConfig{Join: &network, Name: name}})
	}
	db, app := on("db"), on("app")
	serveInGuest(t, db, 7000)
	serveInGuest(t, app, 7000)

	ask := func(vm *linux.Machine, host string) string {
		res, err := vm.Exec(context.Background(), "sh", "-c", fmt.Sprintf("echo from $(hostname) | nc -w 5 %s 7000", host))
		if err != nil {
			t.Fatal(err)
		}
		return res.Stdout
	}
	// Each finds the other by its name, itself by its own, and names
	// in any case.
	for _, c := range []struct {
		from *linux.Machine
		to   string
		want string
	}{
		{app, "db", "guest heard: from app\n"},
		{db, "app", "guest heard: from db\n"},
		{app, "app", "guest heard: from app\n"},
		{app, "DB", "guest heard: from app\n"},
	} {
		if got := ask(c.from, c.to); got != c.want {
			t.Errorf("to %s: %q, want %q", c.to, got, c.want)
		}
	}
	// A port nobody listens on is refused, a name that is no machine's
	// does not resolve, and the network leads nowhere else.
	fails(t, app, "echo x | nc -w 5 db 7001", "heard")
	fails(t, app, "echo x | nc -w 5 other 7000", "heard")
	fails(t, app, "echo x | nc -w 5 93.184.216.34 80", "heard")

	// A machine that is not on the network does not find its machines.
	alone := boot(t, linux.Config{})
	fails(t, alone, "echo x | nc -w 5 db 7000", "heard")

	// A machine that has ended has left: its name is free again.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	fails(t, app, "echo x | nc -w 5 db 7000", "heard")
	again := on("db")
	serveInGuest(t, again, 7000)
	if got := ask(app, "db"); got != "guest heard: from app\n" {
		t.Errorf("to the machine that took the name: %q", got)
	}
}

// A machine's aliases are names it is found by too, as a docker
// container's network aliases are: several machines may share one,
// which resolves to the address of each, and a member's own name comes
// before an alias.
func TestAliasesNameMachinesOfANetwork(t *testing.T) {
	var network linux.Network
	on := func(name string, aliases ...string) *linux.Machine {
		return boot(t, linux.Config{Network: linux.NetworkConfig{Join: &network, Name: name, Aliases: aliases}})
	}
	first, second := on("web-1", "web", "my_web.local"), on("web-2", "web", "app")
	app := on("app")
	serveInGuest(t, first, 7000)
	lookup := func(name string) []string {
		res, err := app.Exec(context.Background(), "sh", "-c", "busybox nslookup "+name+" | busybox awk '/^Address/ && !/:53$/ {print $NF}' | busybox sort")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Fields(res.Stdout)
	}
	one, two := lookup("web-1"), lookup("web-2")
	if len(one) != 1 || len(two) != 1 {
		t.Fatalf("the machines' own names: %q, %q", one, two)
	}
	both := append(append([]string(nil), one...), two...)
	slices.Sort(both)
	if got := lookup("web"); !slices.Equal(got, both) {
		t.Errorf("the alias the two share: %q, want %q", got, both)
	}
	if got := lookup("MY_WEB.local"); !slices.Equal(got, one) {
		t.Errorf("an alias of one: %q, want %q", got, one)
	}
	if got := lookup("app"); slices.Contains(got, two[0]) || len(got) != 1 {
		t.Errorf("a name that is a machine's and another's alias: %q, want the machine's alone", got)
	}
	// A connection by an alias arrives, from a machine and from this
	// process.
	res, err := app.Exec(context.Background(), "sh", "-c", "echo hi | nc -w 5 my_web.local 7000")
	if err != nil || res.Stdout != "guest heard: hi\n" {
		t.Errorf("a connection to an alias: %+v, %v", res, err)
	}
	conn, err := network.Dial(context.Background(), "tcp", "my_web.local:7000")
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	// A machine taken off the network is found by none of its names,
	// and is reached at its address no more, until it is put back.
	if err := network.Disconnect(first); err != nil {
		t.Fatal(err)
	}
	if got := lookup("web"); !slices.Equal(got, two) {
		t.Errorf("the shared alias with one machine off the network: %q, want %q", got, two)
	}
	if got := lookup("web-1"); len(got) != 0 {
		t.Errorf("the name of a machine off the network: %q", got)
	}
	if res, err := app.Exec(context.Background(), "sh", "-c", "echo hi | nc -w 5 "+one[0]+" 7000"); err != nil || res.Stdout != "" {
		t.Errorf("the address of a machine off the network: %+v, %v", res, err)
	}
	if err := network.Connect(first); err != nil {
		t.Fatal(err)
	}
	if got := lookup("web-1"); !slices.Equal(got, one) {
		t.Errorf("the name of a machine back on the network: %q, want %q", got, one)
	}
	if err := network.Disconnect(boot(t, linux.Config{})); err == nil {
		t.Error("Disconnect of a machine that is not on the network succeeded")
	}
	// A machine that joins disconnected is found by none of its names
	// from its start, until Connect.
	later := boot(t, linux.Config{Network: linux.NetworkConfig{Join: &network, Name: "later", Aliases: []string{"web"}, Disconnected: true}})
	if got := lookup("later"); len(got) != 0 {
		t.Errorf("the name of a machine that joined disconnected: %q", got)
	}
	if got := lookup("web"); len(got) != 2 {
		t.Errorf("a shared alias with a machine that joined disconnected: %q", got)
	}
	if err := network.Connect(later); err != nil {
		t.Fatal(err)
	}
	if got := lookup("web"); len(got) != 3 {
		t.Errorf("a shared alias with that machine connected: %q", got)
	}
	closeNow(t, later)
	// The alias leaves with each machine that has it.
	closeNow(t, first)
	if got := lookup("web"); !slices.Equal(got, two) {
		t.Errorf("the shared alias after one machine's end: %q, want %q", got, two)
	}
	closeNow(t, second)
	if got := lookup("web"); len(got) != 0 {
		t.Errorf("the shared alias after both machines' end: %q", got)
	}
}

// A machine's name has what docker's container names have: compose
// names a project's containers after its directory, "_" and all.
func TestNamesOfANetworkAreDockers(t *testing.T) {
	var network linux.Network
	for _, name := range []string{"my_app-db-1", "db.local"} {
		vm := boot(t, linux.Config{Network: linux.NetworkConfig{Join: &network, Name: name}})
		res, err := vm.Exec(context.Background(), "sh", "-c", "hostname; busybox nslookup "+name+" > /dev/null && echo found")
		if err != nil || res.Stdout != name+"\nfound\n" {
			t.Errorf("a machine named %s: %+v, %v", name, res, err)
		}
	}
}

// A server of this process is a member of a network, as docker
// compose's services are: the machines find it by its name, and this
// process finds the machines by theirs.
func TestServersOfTheProcessOnANetwork(t *testing.T) {
	var network linux.Network
	api, err := network.Listen("tcp", "api:8080")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := stdnet.SplitHostPort(r.RemoteAddr)
		if err != nil {
			t.Errorf("the address of the request: %v", err)
		}
		writef(t, w, "api answers %s", host)
	})}
	served := make(chan error, 1)
	go func() { served <- server.Serve(api) }()
	closeAtEnd(t, server)
	app := boot(t, linux.Config{Network: linux.NetworkConfig{Join: &network, Name: "app"}})
	ctx := context.Background()

	res, err := app.Exec(ctx, "sh", "-c", "wget -T 5 -qO- http://api:8080/")
	if err != nil {
		t.Fatal(err)
	}
	from, ok := strings.CutPrefix(res.Stdout, "api answers ")
	if !ok || !netip.MustParsePrefix("198.18.0.0/15").Contains(netip.MustParseAddr(from)) {
		t.Errorf("the guest got %+v", res)
	}
	// Another port of the name is refused, and a machine cannot take
	// the name, nor the server a machine's.
	fails(t, app, "wget -T 5 -qO- http://api:8081/", "api answers")
	if _, err := linux.New(linux.Config{Network: linux.NetworkConfig{Join: &network, Name: "api"}}); err == nil {
		t.Error("a machine took the name of a server")
	}
	if _, err := network.Listen("tcp", "app:9000"); err == nil {
		t.Error("a server took the name of a machine")
	}

	// This process reaches the machine by its name.
	serveInGuest(t, app, 7000)
	conn, err := network.Dial(ctx, "tcp", "app:7000")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "from the process\n"); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(conn)
	closeNow(t, conn)
	if err != nil || string(reply) != "guest heard: from the process\n" {
		t.Errorf("the machine answered %q, %v", reply, err)
	}

	// The name leaves with its last listener, which ends the serving.
	closeNow(t, api)
	if err := <-served; !errors.Is(err, stdnet.ErrClosed) {
		t.Errorf("the serving after its listener closed: %v", err)
	}
	fails(t, app, "wget -T 5 -qO- http://api:8080/", "api answers")
}

// A connection to a server of the process carries TCP's half-close:
// the server reads to the end of what was sent, and still answers.
func TestServerOfTheProcessSeesTheEndOfARequest(t *testing.T) {
	var network linux.Network
	l, err := network.Listen("tcp", "upper:7")
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, l)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				in, err := io.ReadAll(c)
				// A deadline is set after the other end finished
				// sending, as on a TCP connection.
				if err == nil {
					err = c.SetDeadline(time.Now().Add(time.Minute))
				}
				if err == nil {
					_, err = c.Write(bytes.ToUpper(in))
				}
				if err := errors.Join(err, c.Close()); err != nil {
					t.Errorf("the server: %v", err)
				}
			}()
		}
	}()
	app := boot(t, linux.Config{Network: linux.NetworkConfig{Join: &network, Name: "app"}})
	// From a machine: nc sends its input, finishes sending, and reads.
	res, err := app.Exec(context.Background(), "sh", "-c", "printf 'whole request' | nc upper 7")
	if err != nil || res.Stdout != "WHOLE REQUEST" {
		t.Errorf("from a machine: %+v, %v", res, err)
	}
	// From this process.
	conn, err := network.Dial(context.Background(), "tcp", "upper:7")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "from go"); err != nil {
		t.Fatal(err)
	}
	if err := conn.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(conn)
	closeNow(t, conn)
	if err != nil || string(reply) != "FROM GO" {
		t.Errorf("from this process: %q, %v", reply, err)
	}
}

func TestNetworkNamesAreValidatedBeforeBoot(t *testing.T) {
	var network linux.Network
	first := boot(t, linux.Config{Network: linux.NetworkConfig{Join: &network, Name: "taken"}})
	_ = first
	for name, config := range map[string]linux.NetworkConfig{
		"a name that is taken":         {Join: &network, Name: "Taken"},
		"no name":                      {Join: &network},
		"a name with a space":          {Join: &network, Name: "a b"},
		"a name that is long":          {Join: &network, Name: strings.Repeat("a", 64)},
		"a name that starts odd":       {Join: &network, Name: "-a"},
		"a name without network":       {Name: "lonely"},
		"an alias with a space":        {Join: &network, Name: "spaced", Aliases: []string{"a b"}},
		"an alias that is empty":       {Join: &network, Name: "empty", Aliases: []string{""}},
		"aliases without network":      {Aliases: []string{"lonely"}},
		"disconnected from no network": {Disconnected: true},
	} {
		if vm, err := linux.New(linux.Config{Network: config}); err == nil {
			closeNow(t, vm)
			t.Errorf("%s: booted", name)
		}
	}
}
