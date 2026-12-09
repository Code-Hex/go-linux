package kernel_test

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-linux/internal/kernel"
	"github.com/goccy/go-linux/internal/session"
	"github.com/goccy/go-linux/internal/vsock"
)

// start boots a kernel in the background and returns it once Run was
// called; the kernel is closed when the test ends.
func start(t *testing.T, cfg kernel.Config) *kernel.Kernel {
	t.Helper()
	if cfg.MemoryBytes == 0 {
		cfg.MemoryBytes = 128 << 20
	}
	out := &console{}
	cfg.Console = out
	k, err := kernel.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	runUntilCleanup(t, k, out)
	return k
}

// runUntilCleanup runs k in the background and closes it when the test
// ends.
func runUntilCleanup(t *testing.T, k *kernel.Kernel, out *console) {
	t.Helper()
	ran := make(chan error, 1)
	go func() {
		_, err := k.Run(context.Background())
		ran <- err
	}()
	t.Cleanup(func() {
		if err := k.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
		if err := <-ran; err != nil {
			t.Errorf("run: %v\nconsole:\n%s", err, out.String())
		}
		if t.Failed() {
			t.Logf("console:\n%s", out.String())
		}
	})
}

// run starts cmd in the guest, retrying while the guest's session
// service is not listening yet, and returns its output and exit status.
func run(t *testing.T, k *kernel.Kernel, cmd session.Command, stdin string) (stdout, stderr string, status session.ExitStatus) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var conn *vsock.Conn
	for {
		var err error
		conn, err = k.DialVsock(ctx, session.Port)
		if err == nil {
			break
		}
		if !errors.Is(err, vsock.ErrRefused) {
			t.Fatalf("dial the session service: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the session service did not come up: %v", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	p, err := session.Start(conn, cmd)
	if err != nil {
		t.Fatalf("start %q: %v", cmd.Args, err)
	}
	type text struct {
		s   string
		err error
	}
	read := func(r io.Reader) <-chan text {
		ch := make(chan text, 1)
		go func() {
			b, err := io.ReadAll(r)
			ch <- text{string(b), err}
		}()
		return ch
	}
	outCh, errCh := read(p.Stdout()), read(p.Stderr())
	if stdin != "" {
		if _, err := p.Write([]byte(stdin)); err != nil {
			t.Fatalf("write stdin: %v", err)
		}
	}
	p.CloseStdin()
	status, err = p.Wait()
	if err != nil {
		t.Fatalf("wait for %q: %v", cmd.Args, err)
	}
	o, e := <-outCh, <-errCh
	if o.err != nil || e.err != nil {
		t.Fatalf("read output of %q: %v, %v", cmd.Args, o.err, e.err)
	}
	return o.s, e.s, status
}

func TestProgramsRunOnPipesInTheBaseSystem(t *testing.T) {
	k := start(t, kernel.Config{})

	stdout, stderr, status := run(t, k, session.Command{Args: []string{"sh", "-c", "echo out; echo err >&2; exit 3"}}, "")
	if stdout != "out\n" || stderr != "err\n" || status != (session.ExitStatus{Code: 3}) {
		t.Errorf("stdout %q, stderr %q, status %+v; want %q, %q, exit 3", stdout, stderr, status, "out\n", "err\n")
	}

	stdout, _, status = run(t, k, session.Command{Args: []string{"sha256sum"}}, "hello")
	const sum = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824  -\n"
	if stdout != sum || status.Code != 0 {
		t.Errorf("sha256sum of stdin = %q (status %+v), want %q", stdout, status, sum)
	}

	stdout, _, _ = run(t, k, session.Command{
		Args: []string{"sh", "-c", "echo $GREETING in $PWD"},
		Env:  []string{"GREETING=hi"},
		Dir:  "/tmp",
	}, "")
	if stdout != "hi in /tmp\n" {
		t.Errorf("env and cwd: stdout %q, want %q", stdout, "hi in /tmp\n")
	}

	_, _, status = run(t, k, session.Command{Args: []string{"sh", "-c", "kill -TERM $$"}}, "")
	if !status.Signaled || status.Code != 15 {
		t.Errorf("status of a program killed by SIGTERM = %+v, want signal 15", status)
	}
}

func TestLargeStreamsPassBothWays(t *testing.T) {
	k := start(t, kernel.Config{})
	// More than the connection's flow-control window in each direction.
	input := strings.Repeat("0123456789abcdef", 1<<16) // 1 MiB
	stdout, _, status := run(t, k, session.Command{Args: []string{"cat"}}, input)
	if status.Code != 0 || stdout != input {
		t.Errorf("cat returned %d bytes (status %+v), want the %d bytes sent", len(stdout), status, len(input))
	}
}

func TestDistroImageBootsAndRunsPrograms(t *testing.T) {
	const image = "../../testdata/alpine.erofs"
	f, err := os.Open(image)
	if errors.Is(err, os.ErrNotExist) {
		t.Skipf("%s is absent: run `make testdata`", image)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	k := start(t, kernel.Config{Disks: []kernel.Disk{{Reader: f, Size: st.Size()}}})

	stdout, _, status := run(t, k, session.Command{Args: []string{"sh", "-c", "cat /etc/alpine-release; id -un; touch /root-is-writable 2>&1; mount | grep -c ' / type overlay'"}, User: "root"}, "")
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if status.Code != 0 || len(lines) != 3 || !strings.HasPrefix(lines[0], "3.") || lines[1] != "root" || lines[2] != "1" {
		t.Errorf("stdout %q, status %+v; want an Alpine 3.x release, user root and an overlay root", stdout, status)
	}

	stdout, _, _ = run(t, k, session.Command{Args: []string{"id", "-un"}}, "")
	if stdout != "user\n" {
		t.Errorf("default user = %q, want %q", stdout, "user\n")
	}
}
