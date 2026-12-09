package linux_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	stdnet "net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/internal/ocitest"
	"github.com/goccy/go-linux/net"
	"github.com/goccy/go-linux/oci"
)

// loadImage is a test's container image as a machine's.
func loadImage(t *testing.T, image *ocitest.Image) *oci.Image {
	t.Helper()
	loaded, err := oci.Load(ocitest.Layout(t, map[string]*ocitest.Image{"linux/arm64": image}), oci.Options{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, loaded)
	return loaded
}

func TestImageWithMountsProgramsAndNetwork(t *testing.T) {
	host := t.TempDir()
	if err := os.WriteFile(filepath.Join(host, "from-host"), []byte("the host's file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	shared, err := linux.OpenHostDir(host)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, shared)
	image := loadImage(t, ocitest.TestImage(t))
	port := serveHTTP(t, "over the network\n")
	vm, err := linux.NewOnNetwork(linux.Config{
		Image:  image,
		Limits: linux.Limits{MemoryBytes: 128 << 20},
		// The paths are the image's: a mount point in a directory of
		// the image, a program beside the image's own.
		Mounts: []linux.Mount{{Path: "/data/shared", FS: shared}},
		Programs: []linux.Program{{Path: "/bin/hosted", Run: func(_ context.Context, p *linux.Process) int {
			// The program sees the image's root, as the process it is.
			content, err := p.Open("/data/keep")
			if err != nil {
				return failed(t, p, err)
			}
			if _, err := io.Copy(p.Stdout(), content); err != nil {
				return failed(t, p, err)
			}
			dir, err := p.Dir()
			if err != nil {
				return failed(t, p, err)
			}
			writef(t, p.Stdout(), "uid %d in %s\n", p.Uid(), dir)
			return 0
		}}},
		Network: linux.NetworkConfig{Allow: []*net.AllowPolicy{net.Allow("service.test").Port(port)}},
	}, worldLookup, worldDial)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, vm)
	got := sh(t, vm, fmt.Sprintf(`cat /data/shared/from-host && echo "from the image" > /data/shared/from-guest
		hosted
		wget -T 5 -qO- http://service.test:%d/`, port))
	if want := "the host's file\nfrom the first layer\nuid 1000 in /work/made\nover the network\n"; got != want {
		t.Errorf("mount, host program and network of an image:\n got %q\nwant %q", got, want)
	}
	if written, err := os.ReadFile(filepath.Join(host, "from-guest")); err != nil || string(written) != "from the image\n" {
		t.Errorf("the file written to the mount: %q, %v", written, err)
	}
}

// serve starts a server in the machine that answers each connection to
// its port with a line that has what the connection sent, and returns
// once it listens.
func serveInGuest(t *testing.T, vm *linux.Machine, port int) {
	t.Helper()
	// nc of the base system: -l listens, -k for more than one
	// connection, -e runs a program on each.
	cmd := vm.Command("sh", "-c", fmt.Sprintf(`nc -lk -p %d -e sh -c 'read line; echo "guest heard: $line"' &
		while ! nc -z 127.0.0.1 %d 2>/dev/null; do sleep 0.05; done`, port, port))
	cmd.User = "root"
	if err := cmd.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A published port stops listening at its Close, before the machine's.
func TestPublishedPortCloses(t *testing.T) {
	vm := boot(t, linux.Config{})
	serveInGuest(t, vm, 7000)
	port, err := vm.Publish("tcp", "127.0.0.1:0", "127.0.0.1:7000")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := stdnet.Dial("tcp", port.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	closeNow(t, conn)
	if err := port.Close(); err != nil {
		t.Fatal(err)
	}
	if conn, err := stdnet.Dial("tcp", port.Addr().String()); err == nil {
		closeNow(t, conn)
		t.Error("a closed port still takes connections")
	}
}

func TestDialReachesAServerOfTheGuest(t *testing.T) {
	// A machine without a network: the connection needs none.
	vm := boot(t, linux.Config{})
	serveInGuest(t, vm, 7000)
	ctx := context.Background()
	for range 3 {
		conn, err := vm.Dial(ctx, "tcp", "127.0.0.1:7000")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(conn, "hello from the host\n"); err != nil {
			t.Fatal(err)
		}
		answer, err := io.ReadAll(conn)
		if err != nil || string(answer) != "guest heard: hello from the host\n" {
			t.Errorf("the guest's answer: %q, %v", answer, err)
		}
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	}

	// Where nothing listens the guest's kernel refuses, and a network
	// that is none is refused before the guest is asked.
	if conn, err := vm.Dial(ctx, "tcp", "127.0.0.1:7001"); !errors.Is(err, linux.ECONNREFUSED) {
		t.Errorf("a port nobody listens on: %v, %v", conn, err)
	}
	if conn, err := vm.Dial(ctx, "ip", "127.0.0.1"); err == nil {
		t.Errorf("a network that is neither streams nor datagrams: %v", conn)
	}
	// A read that waits ends at its deadline.
	conn, err := vm.Dial(ctx, "tcp", "127.0.0.1:7000")
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, conn)
	if err := conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("a read past its deadline: %v", err)
	}
	// A context that is over ends the connecting.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if conn, err := vm.Dial(gone, "tcp", "127.0.0.1:7000"); !errors.Is(err, context.Canceled) {
		t.Errorf("with a context that is over: %v, %v", conn, err)
	}
}

func TestPublishMakesAGuestServerReachableOnTheHost(t *testing.T) {
	vm, err := linux.New(linux.Config{Limits: linux.Limits{MemoryBytes: 128 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	// Closed by the test, and again at its end, which does nothing.
	closeAtEnd(t, vm)
	serveInGuest(t, vm, 7000)
	published, err := vm.Publish("tcp", "127.0.0.1:0", "127.0.0.1:7000")
	if err != nil {
		t.Fatal(err)
	}
	address := published.Addr()
	ask := func(line string) (string, error) {
		conn, err := stdnet.Dial("tcp", address.String())
		if err != nil {
			return "", err
		}
		if _, err := io.WriteString(conn, line+"\n"); err != nil {
			return "", errors.Join(err, conn.Close())
		}
		answer, err := io.ReadAll(conn)
		return string(answer), errors.Join(err, conn.Close())
	}
	// Several connections at once, each with its own answer.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			line := fmt.Sprintf("connection %d", i)
			if answer, err := ask(line); err != nil || answer != "guest heard: "+line+"\n" {
				t.Errorf("%s: %q, %v", line, answer, err)
			}
		})
	}
	wg.Wait()

	// A published address whose guest address has no server takes the
	// connection and ends it.
	emptyPort, err := vm.Publish("tcp", "127.0.0.1:0", "127.0.0.1:7001")
	if err != nil {
		t.Fatal(err)
	}
	if conn, err := stdnet.Dial("tcp", emptyPort.Addr().String()); err == nil {
		if answer, err := io.ReadAll(conn); err != nil || len(answer) != 0 {
			t.Errorf("without a server in the guest: %q, %v", answer, err)
		}
		closeNow(t, conn)
	}
	// The machine's end is the address's.
	if err := vm.Close(); err != nil {
		t.Fatal(err)
	}
	if conn, err := stdnet.Dial("tcp", address.String()); err == nil {
		closeNow(t, conn)
		t.Error("the published address takes connections after the machine's end")
	}
	if _, err := vm.Publish("tcp", "127.0.0.1:0", "127.0.0.1:7000"); !errors.Is(err, linux.ErrStopped) {
		t.Errorf("publishing on a machine that has ended: %v", err)
	}
}

func TestPublishReachesAServerOfAnImage(t *testing.T) {
	image := loadImage(t, ocitest.TestImage(t))
	vm := boot(t, linux.Config{Image: image})
	// The image's own server, started as the image's program would be.
	server := vm.Entrypoint(`exec nc -lk -p 8080 -e sh -c 'read line; echo "$(id -un) heard: $line"'`)
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	published, err := vm.Publish("tcp", "127.0.0.1:0", "127.0.0.1:8080")
	if err != nil {
		t.Fatal(err)
	}
	address := published.Addr()
	// The server takes a moment to listen: until then a connection is
	// closed, or reset, without an answer.
	var answer []byte
	for range 100 {
		conn, err := stdnet.Dial("tcp", address.String())
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.WriteString(conn, "over the published address\n")
		if err == nil {
			answer, err = io.ReadAll(conn)
		}
		closeNow(t, conn)
		if err == nil && len(answer) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if string(answer) != "app heard: over the published address\n" {
		t.Errorf("the image's server through the published address: %q", answer)
	}
}

// archiveOf is a tar archive of entries.
func archiveOf(t *testing.T, entries ...ocitest.Entry) *bytes.Reader {
	return bytes.NewReader(ocitest.Layer(t, entries...))
}

func TestCopyCarriesFilesInAndOut(t *testing.T) {
	ctx := context.Background()
	for name, vm := range map[string]*linux.Machine{
		"the base system": boot(t, linux.Config{}),
		"an image":        boot(t, linux.Config{Image: loadImage(t, ocitest.TestImage(t))}),
	} {
		t.Run(name, func(t *testing.T) {
			in := archiveOf(t,
				ocitest.Dir("conf/", 0o750),
				ocitest.Owned(ocitest.File("conf/app.ini", "key = value\n", 0o640), 1000, 1000),
				ocitest.File("conf/run.sh", "#!/bin/sh\necho ran\n", 0o4755),
				ocitest.Symlink("conf/current", "app.ini"),
				ocitest.Hardlink("conf/same", "conf/app.ini"),
				// Where a directory on the way is missing, and a path
				// that tries to leave the directory.
				ocitest.File("deep/er/file", "deep\n", 0o644),
				ocitest.File("../../outside", "stays inside\n", 0o644),
			)
			if err := vm.CopyTo(ctx, "/opt/made/here", in); err != nil {
				t.Fatal(err)
			}
			cmd := vm.Command("sh", "-c", `cd /opt/made/here && stat -c '%n %a %u:%g %h' conf conf/app.ini conf/run.sh conf/same deep/er/file outside
				readlink conf/current; cat conf/current outside; conf/run.sh; [ -e /outside ] || echo absent`)
			cmd.User = "root"
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Run(ctx); err != nil {
				t.Fatalf("%v\n%s", err, out.String())
			}
			want := "conf 750 0:0 2\nconf/app.ini 640 1000:1000 2\nconf/run.sh 4755 0:0 1\nconf/same 640 1000:1000 2\ndeep/er/file 644 0:0 1\noutside 644 0:0 1\n" +
				"app.ini\nkey = value\nstays inside\nran\nabsent\n"
			if out.String() != want {
				t.Errorf("the files copied in:\n got %q\nwant %q", out.String(), want)
			}

			// Out again: a tree under its own name, and one file.
			var tree bytes.Buffer
			if err := vm.CopyFrom(ctx, "/opt/made/here/conf", &tree); err != nil {
				t.Fatal(err)
			}
			var listed []string
			r := tar.NewReader(&tree)
			for {
				header, err := r.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				content, err := io.ReadAll(r)
				if err != nil {
					t.Fatal(err)
				}
				listed = append(listed, fmt.Sprintf("%s %o %d:%d %q %q", header.Name, header.Mode, header.Uid, header.Gid, header.Linkname, content))
			}
			slices.Sort(listed)
			wantTree := []string{
				`conf/ 750 0:0 "" ""`,
				`conf/app.ini 640 1000:1000 "" "key = value\n"`,
				`conf/current 777 0:0 "app.ini" ""`,
				`conf/run.sh 4755 0:0 "" "#!/bin/sh\necho ran\n"`,
				`conf/same 640 1000:1000 "" "key = value\n"`,
			}
			if !slices.Equal(listed, wantTree) {
				t.Errorf("the tree copied out:\n got %q\nwant %q", listed, wantTree)
			}
			var one bytes.Buffer
			if err := vm.CopyFrom(ctx, "/opt/made/here/deep/er/file", &one); err != nil {
				t.Fatal(err)
			}
			r = tar.NewReader(&one)
			if header, err := r.Next(); err != nil || header.Name != "file" {
				t.Errorf("one file copied out: %+v, %v", header, err)
			}
			// As docker cp's: a path that ends in "/." is the directory's
			// contents under ".", and one that ends in "/" or "/." is the
			// directory a link at its end leads to, under the name asked.
			namesOf := func(name string) ([]string, error) {
				var archive bytes.Buffer
				if err := vm.CopyFrom(ctx, name, &archive); err != nil {
					return nil, err
				}
				var names []string
				r := tar.NewReader(&archive)
				for {
					header, err := r.Next()
					if errors.Is(err, io.EOF) {
						return names, nil
					}
					if err != nil {
						return nil, err
					}
					names = append(names, header.Name)
				}
			}
			link := vm.Command("busybox", "ln", "-s", "/opt/made/here/deep", "/opt/made/linked")
			link.User = "root"
			if err := link.Run(ctx); err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string][]string{
				"/opt/made/here/deep/.": {"./", "./er/", "./er/file"},
				"/opt/made/linked/":     {"linked/", "linked/er/", "linked/er/file"},
				"/opt/made/linked/.":    {"./", "./er/", "./er/file"},
				"/opt/made/linked":      {"linked"},
			} {
				got, err := namesOf(name)
				if slices.Sort(got); err != nil || !slices.Equal(got, want) {
					t.Errorf("copying out %s: %q, %v; want %q", name, got, err, want)
				}
			}
			// The root, whose /proc is an empty directory, as docker's.
			for name, want := range map[string][]string{"/": {".", "opt/made/linked", "proc/"}, "/.": {"./", "./opt/made/linked", "./proc/"}} {
				got, err := namesOf(name)
				if err != nil {
					t.Fatalf("copying out %s: %v", name, err)
				}
				for _, entry := range want {
					if !slices.Contains(got, entry) && !slices.Contains(got, entry+"/") {
						t.Errorf("copying out %s: no %s", name, entry)
					}
				}
				if slices.ContainsFunc(got, func(entry string) bool { return strings.Contains(entry, "proc/self") }) {
					t.Errorf("copying out %s: /proc's files", name)
				}
			}
			// A file the kernel makes up as it is read, whose size says
			// nothing of it, is all there.
			var version bytes.Buffer
			if err := vm.CopyFrom(ctx, "/proc/version", &version); err != nil {
				t.Fatalf("copying out /proc/version: %v", err)
			}
			r = tar.NewReader(&version)
			if header, err := r.Next(); err != nil || header.Name != "version" {
				t.Errorf("/proc/version copied out: %+v, %v", header, err)
			} else if content, err := io.ReadAll(r); err != nil || !strings.HasPrefix(string(content), "Linux version ") {
				t.Errorf("/proc/version copied out: %q, %v", content, err)
			}
			if _, err := namesOf("/opt/made/here/deep/er/file/."); !errors.Is(err, linux.Errno(syscall.ENOTDIR)) {
				t.Errorf("copying out a file's /.: %v", err)
			}
			// What is not there says so.
			if err := vm.CopyFrom(ctx, "/no/such/file", io.Discard); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("copying out what is not there: %v", err)
			}
			// What is no archive is a failure without an error number.
			var failed *linux.CopyError
			var exit *linux.ExitError
			if err := vm.CopyTo(ctx, "/opt", strings.NewReader("not an archive")); !errors.As(err, &failed) || !errors.As(failed.Err, &exit) {
				t.Errorf("copying in what is no archive: %v", err)
			}
		})
	}
}

// Shutdown waits for what the guest sends on a published port before
// its side ends: a machine closed right after it loses nothing.
func TestPublishedPortShutdownPassesOnWhatTheGuestSent(t *testing.T) {
	vm, err := linux.New(linux.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vm.Close() }) //nolint:errcheck // closed in the test already
	ctx := context.Background()
	published, err := vm.Publish("tcp", "127.0.0.1:0", "127.0.0.1:9000")
	if err != nil {
		t.Fatal(err)
	}
	server := vm.Command("sh", "-c", `nc -l -p 9000 -e sh -c 'echo hello; read line; sleep 1; echo "heard: $line"' &
until busybox grep -q ':2328 00000000:0000 0A' /proc/net/tcp; do sleep 0.01; done`)
	if err := server.Run(ctx); err != nil {
		t.Fatal(err)
	}
	conn, err := stdnet.Dial("tcp", published.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() //nolint:errcheck // read to its end below
	// The greeting tells the connection is carried: one the port has
	// not taken yet is the listener's, which Shutdown closes.
	greeting := make([]byte, len("hello\n"))
	if _, err := io.ReadFull(conn, greeting); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "through the port\n"); err != nil {
		t.Fatal(err)
	}
	type read struct {
		answer []byte
		err    error
	}
	answered := make(chan read, 1)
	go func() {
		answer, err := io.ReadAll(conn)
		answered <- read{answer, err}
	}()
	// The guest's server answers a second later; the machine closes as
	// soon as Shutdown returns.
	shutdown, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := published.Shutdown(shutdown); err != nil {
		t.Fatal(err)
	}
	if err := vm.Close(); err != nil {
		t.Fatal(err)
	}
	// A port closed already is shut down all the same.
	if err := published.Shutdown(shutdown); err != nil {
		t.Errorf("Shutdown of a port closed already: %v", err)
	}
	if got := <-answered; got.err != nil || string(got.answer) != "heard: through the port\n" {
		t.Errorf("what the guest sent before the machine closed: %q, %v", got.answer, got.err)
	}
}

// Shutdown waits no longer than its ctx for a guest's side that does
// not end.
func TestPublishedPortShutdownEndsWithItsContext(t *testing.T) {
	vm := boot(t, linux.Config{})
	published, err := vm.Publish("tcp", "127.0.0.1:0", "127.0.0.1:9000")
	if err != nil {
		t.Fatal(err)
	}
	if err := vm.Command("sh", "-c", `nc -l -p 9000 -e sh -c 'echo hello; sleep 1000' &
until busybox grep -q ':2328 00000000:0000 0A' /proc/net/tcp; do sleep 0.01; done`).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	conn, err := stdnet.Dial("tcp", published.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() //nolint:errcheck // the machine's end ends it
	// The greeting tells the connection is carried.
	greeting := make([]byte, len("hello\n"))
	if _, err := io.ReadFull(conn, greeting); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := published.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown with a guest's side that does not end: %v", err)
	}
}

func TestDialAndPublishCarryDatagrams(t *testing.T) {
	vm := boot(t, linux.Config{})
	// A server of datagrams in the guest that answers every sender:
	// the base system's time server (NTP, port 123).
	start := vm.Command("sh", "-c", "ntpd -n -l > /dev/null 2>&1 & sleep 0.3")
	start.User = "root"
	if err := start.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A client's request (version 4, mode 3) is answered by a server's
	// packet (mode 4) of the same 48 bytes.
	ask := func(conn stdnet.Conn) error {
		if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			return err
		}
		request := make([]byte, 48)
		request[0] = 4<<3 | 3
		if _, err := conn.Write(request); err != nil {
			return err
		}
		answer := make([]byte, 1500)
		n, err := conn.Read(answer)
		if err != nil {
			return err
		}
		if n != 48 || answer[0]&7 != 4 {
			return fmt.Errorf("an answer of %d bytes that starts with %#x", n, answer[0])
		}
		return nil
	}
	// Directly, each Write a datagram and each Read one.
	direct, err := vm.Dial(context.Background(), "udp", "127.0.0.1:123")
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, direct)
	for range 3 {
		if err := ask(direct); err != nil {
			t.Errorf("a datagram to the guest: %v", err)
		}
	}

	// Through a published address, from several senders at once: each
	// gets the answers to its own datagrams.
	published, err := vm.Publish("udp", "127.0.0.1:0", "127.0.0.1:123")
	if err != nil {
		t.Fatal(err)
	}
	address := published.Addr()
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			sender, err := stdnet.Dial("udp", address.String())
			if err != nil {
				t.Error(err)
				return
			}
			for range 3 {
				if err := ask(sender); err != nil {
					t.Errorf("sender %d: %v", i, err)
				}
			}
			closeNow(t, sender)
		})
	}
	wg.Wait()
	if _, err := vm.Publish("sctp", "127.0.0.1:0", "127.0.0.1:123"); err == nil {
		t.Error("published on a network that is neither tcp nor udp")
	}
}

func TestMachineOnANetworkIsCalledByItsName(t *testing.T) {
	var network linux.Network
	vm := boot(t, linux.Config{
		Image:   loadImage(t, ocitest.TestImage(t)),
		Network: linux.NetworkConfig{Join: &network, Name: "web-1"},
	})
	// The image's programs see the name, and find the machine by it
	// without asking a name server.
	if got := sh(t, vm, "cat /proc/sys/kernel/hostname /etc/hostname; while read address name; do [ $name != web-1 ] || echo $address; done < /etc/hosts"); got != "web-1\nweb-1\n127.0.0.1\n" {
		t.Errorf("the machine's name in its image: %q", got)
	}
}

func TestProgramOnATerminal(t *testing.T) {
	ctx := context.Background()
	for name, vm := range map[string]*linux.Machine{
		"the base system": boot(t, linux.Config{}),
		"an image":        boot(t, linux.Config{Image: loadImage(t, ocitest.TestImage(t))}),
	} {
		t.Run(name, func(t *testing.T) {
			// What a program sees of its terminal.
			cmd := vm.Command("sh", "-c", `[ -t 0 ] && [ -t 1 ] && [ -t 2 ] && echo "a terminal of $(stty size) for $TERM"; echo to stderr >&2`)
			cmd.Terminal = &linux.Terminal{Rows: 40, Cols: 132, Term: "vt100"}
			var out bytes.Buffer
			cmd.Stdout = &out
			if err := cmd.Run(ctx); err != nil {
				t.Fatal(err)
			}
			// A terminal ends its lines with a carriage return too, and
			// has one stream for output and errors.
			if got := out.String(); got != "a terminal of 40 132 for vt100\r\nto stderr\r\n" {
				t.Errorf("a program on a terminal: %q", got)
			}

			// An interactive shell: it has job control, hears of a new
			// window size, and its foreground program is interrupted by
			// the terminal's interrupt key.
			shell := vm.Command("sh")
			shell.Terminal = &linux.Terminal{}
			keys, typed := io.Pipe()
			screen := &watched{}
			shell.Stdin, shell.Stdout = keys, screen
			if err := shell.Start(ctx); err != nil {
				t.Fatal(err)
			}
			typeLine := func(line, until string) {
				t.Helper()
				if _, err := io.WriteString(typed, line); err != nil {
					t.Fatal(err)
				}
				if !screen.waitFor(until, 10*time.Second) {
					t.Fatalf("after %q the terminal did not show %q:\n%s", line, until, screen.String())
				}
			}
			typeLine("stty size; echo first-done\n", "24 80\r\nfirst-done")
			if err := shell.Resize(50, 100); err != nil {
				t.Fatal(err)
			}
			typeLine("stty size; echo second-done\n", "50 100\r\nsecond-done")
			// (The key is typed once the shell has let go of the
			// terminal for its program, which the program's own first
			// output shows: a job's process has the terminal before it
			// runs, where the shell's echo would print before it gives
			// the terminal up.)
			typeLine("sh -c 'echo now-running; exec sleep 1000'\n", "\nnow-running")
			typeLine("\x03", "^C")
			typeLine("echo interrupted-with-$?\n", "interrupted-with-130")
			typeLine("exit 7\n", "exit 7")
			var exit *linux.ExitError
			if err := shell.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 7 {
				t.Errorf("the shell's end: %v", err)
			}
			closeNow(t, typed)
			if strings.Contains(screen.String(), "job control") {
				t.Errorf("the shell has no job control:\n%s", screen.String())
			}
		})
	}
}

// watched collects what a program writes, for a test to wait for.
type watched struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *watched) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *watched) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// waitFor waits until the program has written text.
func (w *watched) waitFor(text string, limit time.Duration) bool {
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if strings.Contains(w.String(), text) {
			return true
		}
	}
	return false
}
