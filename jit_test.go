package linux_test

import (
	"context"
	"runtime"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/internal/jit"
)

// guestWorkloads are programs whose output depends only on themselves:
// a machine with the guest CPU's JIT must print exactly what one
// without it prints.
var guestWorkloads = []struct{ name, script string }{
	{"shell arithmetic", `i=0; s=0; while [ $i -lt 20000 ]; do s=$(( (s * 31 + i) % 1000003 )); i=$((i+1)); done; echo $s`},
	{"sort", `seq 1 30000 | awk '{ print ($1 * 7919) % 100003 }' | sort -n | md5sum`},
	{"sha256", `dd if=/dev/zero bs=64k count=64 2>/dev/null | tr '\0' 'a' | sha256sum`},
	{"awk", `awk 'BEGIN { s = 0; for (i = 0; i < 100000; i++) { s = (s + i * i) % 2147483647; if (i % 10 == 0) x = x i % 10 } print s, length(x) }'`},
	{"gzip", `seq 1 50000 | gzip -c | gzip -dc | md5sum; seq 1 50000 | gzip -c | wc -c`},
	{"text", `seq 1 20000 | sed 's/1/one/g' | grep -c one; seq 1 5000 | tr '0-9' 'a-j' | sort -r | head -3 | od -c | md5sum`},
	{"files", `mkdir -p /tmp/d && i=0; while [ $i -lt 200 ]; do echo $i > /tmp/d/f$i; i=$((i+1)); done; cat /tmp/d/* | sort -n | tail -1; ls /tmp/d | wc -l; rm -r /tmp/d`},
}

// nativeCode skips a test of the JIT on a platform it has no code
// generator for, and fails it where it has one (arm64 on Linux and
// macOS) and does not run: there a JIT that broke is no skip.
func nativeCode(t testing.TB) {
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

// TestGuestJITMatchesInterpreter runs the workloads on a machine without
// the JIT and on one with it, and compares what they print.
func TestGuestJITMatchesInterpreter(t *testing.T) {
	nativeCode(t)
	run := func(withJIT bool) []linux.Result {
		vm, err := linux.New(linux.Config{CPU: linux.CPUConfig{JIT: withJIT}})
		if err != nil {
			t.Fatal(err)
		}
		defer closeNow(t, vm)
		var out []linux.Result
		for _, w := range guestWorkloads {
			start := time.Now()
			res, err := vm.Exec(context.Background(), "sh", "-c", w.script)
			if err != nil {
				t.Fatalf("%s: %v", w.name, err)
			}
			t.Logf("%s (JIT %v): %v", w.name, withJIT, time.Since(start))
			out = append(out, res)
		}
		return out
	}
	want := run(false)
	got := run(true)
	for i, w := range guestWorkloads {
		if want[i] != got[i] {
			t.Errorf("%s: without the JIT %+v, with it %+v", w.name, want[i], got[i])
			continue
		}
		if want[i].ExitCode != 0 || want[i].Stdout == "" {
			t.Errorf("%s: %+v", w.name, want[i])
		}
	}
}
