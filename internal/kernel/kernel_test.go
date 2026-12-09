package kernel_test

import (
	"bytes"
	"context"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goccy/go-linux/internal/kernel"
)

// console collects guest console output from the kernel's goroutines.
type console struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *console) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *console) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func boot(t *testing.T, input string, timeout time.Duration) (kernel.Result, string) {
	t.Helper()
	out := &console{}
	k, err := kernel.New(kernel.Config{MemoryBytes: 128 << 20, Console: out})
	if err != nil {
		t.Fatal(err)
	}
	k.Input([]byte(input))
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	res, err := k.Run(ctx)
	if err != nil {
		t.Fatalf("run: %v\nconsole:\n%s", err, out.String())
	}
	return res, out.String()
}

func TestBootRunsShellCommandsAndPowersOff(t *testing.T) {
	res, out := boot(t, "echo sum=$((6*7)); uname -m; poweroff -f\n", time.Minute)
	if res.Kind != kernel.ExitHalt || res.Code != 0 {
		t.Fatalf("result = %+v, want a power off (ExitHalt, code 0)\nconsole:\n%s", res, out)
	}
	for _, want := range []string{"sum=42", "aarch64"} {
		if !strings.Contains(out, want) {
			t.Errorf("console output lacks %q\nconsole:\n%s", want, out)
		}
	}
}

func TestForkExecAndPipesWork(t *testing.T) {
	res, out := boot(t, "seq 1 1000 | sort -rn | head -n 1 | sed 's/^/top=/'; poweroff -f\n", time.Minute)
	if res.Kind != kernel.ExitHalt {
		t.Fatalf("result = %+v, want ExitHalt\nconsole:\n%s", res, out)
	}
	if !strings.Contains(out, "top=1000") {
		t.Errorf("console output lacks %q\nconsole:\n%s", "top=1000", out)
	}
}

func TestContextCancellationStopsABusyGuest(t *testing.T) {
	start := time.Now()
	res, out := boot(t, "while :; do :; done\n", 2*time.Second)
	if res.Kind != kernel.ExitStopped {
		t.Fatalf("result = %+v, want ExitStopped\nconsole:\n%s", res, out)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("stop took %s after a 2s deadline", elapsed)
	}
}

func TestKernelPanicIsReported(t *testing.T) {
	out := &console{}
	k, err := kernel.New(kernel.Config{
		MemoryBytes: 128 << 20,
		Console:     out,
		Cmdline:     "console=hvc0 rdinit=/does-not-exist root=/dev/none panic=-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := k.Run(ctx)
	if err != nil {
		t.Fatalf("run: %v\nconsole:\n%s", err, out.String())
	}
	if res.Kind != kernel.ExitPanic {
		t.Fatalf("result = %+v, want ExitPanic\nconsole:\n%s", res, out.String())
	}
	if res.Message == "" {
		t.Errorf("panic result has no message\nconsole:\n%s", out.String())
	}
}

func TestMemoryBelowTheKernelImageIsRefused(t *testing.T) {
	if _, err := kernel.New(kernel.Config{MemoryBytes: 1 << 20}); err == nil {
		t.Fatal("New with 1 MiB of memory succeeded, want an error")
	}
}

func TestKernelRunsInTheConfiguredMemory(t *testing.T) {
	res, out := boot(t, "awk '/^MemTotal:/ { print \"memtotal_kb=\" $2 }' /proc/meminfo; poweroff -f\n", time.Minute)
	if res.Kind != kernel.ExitHalt {
		t.Fatalf("result = %+v, want ExitHalt\nconsole:\n%s", res, out)
	}
	const marker = "memtotal_kb="
	at := strings.LastIndex(out, marker)
	if at < 0 {
		t.Fatalf("console output lacks %q\nconsole:\n%s", marker, out)
	}
	var kb int
	for _, c := range out[at+len(marker):] {
		if c < '0' || c > '9' {
			break
		}
		kb = kb*10 + int(c-'0')
	}
	// boot gives the guest 128 MiB; the kernel image and its early
	// reservations come out of it.
	if kb < 96<<10 || kb > 128<<10 {
		t.Errorf("guest MemTotal = %d kB, want between %d and %d", kb, 96<<10, 128<<10)
	}
}

func TestCloseStopsARunningKernelAndItsTasks(t *testing.T) {
	before := runtime.NumGoroutine()
	out := &console{}
	k, err := kernel.New(kernel.Config{MemoryBytes: 128 << 20, Console: out})
	if err != nil {
		t.Fatal(err)
	}
	k.Input([]byte("echo ready; while :; do :; done\n"))
	type outcome struct {
		res kernel.Result
		err error
	}
	ran := make(chan outcome, 1)
	go func() {
		res, err := k.Run(context.Background())
		ran <- outcome{res, err}
	}()
	deadline := time.Now().Add(time.Minute)
	for !strings.Contains(out.String(), "ready\r\n") {
		if time.Now().After(deadline) {
			t.Fatalf("the guest did not reach its busy loop\nconsole:\n%s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := k.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	got := <-ran
	if got.err != nil || got.res.Kind != kernel.ExitStopped {
		t.Fatalf("run ended with %+v, %v; want ExitStopped", got.res, got.err)
	}
	// Close has waited for every task goroutine; only the goroutine of
	// Run above may still be on its way out.
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Errorf("%d goroutines before the kernel, %d after Close", before, after)
	}
	if err := k.Close(); err != nil {
		t.Errorf("second close: %v", err)
	}
	if _, err := k.Run(context.Background()); err == nil {
		t.Error("second Run succeeded, want an error")
	}
}

func TestCloseBeforeRun(t *testing.T) {
	k, err := kernel.New(kernel.Config{MemoryBytes: 128 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if err := k.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	res, err := k.Run(context.Background())
	if err != nil || res.Kind != kernel.ExitStopped {
		t.Fatalf("run after close = %+v, %v; want ExitStopped", res, err)
	}
}

func TestCloseWhileRunStarts(t *testing.T) {
	// Close may come while Run is starting the kernel's first task:
	// it waits for what runs, and Run returns. The two are let go at
	// the same moment, many times, for the race detector to see them
	// meet.
	for range 200 {
		k, err := kernel.New(kernel.Config{MemoryBytes: 128 << 20})
		if err != nil {
			t.Fatal(err)
		}
		gate := make(chan struct{})
		// The goroutine's result comes back to the test: it reports
		// nothing itself, which it could do after the test's end.
		ran := make(chan error, 1)
		go func() {
			<-gate
			_, err := k.Run(context.Background())
			ran <- err
		}()
		closed := make(chan error, 1)
		go func() {
			<-gate
			closed <- k.Close()
		}()
		close(gate)
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-ran:
			if err != nil {
				t.Errorf("run: %v", err)
			}
		case <-time.After(time.Minute):
			t.Fatal("Run did not return after Close")
		}
		// A Close that came before the first task waits for it now.
		if err := k.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
