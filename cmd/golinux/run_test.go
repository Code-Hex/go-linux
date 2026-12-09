package main

import (
	"bufio"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// The program has this process's standard input, output and error,
// the environment, directory and user the flags give it, and run ends
// with its exit code.
func TestRunGivesTheProgramItsInputAndOutput(t *testing.T) {
	useTestCache(t)
	image := testImage(t)
	code, stdout, stderr := call(t, "typed\n", func() int {
		return run([]string{"-i", "-e", "ADDED=by the flag", "-w", "/tmp", "-u", "root", image,
			`read line; echo "got $line as $(id -un) in $(pwd) with $ADDED"; echo to stderr >&2; exit 3`})
	})
	if code != 3 || stdout != "got typed as root in /tmp with by the flag\n" || stderr != "to stderr\n" {
		t.Errorf("run: exit code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// The program is the image's entrypoint with the image's arguments or
// those given, or the entrypoint the flag names; run ends as it does,
// with 128 and the signal for one a signal ended. Network rules that
// are well formed are taken.
func TestRunEndsAsTheProgramDoes(t *testing.T) {
	useTestCache(t)
	image := testImage(t)
	for _, c := range []struct {
		args   []string
		code   int
		stdout string
	}{
		{[]string{image}, 0, "default arguments\n"},
		{[]string{"--entrypoint", "echo", image, "a", "b"}, 0, "a b\n"},
		{[]string{"--allow", "example.com:443", "--allow", "*", image, "exit 7"}, 7, ""},
		{[]string{image, "kill -TERM $$"}, 128 + 15, ""},
	} {
		if code, stdout, stderr := call(t, "", func() int { return run(c.args) }); code != c.code || stdout != c.stdout || stderr != "" {
			t.Errorf("run %q: exit code %d, stdout %q, stderr %q", c.args, code, stdout, stderr)
		}
	}
}

// -v mounts a directory of the host, read-only with :ro; -m gives the
// machine its memory.
func TestRunMountsHostDirectories(t *testing.T) {
	useTestCache(t)
	image := testImage(t)
	shared, written := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(shared, "note"), []byte("from the host\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := call(t, "", func() int {
		return run([]string{"-u", "root", "-m", "128", "-v", shared + ":/mnt/shared:ro", "-v", written + ":/mnt/written", image,
			`cat /mnt/shared/note; touch /mnt/shared/new 2>/dev/null || echo read-only; echo written > /mnt/written/out
busybox awk '/^MemTotal:/ { print ($2 > 128 * 1024) ? "more than 128 MiB" : "128 MiB or less" }' /proc/meminfo`})
	})
	if code != 0 || stdout != "from the host\nread-only\n128 MiB or less\n" || stderr != "" {
		t.Errorf("run: exit code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if content, err := os.ReadFile(filepath.Join(written, "out")); err != nil || string(content) != "written\n" {
		t.Errorf("the file the program wrote to the host: %q, %v", content, err)
	}
}

// -t runs the program on a terminal of the machine, which has one
// stream for output and errors, and this side's TERM; without a
// terminal on this side, it is of the default size.
func TestRunOnATerminal(t *testing.T) {
	useTestCache(t)
	image := testImage(t)
	t.Setenv("TERM", "vt100")
	code, stdout, stderr := call(t, "", func() int {
		return run([]string{"-t", image, `[ -t 0 ] && [ -t 1 ] && [ -t 2 ] && echo "a terminal of $(stty size) for $TERM"; echo to stderr >&2`})
	})
	if code != 0 || stdout != "a terminal of 24 80 for vt100\r\nto stderr\r\n" || stderr != "" {
		t.Errorf("run -t: exit code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// running is a run of the command in the background, with its standard
// output read as it comes.
type running struct {
	t      *testing.T
	stdout *bufio.Reader
	stderr string
	// code is run's exit code once ended is closed.
	code  int
	ended chan struct{}
}

// startRun calls run with args in the background, with an empty
// standard input. Its standard output is a pipe, read as it comes; its
// standard error a file.
func startRun(t *testing.T, args ...string) *running {
	t.Helper()
	stdin, err := os.Create(filepath.Join(t.TempDir(), "stdin"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stdin.Close(); err != nil {
			t.Error(err)
		}
	})
	return startRunWithInput(t, stdin, args...)
}

// startRunWithInput is startRun with stdin as the standard input.
func startRunWithInput(t *testing.T, stdin *os.File, args ...string) *running {
	t.Helper()
	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// An output that does not come, or does not end, is a failure, not a
	// wait for the test's timeout: what the tests read comes within
	// seconds.
	if err := r.SetReadDeadline(time.Now().Add(testDeadline)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, file := range []*os.File{stderr, r} {
			if err := file.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	restore := swapStandardFiles(standardFiles{stdin, w, stderr})
	ran := &running{t: t, stdout: bufio.NewReader(r), stderr: stderr.Name(), ended: make(chan struct{})}
	go func() {
		defer close(ran.ended)
		ran.code = run(args)
		restore()
		// The output has ended with the program: the pipe's reader
		// reads to its end.
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	}()
	// A test that failed before the program's end interrupts run: the
	// program waits for what the test did not do.
	t.Cleanup(func() { interruptUntil(t, ran.ended) })
	return ran
}

// interruptUntil interrupts this process, as a user would the command
// a test runs, until ended is closed, two minutes at most.
//
// The test takes the interrupts too: one that comes when the command
// no longer does (it has returned, or it is past its first) would end
// the test's process.
func interruptUntil(t *testing.T, ended <-chan struct{}) {
	t.Helper()
	select {
	case <-ended:
		return
	default:
	}
	taken := make(chan os.Signal, 1)
	signal.Notify(taken, os.Interrupt)
	defer signal.Stop(taken)
	deadline := time.After(testDeadline)
	for {
		if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-ended:
			return
		case <-deadline:
			t.Error("the command did not end when it was interrupted")
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// line reads a line of the standard output.
func (r *running) line() string {
	r.t.Helper()
	line, err := r.stdout.ReadString('\n')
	if err != nil {
		r.t.Fatalf("the output ended before a line: %q, %v; stderr %q", line, err, readFile(r.t, r.stderr))
	}
	return line
}

// end waits for run to return, and returns its exit code and the
// output that came after what was read.
func (r *running) end() (code int, stdout, stderr string) {
	r.t.Helper()
	rest, err := io.ReadAll(r.stdout)
	if err != nil {
		r.t.Fatal(err)
	}
	select {
	case <-r.ended:
	case <-time.After(testDeadline):
		r.t.Fatal("run did not return after its output ended")
	}
	return r.code, string(rest), readFile(r.t, r.stderr)
}

// testDeadline is how long a test waits for what a command it runs
// does, at most.
const testDeadline = 2 * time.Minute

// freePort is a TCP port of the loopback that is free.
//
// A port of 20000 to 29999 is no listener's of port 0: those are given
// from 32768 up on Linux and 49152 up on macOS. One that is free now
// stays free, unless something asks for it by its number: this
// package's tests take 20000 to 24999, and oci's, which run beside
// these, 25000 to 29999.
func freePort(t *testing.T) string {
	t.Helper()
	for port := 20000 + rand.IntN(5000); ; port = 20000 + (port-20000+1)%5000 {
		l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			continue
		}
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		return strconv.Itoa(port)
	}
}

// -p publishes a port of the machine on a port of this computer, which
// run tells on its standard error.
func TestRunPublishesPorts(t *testing.T) {
	useTestCache(t)
	// A port of the host that is free, which run is given to publish at.
	port := freePort(t)
	address := net.JoinHostPort("127.0.0.1", port)
	ran := startRun(t, "-p", port+":9000", testImage(t),
		// The server tells when it listens (port 9000 is 2328 in /proc).
		`nc -l -p 9000 -e sh -c 'read line; echo "heard: $line"' &
i=0; until busybox grep -q ':2328 00000000:0000 0A' /proc/net/tcp; do i=$((i+1)); [ $i -lt 1200 ] || exit 3; sleep 0.1; done
echo listening; wait`)
	if line := ran.line(); line != "listening\n" {
		t.Fatalf("the program's first line: %q", line)
	}
	// The output is the subject here: what run tells of the port.
	if told := readFile(t, ran.stderr); told != "golinux: tcp "+address+" -> 127.0.0.1:9000\n" {
		t.Fatalf("what run told of the port: %q", told)
	}
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := io.WriteString(conn, "through the port\n"); err != nil {
		t.Fatal(err)
	}
	// An answer that does not end is a failure, not a wait for the
	// test's timeout.
	if err := conn.SetReadDeadline(time.Now().Add(testDeadline)); err != nil {
		t.Fatal(err)
	}
	if answer, err := io.ReadAll(conn); err != nil || string(answer) != "heard: through the port\n" {
		t.Errorf("the program's server: %q, %v", answer, err)
	}
	if code, stdout, _ := ran.end(); code != 0 || stdout != "" {
		t.Errorf("run: exit code %d, stdout %q", code, stdout)
	}
}

// An interrupt stops the program as docker stop does: it is sent the
// stop signal, and run ends as the program does then.
func TestRunStopsTheProgramWhenInterrupted(t *testing.T) {
	useTestCache(t)
	ran := startRun(t, testImage(t), `trap 'echo stopping; exit 9' TERM; echo ready; while :; do sleep 1; done`)
	if line := ran.line(); line != "ready\n" {
		t.Fatalf("the program's first line: %q", line)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := ran.end(); code != 9 || stdout != "stopping\n" || stderr != "" {
		t.Errorf("run after an interrupt: exit code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// What run cannot do it says, and ends with 125 (2 for a command line
// without an image).
func TestRunRefusesWhatItCannotDo(t *testing.T) {
	useTestCache(t)
	image := testImage(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := taken.Close(); err != nil {
			t.Error(err)
		}
	})
	dir, registry := t.TempDir(), serveRegistry(t, nil, nil)
	file := filepath.Join(dir, "a-file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		args []string
		code int
	}{
		"no image":                      {[]string{"-t"}, 2},
		"an --allow that is no rule":    {[]string{"--allow", ":443", image}, 125},
		"a -v that is not HOSTDIR:PATH": {[]string{"-v", "relative", image}, 125},
		"a -v of a file":                {[]string{"-v", file + ":/data", image}, 125},
		"a -v of one path twice":        {[]string{"-v", dir + ":/data", "-v", dir + ":/data", image}, 125},
		"a -p that is not a port":       {[]string{"-p", "80", image}, 125},
		"a -p of a port that is taken":  {[]string{"-p", taken.Addr().String() + ":80", image}, 125},
		"an image that is not there":    {[]string{registry + "/nothing:latest"}, 125},
	} {
		if code, stdout, stderr := call(t, "", func() int { return run(c.args) }); code != c.code || stdout != "" || stderr == "" {
			t.Errorf("%s: exit code %d, stdout %q, stderr %q", name, code, stdout, stderr)
		}
	}
}
