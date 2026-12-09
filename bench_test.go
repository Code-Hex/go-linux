package linux_test

import (
	"context"
	"errors"
	"fmt"
	stdnet "net"
	"net/http"
	"os"
	"strings"
	"testing"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/net"
)

func benchImage(b *testing.B) linux.Image {
	const path = "testdata/alpine.erofs"
	image, err := linux.OpenImageFile(path)
	if errors.Is(err, os.ErrNotExist) {
		b.Skipf("%s is absent: run `make testdata`", path)
	}
	if err != nil {
		b.Fatal(err)
	}
	closeAtEnd(b, image)
	return image
}

// BenchmarkBootToFirstExec measures a machine from New to the result of
// its first program, and its Close.
func BenchmarkBootToFirstExec(b *testing.B) {
	for _, c := range []struct {
		name  string
		image func(*testing.B) linux.Image
	}{
		{"base", func(*testing.B) linux.Image { return nil }},
		{"alpine", benchImage},
	} {
		b.Run(c.name, func(b *testing.B) {
			image := c.image(b)
			ctx := context.Background()
			for b.Loop() {
				vm, err := linux.New(linux.Config{Image: image})
				if err != nil {
					b.Fatal(err)
				}
				if _, err := vm.Exec(ctx, "true"); err != nil {
					b.Fatal(err)
				}
				if err := vm.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkExec measures one short program on a machine that is up.
func BenchmarkExec(b *testing.B) {
	vm, err := linux.New(linux.Config{Image: benchImage(b)})
	if err != nil {
		b.Fatal(err)
	}
	closeAtEnd(b, vm)
	ctx := context.Background()
	if _, err := vm.Exec(ctx, "true"); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if _, err := vm.Exec(ctx, "true"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkBootWithMountAndNetwork measures a machine whose Config has
// a host directory mounted and a network, from New (which waits for
// both) to the result of its first program, and its Close.
func BenchmarkBootWithMountAndNetwork(b *testing.B) {
	dir, err := linux.OpenHostDir(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	closeAtEnd(b, dir)
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		config linux.Config
	}{
		{"mount", linux.Config{Mounts: []linux.Mount{{Path: "/mnt/host", FS: dir}}}},
		{"network", linux.Config{Network: linux.NetworkConfig{Allow: []*net.AllowPolicy{net.AllowAll()}}}},
	} {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				vm, err := linux.NewOnNetwork(c.config, worldLookup, worldDial)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := vm.Exec(ctx, "true"); err != nil {
					b.Fatal(err)
				}
				if err := vm.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// transferBytes is how much each transfer benchmark moves per
// iteration.
const transferBytes = 64 << 20

// run runs a shell script that must succeed.
func run(b *testing.B, vm *linux.Machine, script string) {
	b.Helper()
	res, err := vm.Exec(context.Background(), "sh", "-c", script)
	if err != nil {
		b.Fatal(err)
	}
	if res.ExitCode != 0 {
		b.Fatalf("%s: exit code %d: %s", script, res.ExitCode, res.Stderr)
	}
}

// BenchmarkMountedFile measures the guest reading and writing one 64 MiB
// file of a mounted host directory, 1 MiB at a time. The read is of a
// file the guest has not read before in the iteration's machine state:
// the guest's page cache is dropped first.
func BenchmarkMountedFile(b *testing.B) {
	root := b.TempDir()
	if err := os.WriteFile(root+"/in", make([]byte, transferBytes), 0o644); err != nil {
		b.Fatal(err)
	}
	dir, err := linux.OpenHostDir(root)
	if err != nil {
		b.Fatal(err)
	}
	closeAtEnd(b, dir)
	vm, err := linux.New(linux.Config{Mounts: []linux.Mount{{Path: "/mnt/host", FS: dir}}})
	if err != nil {
		b.Fatal(err)
	}
	closeAtEnd(b, vm)
	b.Run("read", func(b *testing.B) {
		b.SetBytes(transferBytes)
		for b.Loop() {
			run(b, vm, "echo 3 > /proc/sys/vm/drop_caches; dd if=/mnt/host/in of=/dev/null bs=1M 2>/dev/null")
		}
	})
	b.Run("write", func(b *testing.B) {
		b.SetBytes(transferBytes)
		for b.Loop() {
			run(b, vm, "dd if=/dev/zero of=/mnt/host/out bs=1M count=64 2>/dev/null")
		}
	})
}

// BenchmarkNetworkDownload measures the guest fetching 64 MiB over HTTP
// from a server on the host's loopback, through the network stack and
// the policy.
func BenchmarkNetworkDownload(b *testing.B) {
	payload := make([]byte, transferBytes)
	l, err := stdnet.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write(payload); err != nil {
			b.Error(err)
		}
	})}
	serveUntilEnd(b, server, l)
	vm, err := linux.NewOnNetwork(linux.Config{
		Network: linux.NetworkConfig{Allow: []*net.AllowPolicy{net.Allow("service.test")}},
	}, worldLookup, worldDial)
	if err != nil {
		b.Fatal(err)
	}
	closeAtEnd(b, vm)
	script := fmt.Sprintf("wget -qO /dev/null http://service.test:%d/", l.Addr().(*stdnet.TCPAddr).Port)
	b.SetBytes(transferBytes)
	for b.Loop() {
		run(b, vm, script)
	}
}

// snapshotCases are the machines the snapshot benchmarks save: the base
// system, and Alpine after a program has read a good part of its image.
var snapshotCases = []struct {
	name    string
	image   func(*testing.B) linux.Image
	prepare string
}{
	{"base", func(*testing.B) linux.Image { return nil }, "true"},
	{"alpine", benchImage, "find /usr /lib /bin /etc -type f | xargs cat > /dev/null"},
}

type countingWriter int64

func (c *countingWriter) Write(p []byte) (int, error) {
	*c += countingWriter(len(p))
	return len(p), nil
}

// BenchmarkSnapshot measures Snapshot of an idle machine that runs on,
// and reports the size of the snapshot's file form.
func BenchmarkSnapshot(b *testing.B) {
	for _, c := range snapshotCases {
		b.Run(c.name, func(b *testing.B) {
			vm, err := linux.New(linux.Config{Image: c.image(b)})
			if err != nil {
				b.Fatal(err)
			}
			closeAtEnd(b, vm)
			ctx := context.Background()
			if _, err := vm.Exec(ctx, "sh", "-c", c.prepare); err != nil {
				b.Fatal(err)
			}
			var size countingWriter
			for b.Loop() {
				snap, err := vm.Snapshot(ctx)
				if err != nil {
					b.Fatal(err)
				}
				size = 0
				if _, err := snap.WriteTo(&size); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(size)/(1<<20), "MiB")
		})
	}
}

// BenchmarkRestoreToFirstExec measures a machine from Restore to the
// result of its first program, and its Close: BenchmarkBootToFirstExec
// for a machine that starts from a snapshot.
func BenchmarkRestoreToFirstExec(b *testing.B) {
	for _, c := range snapshotCases {
		b.Run(c.name, func(b *testing.B) {
			image := c.image(b)
			ctx := context.Background()
			vm, err := linux.New(linux.Config{Image: image})
			if err != nil {
				b.Fatal(err)
			}
			if _, err := vm.Exec(ctx, "sh", "-c", c.prepare); err != nil {
				b.Fatal(err)
			}
			snap, err := vm.Snapshot(ctx)
			if err != nil {
				b.Fatal(err)
			}
			if err := vm.Close(); err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				restored, err := linux.Restore(snap, linux.Config{Image: image})
				if err != nil {
					b.Fatal(err)
				}
				if _, err := restored.Exec(ctx, "true"); err != nil {
					b.Fatal(err)
				}
				if err := restored.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkHostProgram measures what a host program costs a machine:
// boot is a machine with one from New to the result of its first run
// and its Close (against BenchmarkBootToFirstExec/base, a machine
// without), and run one Exec of a program that returns at once (against
// BenchmarkExec, a guest program that does). The others are one Exec of
// a program that makes requests to the guest's kernel: stat 1000 of
// them, file 16 MiB written to a file of the guest in 64 KiB pieces,
// pipe the same to a pipe another guest program reads, and null to
// /dev/null.
func BenchmarkHostProgram(b *testing.B) {
	ctx := context.Background()
	write := func(to *linux.File) error {
		piece := make([]byte, 64<<10)
		for range (16 << 20) / len(piece) {
			if _, err := to.Write(piece); err != nil {
				return err
			}
		}
		return nil
	}
	works := map[string]func(*linux.Process) error{
		"run": func(*linux.Process) error { return nil },
		"stat": func(p *linux.Process) error {
			for range 1000 {
				if _, err := p.Stat("/etc/passwd"); err != nil {
					return err
				}
			}
			return nil
		},
		"file": func(p *linux.Process) error {
			f, err := p.OpenFile("/tmp/written", linux.O_WRONLY|linux.O_CREATE|linux.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			return errors.Join(write(f), f.Close())
		},
		"stdout": func(p *linux.Process) error { return write(p.Stdout()) },
	}
	config := program(func(_ context.Context, p *linux.Process) int {
		if err := works[p.Args()[1]](p); err != nil {
			return failed(b, p, err)
		}
		return 0
	})
	b.Run("boot", func(b *testing.B) {
		for b.Loop() {
			vm, err := linux.New(config)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := vm.Exec(ctx, "hosted", "run"); err != nil {
				b.Fatal(err)
			}
			if err := vm.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})
	vm, err := linux.New(config)
	if err != nil {
		b.Fatal(err)
	}
	closeAtEnd(b, vm)
	for _, c := range []struct{ name, script string }{
		{"run", "hosted run"},
		{"stat", "hosted stat"},
		{"file", "hosted file"},
		{"pipe", "hosted stdout | cat > /dev/null"},
		{"null", "hosted stdout > /dev/null"},
	} {
		b.Run(c.name, func(b *testing.B) {
			args := strings.Fields(c.script)
			if strings.ContainsAny(c.script, "|>") {
				args = []string{"sh", "-c", c.script}
			}
			for b.Loop() {
				if res, err := vm.Exec(ctx, args[0], args[1:]...); err != nil || res.ExitCode != 0 {
					b.Fatal(err, res)
				}
			}
		})
	}
}
