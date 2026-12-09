package linux_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	stdnet "net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
)

func boot(t *testing.T, config linux.Config) *linux.Machine {
	t.Helper()
	if config.Limits.MemoryBytes == 0 {
		config.Limits.MemoryBytes = 128 << 20
	}
	vm, err := linux.New(config)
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

// closeNow closes c, failing the test if Close fails.
func closeNow(t testing.TB, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
}

// closeAtEnd closes c when the test ends, failing the test if Close
// fails.
func closeAtEnd(t testing.TB, c io.Closer) {
	t.Helper()
	t.Cleanup(func() { closeNow(t, c) })
}

// serveUntilEnd serves HTTP on l until the test ends, which closes the
// server: its serving then ends with http.ErrServerClosed.
func serveUntilEnd(t testing.TB, server *http.Server, l stdnet.Listener) {
	t.Helper()
	served := make(chan error, 1)
	go func() { served <- server.Serve(l) }()
	t.Cleanup(func() {
		closeNow(t, server)
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve: %v", err)
		}
	})
}

// writef writes to a writer of a test's program, failing the test if
// the write fails.
func writef(t testing.TB, w io.Writer, format string, args ...any) {
	t.Helper()
	if _, err := fmt.Fprintf(w, format, args...); err != nil {
		t.Errorf("write: %v", err)
	}
}

// failed is a host program's end after err: err on its standard error,
// and exit code 1.
func failed(t testing.TB, p *linux.Process, err error) int {
	t.Helper()
	writef(t, p.Stderr(), "%v\n", err)
	return 1
}

func TestExecReturnsOutputAndExitCode(t *testing.T) {
	vm := boot(t, linux.Config{})
	ctx := context.Background()

	res, err := vm.Exec(ctx, "uname", "-sm")
	if err != nil {
		t.Fatal(err)
	}
	if want := (linux.Result{Stdout: "Linux aarch64\n"}); res != want {
		t.Errorf("uname -sm = %+v, want %+v", res, want)
	}

	res, err = vm.Exec(ctx, "sh", "-c", "echo oops >&2; exit 7")
	if err != nil {
		t.Fatal(err)
	}
	if want := (linux.Result{Stderr: "oops\n", ExitCode: 7}); res != want {
		t.Errorf("failing program = %+v, want %+v", res, want)
	}

	res, err = vm.Exec(ctx, "sh", "-c", "kill -KILL $$")
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != -1 || res.Signal != linux.SIGKILL {
		t.Errorf("killed program = %+v, want exit code -1 and signal 9", res)
	}

	// As with os/exec, a program that cannot be started is an error.
	if res, err := vm.Exec(ctx, "no-such-program"); err == nil {
		t.Errorf("Exec of a program that does not exist succeeded: %+v", res)
	}
}

// The base system turns the guest's address space layout randomization
// off unless the Config asks for it.
func TestAddressRandomization(t *testing.T) {
	for _, c := range []struct {
		randomize bool
		want      string
	}{
		{false, "0\n"},
		{true, "2\n"},
	} {
		vm := boot(t, linux.Config{System: linux.SystemConfig{RandomizeAddresses: c.randomize}})
		res, err := vm.Exec(context.Background(), "cat", "/proc/sys/kernel/randomize_va_space")
		if err != nil {
			t.Fatal(err)
		}
		if res.Stdout != c.want {
			t.Errorf("RandomizeAddresses %v: randomize_va_space %q, want %q", c.randomize, res.Stdout, c.want)
		}
	}
}

func TestProcessPolicyAndCommandOverrides(t *testing.T) {
	vm := boot(t, linux.Config{Process: linux.ProcessConfig{
		Env:     []string{"COLOR=red", "SHAPE=round"},
		WorkDir: "/tmp",
	}})
	ctx := context.Background()

	res, err := vm.Exec(ctx, "sh", "-c", "echo $COLOR $SHAPE $PWD ${HOST_SECRET:-unset}")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "red round /tmp unset\n" {
		t.Errorf("policy environment: %q", res.Stdout)
	}

	var out bytes.Buffer
	cmd := vm.Command("sh", "-c", "echo $COLOR $SHAPE $PWD; cat")
	cmd.Env = []string{"COLOR=blue"}
	cmd.Dir = "/"
	cmd.Stdin = strings.NewReader("from stdin\n")
	cmd.Stdout = &out
	if err := cmd.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if out.String() != "blue round /\nfrom stdin\n" {
		t.Errorf("command overrides: %q", out.String())
	}

	err = vm.Command("false").Run(ctx)
	var exit *linux.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("Run of false = %v, want an ExitError with code 1", err)
	}
}

func TestHostEnvironmentIsNotPassedOn(t *testing.T) {
	t.Setenv("GO_LINUX_HOST_SECRET", "leaked")
	vm := boot(t, linux.Config{})
	res, err := vm.Exec(context.Background(), "env")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Stdout, "GO_LINUX_HOST_SECRET") {
		t.Errorf("the guest's environment has a host variable:\n%s", res.Stdout)
	}
}

func TestTimeoutHangsTheProgramUp(t *testing.T) {
	// The limit bounds every Exec of the machine: the others here take
	// a fraction of it, also on a slow runner.
	vm := boot(t, linux.Config{Limits: linux.Limits{ExecTimeout: 3 * time.Second}})
	ctx := context.Background()
	// Bring the guest up first so the limit times the program alone.
	if _, err := vm.Exec(ctx, "true"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := vm.Exec(ctx, "sh", "-c", "while :; do :; done")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("busy program under a 3s timeout: %v, want a deadline error", err)
	}
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Errorf("the timeout took %s to take effect", elapsed)
	}
	// The machine goes on, and the hung-up program is gone.
	res, err := vm.Exec(ctx, "sh", "-c", "sleep 0.2; ps | grep -c '[w]hile :'")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "0\n" {
		t.Errorf("the program still runs after its timeout: ps count %q", res.Stdout)
	}
}

func TestOutputLimit(t *testing.T) {
	vm := boot(t, linux.Config{Limits: linux.Limits{MaxExecOutputBytes: 1000}})
	ctx := context.Background()

	res, err := vm.Exec(ctx, "sh", "-c", "head -c 600 /dev/zero | tr '\\0' a; head -c 300 /dev/zero | tr '\\0' b >&2")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stdout) != 600 || len(res.Stderr) != 300 {
		t.Errorf("within the limit: %d and %d bytes, want 600 and 300", len(res.Stdout), len(res.Stderr))
	}

	res, err = vm.Exec(ctx, "sh", "-c", "yes")
	if !errors.Is(err, linux.ErrOutputLimit) {
		t.Fatalf("endless output: %v, want ErrOutputLimit", err)
	}
	if got := len(res.Stdout) + len(res.Stderr); got != 1000 {
		t.Errorf("collected %d bytes past the limit of 1000", got)
	}
}

func TestStoppedMachineRefusesPrograms(t *testing.T) {
	vm := boot(t, linux.Config{})
	ctx := context.Background()
	if _, err := vm.Exec(ctx, "true"); err != nil {
		t.Fatal(err)
	}
	if err := vm.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.Exec(ctx, "true"); !errors.Is(err, linux.ErrStopped) {
		t.Errorf("Exec after Close: %v, want ErrStopped", err)
	}
}

func TestGuestPowerOffEndsRunningPrograms(t *testing.T) {
	vm := boot(t, linux.Config{Process: linux.ProcessConfig{User: "root"}})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := vm.Exec(ctx, "sh", "-c", "sleep 0.1; poweroff -f"); !errors.Is(err, linux.ErrStopped) {
		t.Errorf("Exec of a program that powers the guest off: %v, want ErrStopped", err)
	}
	if _, err := vm.Exec(ctx, "true"); !errors.Is(err, linux.ErrStopped) {
		t.Errorf("Exec after the guest powered off: %v, want ErrStopped", err)
	}
}

func TestImageBootsWithItsDefaultUser(t *testing.T) {
	const path = "testdata/alpine.erofs"
	image, err := linux.OpenImageFile(path)
	if errors.Is(err, os.ErrNotExist) {
		t.Skipf("%s is absent: run `make testdata`", path)
	}
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, image)
	vm := boot(t, linux.Config{Image: image})
	ctx := context.Background()

	res, err := vm.Exec(ctx, "sh", "-c", "id -un; . /etc/os-release; echo $ID")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "user\nalpine\n" {
		t.Errorf("default user and distribution: %q", res.Stdout)
	}

	// Changes go to the overlay in the machine's memory, not the image.
	root := vm.Command("sh", "-c", "echo changed > /etc/go-linux-test && cat /etc/go-linux-test")
	root.User = "root"
	var out bytes.Buffer
	root.Stdout = &out
	if err := root.Run(ctx); err != nil || out.String() != "changed\n" {
		t.Errorf("write to the root file system: %q, %v", out.String(), err)
	}
}

// Cmd's Output, CombinedOutput and pipes work as os/exec's do.
func TestCmdOutputsAndPipesAsOsExec(t *testing.T) {
	vm := boot(t, linux.Config{})
	ctx := context.Background()

	out, err := vm.Command("sh", "-c", "echo out; echo err >&2").Output(ctx)
	if err != nil || string(out) != "out\n" {
		t.Errorf("Output: %q, %v", out, err)
	}
	_, err = vm.Command("sh", "-c", "echo why >&2; exit 3").Output(ctx)
	var exit *linux.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 || string(exit.Stderr) != "why\n" || err.Error() != "exit status 3" {
		t.Errorf("Output of a failing program: %v (%#v)", err, exit)
	}
	both, err := vm.Command("sh", "-c", "echo one; echo two >&2").CombinedOutput(ctx)
	if err != nil || !strings.Contains(string(both), "one\n") || !strings.Contains(string(both), "two\n") {
		t.Errorf("CombinedOutput: %q, %v", both, err)
	}
	cmd := vm.Command("tr", "a-z", "A-Z")
	if cmd.String() != "tr a-z A-Z" {
		t.Errorf("String: %q", cmd.String())
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(in, "through pipes\n"); err != nil {
		t.Fatal(err)
	}
	closeNow(t, in)
	got, err := io.ReadAll(stdout)
	if err != nil {
		t.Errorf("the output pipe: %v", err)
	}
	if err := cmd.Wait(); err != nil || string(got) != "THROUGH PIPES\n" {
		t.Errorf("pipes: %q, %v", got, err)
	}
	if _, err := vm.Command("true").StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	set := vm.Command("true")
	set.Stdout = io.Discard
	if _, err := set.StdoutPipe(); err == nil {
		t.Error("StdoutPipe with Stdout set succeeded")
	}
}
