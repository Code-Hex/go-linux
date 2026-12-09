package linux_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/net"
)

// hosted runs a host program as root in a machine of its own and
// returns what it wrote to its standard output. A step of the program
// that fails writes to the standard error and ends the test.
func hosted(t *testing.T, run func(p *linux.Process) error) string {
	t.Helper()
	vm := boot(t, program(func(_ context.Context, p *linux.Process) int {
		if err := run(p); err != nil {
			return failed(t, p, err)
		}
		return 0
	}))
	return output(t, vm, "hosted")
}

func TestHostProgramSetsModesAndOwners(t *testing.T) {
	got := hosted(t, func(p *linux.Process) error {
		out := p.Stdout()
		show := func(name string) error {
			info, err := p.Lstat(name)
			if err != nil {
				return err
			}
			stat := info.Sys().(*linux.FileStat)
			_, err = fmt.Fprintf(out, "%s %v %d:%d\n", name, info.Mode(), stat.Uid, stat.Gid)
			return err
		}
		if err := p.Chdir("/tmp"); err != nil {
			return err
		}
		old, err := p.Umask(0o027)
		if err != nil {
			return err
		}
		writef(t, out, "umask %04o\n", old)
		// A new file and a new directory get the mode asked for, less
		// the umask.
		private, err := p.OpenFile("private", linux.O_WRONLY|linux.O_CREATE|linux.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		shared, err := p.OpenFile("shared", linux.O_WRONLY|linux.O_CREATE|linux.O_EXCL, 0o666)
		if err != nil {
			return err
		}
		if err := p.Mkdir("dir", 0o777|fs.ModeSticky); err != nil {
			return err
		}
		for _, name := range []string{"private", "shared", "dir"} {
			if err := show(name); err != nil {
				return err
			}
		}
		// Modes and owners change by path and by open file.
		// (The owner first: the kernel drops the setuid bit of a file
		// whose owner changes.)
		if err := p.Chown("private", 123, 456); err != nil {
			return err
		}
		if err := p.Chmod("private", 0o755|fs.ModeSetuid); err != nil {
			return err
		}
		if err := shared.Chmod(0o604); err != nil {
			return err
		}
		if err := shared.Chown(-1, 7); err != nil {
			return err
		}
		// A link's own owner changes with Lchown, its target's with
		// Chown.
		if err := p.Symlink("dir", "link"); err != nil {
			return err
		}
		if err := p.Lchown("link", 5, 6); err != nil {
			return err
		}
		if err := p.Chown("link", 8, -1); err != nil {
			return err
		}
		for _, name := range []string{"private", "shared", "dir", "link"} {
			if err := show(name); err != nil {
				return err
			}
		}
		if err := p.Chmod("absent", 0o600); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("chmod of an absent file: %w", err)
		}
		return errors.Join(private.Close(), shared.Close())
	})
	want := `umask 0022
private -rw------- 0:0
shared -rw-r----- 0:0
dir dtrwxr-x--- 0:0
private urwxr-xr-x 123:456
shared -rw----r-- 0:7
dir dtrwxr-x--- 8:0
link Lrwxrwxrwx 5:6
`
	if got != want {
		t.Errorf("modes and owners:\n got %s\nwant %s", got, want)
	}
}

func TestHostProgramKnowsWhoItsProcessIs(t *testing.T) {
	config := program(func(_ context.Context, p *linux.Process) int {
		// The guest's kernel names the process by the same number.
		self, err := p.Readlink("/proc/self")
		if err != nil {
			return failed(t, p, err)
		}
		writef(t, p.Stdout(), "pid:%v parent:%d uid:%d gid:%d\n", self == fmt.Sprint(p.Pid()), p.ParentPid(), p.Uid(), p.Gid())
		return 0
	})
	vm := boot(t, config)
	// (Another user than root: TestHostProgramHasThePermissionsOfItsProcess.)
	if got := output(t, vm, `hosted > /tmp/out; echo "parent:$$" | cat - /tmp/out`); !strings.HasPrefix(got, "parent:") {
		t.Fatalf("output: %q", got)
	} else if shell, said, _ := strings.Cut(got, "\n"); said != "pid:true "+shell+" uid:0 gid:0\n" {
		t.Errorf("as root, started by the shell %s: %q", shell, said)
	}
}

func TestHostProgramChangesItsWorkingDirectory(t *testing.T) {
	got := hosted(t, func(p *linux.Process) error {
		if err := p.Mkdir("/tmp/work", 0o755); err != nil {
			return err
		}
		if err := p.Chdir("/tmp/work"); err != nil {
			return err
		}
		dir, err := p.Dir()
		if err != nil {
			return err
		}
		// Relative paths start there, and so do the process's
		// children.
		f, err := p.OpenFile("here", linux.O_WRONLY|linux.O_CREATE, 0o644)
		if err != nil {
			return err
		}
		child, err := p.Start(linux.Spawn{Args: []string{"ls", "/tmp/work"}})
		if err != nil {
			return err
		}
		if err := child.Wait(); err != nil {
			return err
		}
		child, err = p.Start(linux.Spawn{Args: []string{"pwd"}})
		if err != nil {
			return err
		}
		if err := child.Wait(); err != nil {
			return err
		}
		writef(t, p.Stdout(), "dir=%s\n", dir)
		if err := p.Chdir("/tmp/absent"); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("chdir to an absent directory: %w", err)
		}
		return f.Close()
	})
	if got != "here\n/tmp/work\ndir=/tmp/work\n" {
		t.Errorf("working directory: %q", got)
	}
}

func TestHostProgramStartsGuestPrograms(t *testing.T) {
	got := hosted(t, func(p *linux.Process) error {
		out := p.Stdout()
		// A child on two pipes: what the program writes to one is the
		// child's input, and the child's output comes back on the other.
		inRead, inWrite, err := p.Pipe()
		if err != nil {
			return err
		}
		outRead, outWrite, err := p.Pipe()
		if err != nil {
			return err
		}
		child, err := p.Start(linux.Spawn{
			Args:  []string{"sh", "-c", `tr a-z A-Z; echo "$GREETING from $PWD"; echo to stderr >&2; exit 3`},
			Env:   []string{"PATH=/usr/bin:/bin", "GREETING=hello"},
			Dir:   "/tmp",
			Stdin: inRead, Stdout: outWrite, Stderr: out,
		})
		if err != nil {
			return err
		}
		// The child has its ends: the program's own are closed, so that
		// each side sees the other finish.
		if err := errors.Join(inRead.Close(), outWrite.Close()); err != nil {
			return err
		}
		if _, err := io.WriteString(inWrite, "piped in\n"); err != nil {
			return err
		}
		if err := inWrite.Close(); err != nil {
			return err
		}
		said, err := io.ReadAll(outRead)
		if err != nil {
			return err
		}
		var exit *linux.ExitError
		if err := child.Wait(); !errors.As(err, &exit) {
			return fmt.Errorf("wait: %w", err)
		}
		writef(t, out, "%sexit code %d\n", said, exit.ExitCode())
		if err := child.Wait(); !errors.Is(err, linux.ECHILD) {
			return fmt.Errorf("second wait: %w", err)
		}

		// A child that is ended by a signal.
		sleeper, err := p.Start(linux.Spawn{Args: []string{"sleep", "1000"}})
		if err != nil {
			return err
		}
		if _, err := p.Stat(fmt.Sprintf("/proc/%d", sleeper.Pid())); err != nil {
			return err
		}
		if err := sleeper.Signal(linux.SIGTERM); err != nil {
			return err
		}
		if err := sleeper.Wait(); !errors.As(err, &exit) {
			return fmt.Errorf("wait: %w", err)
		}
		writef(t, out, "signal %d\n", exit.Signal())

		// Programs that cannot be started.
		_, err = p.Start(linux.Spawn{Args: []string{"no-such-program"}})
		writef(t, out, "absent: %v\n", errors.Is(err, fs.ErrNotExist))
		_, err = p.Start(linux.Spawn{Args: []string{"/etc/passwd"}})
		writef(t, out, "not executable: %v\n", errors.Is(err, fs.ErrPermission))
		_, err = p.Start(linux.Spawn{})
		writef(t, out, "nothing: %v\n", errors.Is(err, fs.ErrNotExist))
		return nil
	})
	want := "to stderr\nPIPED IN\nhello from /tmp\nexit code 3\nsignal 15\nabsent: true\nnot executable: true\nnothing: true\n"
	if got != want {
		t.Errorf("children:\n got %q\nwant %q", got, want)
	}
}

func TestHostProgramStartsAHostProgram(t *testing.T) {
	// A host program a host program starts is a process like any
	// other: it runs on the host too.
	vm := boot(t, program(func(_ context.Context, p *linux.Process) int {
		if args := p.Args(); len(args) > 1 {
			writef(t, p.Stdout(), "inner %s\n", args[1])
			return 5
		}
		child, err := p.Start(linux.Spawn{Args: []string{"/usr/bin/hosted", "called"}})
		if err != nil {
			return failed(t, p, err)
		}
		var exit *linux.ExitError
		errors.As(child.Wait(), &exit)
		writef(t, p.Stdout(), "outer saw %v\n", exit)
		return 0
	}))
	if got := output(t, vm, "hosted"); got != "inner called\nouter saw exit status 5\n" {
		t.Errorf("a host program started by a host program: %q", got)
	}
}

func TestHostProgramWaitsWithoutHoldingUpItsOtherOperations(t *testing.T) {
	reading := make(chan struct{})
	vm := boot(t, program(func(_ context.Context, p *linux.Process) int {
		input := make(chan string)
		go func() {
			close(reading)
			data, err := io.ReadAll(p.Stdin())
			if err != nil {
				t.Errorf("the input: %v", err)
			}
			input <- string(data)
		}()
		<-reading
		// While the read waits for input that has not come, the
		// process's other operations go on.
		for range 50 {
			if _, err := p.Stat("/"); err != nil {
				return failed(t, p, err)
			}
		}
		writef(t, p.Stdout(), "ready\n")
		writef(t, p.Stdout(), "input=%s\n", <-input)
		return 0
	}))
	stdin, typed := io.Pipe()
	said, stdout := io.Pipe()
	cmd := vm.Command("hosted")
	cmd.Stdin, cmd.Stdout = stdin, stdout
	if err := cmd.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	result := make(chan string)
	go func() {
		line := make([]byte, len("ready\n"))
		if _, err := io.ReadFull(said, line); err != nil {
			t.Error(err)
		}
		// Only now does the read get its input.
		if _, err := io.WriteString(typed, "typed late"); err != nil {
			t.Error(err)
		}
		closeNow(t, typed)
		rest, err := io.ReadAll(said)
		if err != nil {
			t.Error(err)
		}
		result <- string(line) + string(rest)
	}()
	err := cmd.Wait()
	closeNow(t, stdout)
	if got := <-result; err != nil || got != "ready\ninput=typed late\n" {
		t.Errorf("a read that waits beside other operations: %q, %v", got, err)
	}
}

func TestHostProgramDialsThroughTheGuestsNetwork(t *testing.T) {
	allowed := serveHTTP(t, "allowed\n")
	other := serveHTTP(t, "other\n")
	fetch := func(p *linux.Process, host string, port int) string {
		conn, err := p.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), 5*time.Second)
		if err != nil {
			return "refused"
		}
		if _, err := fmt.Fprintf(conn, "GET / HTTP/1.0\r\nHost: %s\r\n\r\n", host); err != nil {
			return errors.Join(err, conn.Close()).Error()
		}
		answer, err := io.ReadAll(conn)
		if err := errors.Join(err, conn.Close()); err != nil {
			return err.Error()
		}
		_, body, _ := strings.Cut(string(answer), "\r\n\r\n")
		return strings.TrimSpace(body)
	}
	config := program(func(_ context.Context, p *linux.Process) int {
		// The machine's rules decide what the program reaches: the
		// connection is the guest's.
		writef(t, p.Stdout(), "by name: %s\n", fetch(p, "service.test", allowed))
		writef(t, p.Stdout(), "another port: %s\n", fetch(p, "service.test", other))
		writef(t, p.Stdout(), "another name: %s\n", fetch(p, "intranet.test", allowed))
		_, err := p.Dial("no-such-network", "x")
		writef(t, p.Stdout(), "unknown network: %v\n", err != nil)
		return 0
	})
	config.Network = linux.NetworkConfig{Allow: []*net.AllowPolicy{net.Allow("service.test").Port(allowed)}}
	config.Limits = linux.Limits{MemoryBytes: 128 << 20}
	vm, err := linux.NewOnNetwork(config, worldLookup, worldDial)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, vm)
	want := "by name: allowed\nanother port: refused\nanother name: refused\nunknown network: true\n"
	if got := sh(t, vm, "hosted"); got != want {
		t.Errorf("dialing through the guest:\n got %q\nwant %q", got, want)
	}

	// A machine without a network reaches nothing.
	alone := boot(t, program(func(_ context.Context, p *linux.Process) int {
		_, err := p.DialTimeout("tcp", "93.184.216.34:80", time.Second)
		writef(t, p.Stdout(), "%v\n", err != nil)
		return 0
	}))
	if got := sh(t, alone, "hosted"); got != "true\n" {
		t.Errorf("dialing without a network: %q", got)
	}
}

func TestHostProgramGetsTheKernelsErrors(t *testing.T) {
	got := hosted(t, func(p *linux.Process) error {
		out := p.Stdout()
		file, err := p.OpenFile("/tmp/file", linux.O_WRONLY|linux.O_CREATE, 0o644)
		if err != nil {
			return err
		}
		_, err = p.Readlink("/tmp/file")
		writef(t, out, "readlink of a file: %v\n", errors.Is(err, linux.EINVAL))
		_, err = file.Read(make([]byte, 8))
		writef(t, out, "read of a file open for writing: %v\n", errors.Is(err, linux.EBADF))
		_, err = file.ReadAt(make([]byte, 8), 0)
		writef(t, out, "read at an offset: %v\n", errors.Is(err, linux.EBADF))
		_, err = file.ReadDir(-1)
		writef(t, out, "entries of a file: %v\n", errors.Is(err, linux.ENOTDIR))
		_, err = p.Stdin().Seek(0, io.SeekStart)
		writef(t, out, "seek in a pipe: %v\n", errors.Is(err, linux.ESPIPE))
		if err := file.Close(); err != nil {
			return err
		}
		// A closed file is refused before the guest is asked, as an
		// os.File is: its descriptor may be another file's by now.
		_, err = file.Write([]byte("late"))
		writef(t, out, "write to a closed file: %v\n", errors.Is(err, fs.ErrClosed))
		_, err = file.Stat()
		writef(t, out, "stat of a closed file: %v\n", errors.Is(err, fs.ErrClosed))
		_, err = p.Stat(strings.Repeat("a/", 3000))
		writef(t, out, "a path too long: %v\n", errors.Is(err, linux.ENAMETOOLONG))
		return nil
	})
	want := "readlink of a file: true\nread of a file open for writing: true\nread at an offset: true\nentries of a file: true\n" +
		"seek in a pipe: true\nwrite to a closed file: true\nstat of a closed file: true\na path too long: true\n"
	if got != want {
		t.Errorf("errors of the guest's kernel:\n got %q\nwant %q", got, want)
	}
}

func TestHostProgramHasManyRequestsWaiting(t *testing.T) {
	got := hosted(t, func(p *linux.Process) error {
		// More reads wait for input at once than the guest's end keeps
		// ready to run side by side; each gets its input in the end.
		const count = 20
		type pipe struct{ r, w *linux.File }
		var pipes []pipe
		answers := make(chan string, count)
		for i := range count {
			r, w, err := p.Pipe()
			if err != nil {
				return err
			}
			pipes = append(pipes, pipe{r, w})
			go func() {
				data, err := io.ReadAll(r)
				answers <- fmt.Sprintf("%d:%s:%v", i, data, err)
			}()
		}
		// While they wait the process still answers.
		if _, err := p.Stat("/"); err != nil {
			return err
		}
		for i := count - 1; i >= 0; i-- {
			if _, err := fmt.Fprintf(pipes[i].w, "for %d", i); err != nil {
				return err
			}
			if err := pipes[i].w.Close(); err != nil {
				return err
			}
		}
		seen := map[string]bool{}
		for range count {
			seen[<-answers] = true
		}
		for i := range count {
			if !seen[fmt.Sprintf("%d:for %d:<nil>", i, i)] {
				return fmt.Errorf("read %d: answers %v", i, seen)
			}
		}
		_, err := io.WriteString(p.Stdout(), "all read\n")
		return err
	})
	if got != "all read\n" {
		t.Errorf("many waiting reads: %q", got)
	}
}
