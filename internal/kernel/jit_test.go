package kernel_test

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-linux/internal/jit"
	"github.com/goccy/go-linux/internal/kernel"
)

// runShell boots a kernel with the JIT on or off, runs script in its
// shell and powers off; it returns the console output and the JIT's
// counters.
func runShell(t *testing.T, script string, withJIT bool) (string, kernel.JITStats) {
	t.Helper()
	out := &console{}
	k, err := kernel.New(kernel.Config{MemoryBytes: 128 << 20, Console: out, JIT: withJIT})
	if err != nil {
		t.Fatal(err)
	}
	k.Input([]byte(script + "; poweroff -f\n"))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	res, err := k.Run(ctx)
	if err := k.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err != nil {
		t.Fatalf("run: %v\nconsole:\n%s", err, out.String())
	}
	if res.Kind != kernel.ExitHalt {
		t.Fatalf("result = %+v\nconsole:\n%s", res, out.String())
	}
	return out.String(), k.JITStats()
}

func TestJITRunsGuestCode(t *testing.T) {
	nativeCodeOf(t)
	want := 0
	for i := range 3000 {
		want += i * i % 7
	}
	out, st := runShell(t, `i=0; s=0; while [ $i -lt 3000 ]; do s=$((s + i*i % 7)); i=$((i+1)); done; echo sum=$s`, true)
	if !strings.Contains(out, fmt.Sprintf("sum=%d", want)) {
		t.Errorf("console lacks sum=%d\nconsole:\n%s", want, out)
	}
	if !st.Enabled || st.Compiled == 0 {
		t.Errorf("the JIT compiled nothing: %+v", st)
	}
	t.Logf("JIT: %+v", st)
}

// TestJITAcrossSnapshots saves a kernel whose guest CPU has compiled
// code installed and restores it with and without the JIT, and the
// other way round: a restored kernel has a new function table, which
// kwemu learns of (kw_host_reset asks the capabilities again).
func TestJITAcrossSnapshots(t *testing.T) {
	nativeCodeOf(t)
	const work = `i=0; s=0; while [ $i -lt 2000 ]; do s=$((s + i % 13)); i=$((i+1)); done; echo $s`
	want := 0
	for i := range 2000 {
		want += i % 13
	}
	for _, saved := range []bool{true, false} {
		k := start(t, kernel.Config{JIT: saved})
		if got := root(t, k, work); got != fmt.Sprintf("%d\n", want) {
			t.Fatalf("before the snapshot: %q", got)
		}
		snap := snapshot(t, k)
		for _, restored := range []bool{true, false} {
			r := restore(t, kernel.Config{JIT: restored}, snap)
			if got := root(t, r, work); got != fmt.Sprintf("%d\n", want) {
				t.Errorf("saved with JIT %v, restored with JIT %v: %q", saved, restored, got)
			}
			// JITStats is read after Close. The test's cleanup closes r
			// again, which a kernel allows.
			if err := r.Close(); err != nil {
				t.Errorf("close: %v", err)
			}
			if st := r.JITStats(); restored != (st.Compiled > 0) {
				t.Errorf("saved with JIT %v, restored with JIT %v: %+v", saved, restored, st)
			}
		}
	}
}

func TestJITOffByDefault(t *testing.T) {
	_, st := runShell(t, `echo hello`, false)
	if st.Enabled || st.Compiled != 0 {
		t.Errorf("JIT stats without Config.JIT: %+v", st)
	}
}

// nativeCodeOf skips a test of the JIT on a platform it has no code
// generator for, and fails it where it has one (arm64 on Linux and
// macOS) and does not run: there a JIT that broke is no skip.
func nativeCodeOf(t testing.TB) {
	t.Helper()
	err := jit.Available()
	if err == nil {
		return
	}
	if runtime.GOARCH != "arm64" || (runtime.GOOS != "linux" && runtime.GOOS != "darwin") {
		t.Skipf("no native code on %s/%s: %v", runtime.GOOS, runtime.GOARCH, err)
	}
	t.Fatalf("the JIT does not run on %s/%s, which it is built for: %v", runtime.GOOS, runtime.GOARCH, err)
}
