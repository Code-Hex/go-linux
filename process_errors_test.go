package linux_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	stdnet "net"
	"strings"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
)

// expect is a list of operations of a host program and the errors they
// have to fail with, each matched with errors.Is.
type expect []struct {
	what string
	err  error
	want error
}

// unmet is what of e did not fail as it had to, nil if all did.
func (e expect) unmet() error {
	var missed []string
	for _, c := range e {
		if !errors.Is(c.err, c.want) {
			missed = append(missed, fmt.Sprintf("%s: %v, want %v", c.what, c.err, c.want))
		}
	}
	if len(missed) == 0 {
		return nil
	}
	return errors.New(strings.Join(missed, "\n"))
}

// A Process refuses what cannot be a path, a program or an address of
// the guest before the guest is asked, as the guest's kernel would
// refuse it, and passes on the errors the guest's kernel gives, those
// this package names and the others by number.
func TestHostProgramGetsErrorsOfWhatItAsks(t *testing.T) {
	vm := boot(t, program(func(_ context.Context, p *linux.Process) int {
		err := func() error {
			if err := p.Mkdir("/tmp/dir", 0o755); err != nil {
				return err
			}
			child, err := p.Start(linux.Spawn{Args: []string{"/bin/true"}})
			if err != nil {
				return err
			}
			if err := child.Wait(); err != nil {
				return err
			}
			// A pipe of the guest that nothing reads, which a write
			// that must not wait cannot open (ENXIO, a number this
			// package does not name).
			fifo, err := p.Start(linux.Spawn{Args: []string{"/bin/mkfifo", "/tmp/fifo"}})
			if err != nil {
				return err
			}
			if err := fifo.Wait(); err != nil {
				return err
			}
			// The text of an Errno this package does not name is the
			// subject here, not a way to tell errors apart.
			_, noReader := p.OpenFile("/tmp/fifo", linux.O_WRONLY|linux.O_NONBLOCK, 0)
			var errno linux.Errno
			if !errors.As(noReader, &errno) || errno != 6 || errno.Error() != "Linux error 6" {
				return fmt.Errorf("a pipe without a reader: %w", noReader)
			}
			_, dial := p.DialTimeout("tcp", "127.0.0.1:1\x00", time.Second)
			var op *stdnet.OpError
			if !errors.As(dial, &op) || op.Addr.Network() != "guest" || op.Addr.String() != "127.0.0.1:1\x00" {
				return fmt.Errorf("the error of a dial: %w", dial)
			}
			return expect{
				{"stat of an empty path", errorOf(p.Stat("")), fs.ErrNotExist},
				{"stat of a path with a NUL", errorOf(p.Stat("/tmp\x00")), fs.ErrInvalid},
				{"stat of a path too long", errorOf(p.Stat("/" + strings.Repeat("a", 5000))), linux.ENAMETOOLONG},
				{"mkdir where a directory is", p.Mkdir("/tmp/dir", 0o755), fs.ErrExist},
				{"rename of a missing file", p.Rename("/tmp/absent", "/tmp/other"), fs.ErrNotExist},
				{"rename to an empty path", p.Rename("/tmp/dir", ""), fs.ErrNotExist},
				{"link from a path with a NUL", p.Link("/tmp/dir\x00", "/tmp/other"), fs.ErrInvalid},
				{"symlink to a path with a NUL", p.Symlink("/tmp\x00", "/tmp/link"), fs.ErrInvalid},
				{"symlink at an empty path", p.Symlink("/tmp", ""), fs.ErrNotExist},
				{"symlink where a directory is", p.Symlink("/tmp", "/tmp/dir"), fs.ErrExist},
				{"symlink to a target too long", p.Symlink("/"+strings.Repeat("a", 5000), "/tmp/long"), linux.ENAMETOOLONG},
				// What does not fit a request is refused, and the
				// process goes on.
				{"start with arguments larger than a request", errorOf(p.Start(linux.Spawn{Args: []string{"/bin/echo", strings.Repeat("a", 2<<20)}})), linux.E2BIG},
				{"dial of an address larger than a request", errorOf(p.Dial("tcp", strings.Repeat("a", 2<<20)+":1")), linux.E2BIG},
				{"stat after the refusals", errorOf(p.Stat("/tmp/absent")), fs.ErrNotExist},
				{"dial of an address with a NUL", dial, linux.EINVAL},
				{"start of a program with a NUL", errorOf(p.Start(linux.Spawn{Args: []string{"/bin/echo", "a\x00b"}})), fs.ErrInvalid},
				{"start in a directory with a NUL", errorOf(p.Start(linux.Spawn{Args: []string{"/bin/true"}, Dir: "/\x00"})), fs.ErrInvalid},
				{"signal to a child already waited for", child.Signal(linux.SIGTERM), linux.ESRCH},
				{"open of a pipe without a reader", noReader, linux.Errno(6)},
			}.unmet()
		}()
		if err != nil {
			return failed(t, p, err)
		}
		return 0
	}))
	res, err := vm.Exec(context.Background(), "hosted")
	if err != nil || res.ExitCode != 0 {
		t.Errorf("the host program: %+v, %v", res, err)
	}
}

// A file of one process is none of another's: Start refuses to give it
// to a child.
func TestHostProgramCannotGiveAChildAnotherProcesssFile(t *testing.T) {
	ctx := context.Background()
	others := make(chan *linux.File, 1)
	vm := boot(t, program(func(_ context.Context, p *linux.Process) int {
		// The program runs only after the test has sent the file.
		_, err := p.Start(linux.Spawn{Args: []string{"/bin/true"}, Stdout: <-others})
		if !errors.Is(err, linux.EBADF) {
			t.Errorf("Start with a file of another process: %v, want EBADF", err)
		}
		return 0
	}))
	fsys := openFS(t, vm)
	file, err := fsys.Open("etc/passwd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	others <- file.(*linux.File)
	if res, err := vm.Exec(ctx, "hosted"); err != nil || res.ExitCode != 0 {
		t.Errorf("the host program: %+v, %v", res, err)
	}
}

// A host program's files are synced and named by how they were opened,
// a link's own times change with Lchtimes, and a working directory that
// was removed has no name.
func TestHostProgramSyncsFilesAndChangesALinksTimes(t *testing.T) {
	mtime := time.Unix(1_100_000_000, 0)
	got := hosted(t, func(p *linux.Process) error {
		file, err := p.OpenFile("/tmp/file", linux.O_WRONLY|linux.O_CREATE, 0o644)
		if err != nil {
			return err
		}
		if _, err := file.Write([]byte("synced\n")); err != nil {
			return err
		}
		if err := file.Sync(); err != nil {
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
		if err := p.Symlink("file", "/tmp/link"); err != nil {
			return err
		}
		if err := p.Lchtimes("/tmp/link", time.Time{}, mtime); err != nil {
			return err
		}
		link, err := p.Lstat("/tmp/link")
		if err != nil {
			return err
		}
		target, err := p.Stat("/tmp/link")
		if err != nil {
			return err
		}
		if err := p.Mkdir("/tmp/gone", 0o755); err != nil {
			return err
		}
		if err := p.Chdir("/tmp/gone"); err != nil {
			return err
		}
		if err := p.Remove("/tmp/gone"); err != nil {
			return err
		}
		_, removed := p.Dir()
		_, err = fmt.Fprintf(p.Stdout(), "%s link:%v target:%v removed:%v\n", file.Name(), link.ModTime().Equal(mtime), target.ModTime().Equal(mtime), errors.Is(removed, fs.ErrNotExist))
		return err
	})
	if want := "/tmp/file link:true target:false removed:true\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// ReadDir tells each kind of file by its entry, as Info and Stat do by
// the file's mode; an entry whose file was removed since has no Info.
func TestHostProgramReadsEveryKindOfFile(t *testing.T) {
	vm := boot(t, program(func(_ context.Context, p *linux.Process) int {
		err := func() error {
			dir, err := p.Open("/tmp/kinds")
			if err != nil {
				return err
			}
			entries, err := dir.ReadDir(-1)
			if err != nil {
				return err
			}
			if err := p.Remove("/tmp/kinds/removed"); err != nil {
				return err
			}
			for _, e := range entries {
				info, err := e.Info()
				if e.Name() == "removed" {
					if !errors.Is(err, fs.ErrNotExist) {
						return fmt.Errorf("Info of a removed entry: %w", err)
					}
					continue
				}
				if err != nil {
					return err
				}
				if _, err := fmt.Fprintf(p.Stdout(), "%s %v %v\n", e.Name(), e.Type(), info.Mode().Type()); err != nil {
					return err
				}
			}
			return dir.Close()
		}()
		if err != nil {
			return failed(t, p, err)
		}
		return 0
	}))
	got := output(t, vm, "mkdir /tmp/kinds && cd /tmp/kinds && mkfifo fifo && mknod block b 7 0 && mknod char c 1 3 && touch removed && hosted | sort")
	want := "block D--------- D---------\nchar Dc--------- Dc---------\nfifo p--------- p---------\n"
	if got != want {
		t.Errorf("the kinds of files:\n got %q\nwant %q", got, want)
	}
}

// A Process whose program has returned is gone: whatever is asked of it
// fails with ErrProcessGone.
func TestProcessIsGoneWhenItsProgramReturns(t *testing.T) {
	kept := make(chan *linux.Process, 1)
	vm := boot(t, program(func(_ context.Context, p *linux.Process) int {
		kept <- p
		return 0
	}))
	if res, err := vm.Exec(context.Background(), "hosted"); err != nil || res.ExitCode != 0 {
		t.Fatalf("the host program: %+v, %v", res, err)
	}
	p := received(t, kept)
	for name, err := range map[string]error{
		"Dir":   errorOf(p.Dir()),
		"Umask": errorOf(p.Umask(0o022)),
		"Pipe": func() error {
			_, _, err := p.Pipe()
			return err
		}(),
		"Stat":  errorOf(p.Stat("/")),
		"Start": errorOf(p.Start(linux.Spawn{Args: []string{"/bin/true"}})),
		"Dial":  errorOf(p.Dial("tcp", "127.0.0.1:1")),
	} {
		if !errors.Is(err, linux.ErrProcessGone) {
			t.Errorf("%s of a gone process: %v, want ErrProcessGone", name, err)
		}
	}
}

// received is the next value of ch, which a minute at most is waited
// for: what does not come is a failure, not a wait for the test's
// timeout.
func received[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(time.Minute):
		t.Fatal("nothing came in a minute")
		var none T
		return none
	}
}
