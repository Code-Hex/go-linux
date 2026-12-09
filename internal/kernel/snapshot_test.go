package kernel_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-linux/internal/kernel"
	"github.com/goccy/go-linux/internal/session"
)

// restore resumes snap in a new kernel that runs until the test ends.
func restore(t *testing.T, cfg kernel.Config, snap *kernel.Snapshot) *kernel.Kernel {
	t.Helper()
	out := &console{}
	cfg.Console = out
	k, err := kernel.Restore(cfg, snap)
	if err != nil {
		t.Fatal(err)
	}
	runUntilCleanup(t, k, out)
	return k
}

func snapshot(t *testing.T, k *kernel.Kernel) *kernel.Snapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	snap, err := k.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func root(t *testing.T, k *kernel.Kernel, script string) string {
	t.Helper()
	stdout, stderr, status := run(t, k, session.Command{Args: []string{"sh", "-c", script}, User: "root"}, "")
	if status.Code != 0 || status.Signaled {
		t.Fatalf("%q: status %+v, stderr %q", script, status, stderr)
	}
	return stdout
}

func TestSnapshotResumesFilesAndProcessesInANewKernel(t *testing.T) {
	k := start(t, kernel.Config{})
	// A file in the machine's memory, and a process that lives on: it
	// counts in a file of its own, so its progress shows after the
	// restore.
	root(t, k, `echo saved > /tmp/state
		setsid sh -c 'n=0; while :; do n=$((n+1)); echo $n > /tmp/next; mv /tmp/next /tmp/count; sleep 0.01; done' >/dev/null 2>&1 &
		while [ ! -s /tmp/count ]; do sleep 0.01; done`)
	snap := snapshot(t, k)

	// The saved kernel runs on, and what it does after the snapshot is
	// not in it.
	root(t, k, "echo later > /tmp/state")

	var size uint64
	for _, run := range snap.Pages {
		size += uint64(len(run.Data))
	}
	if size == 0 || size > snap.MemoryBytes/2 {
		t.Errorf("the snapshot holds %d of the machine's %d bytes: free memory was not left out", size, snap.MemoryBytes)
	}

	// Two kernels resume the same snapshot and go separate ways.
	a, b := restore(t, kernel.Config{}, snap), restore(t, kernel.Config{}, snap)
	if got := root(t, a, "cat /tmp/state"); got != "saved\n" {
		t.Errorf("the restored kernel's file holds %q, want %q", got, "saved\n")
	}
	root(t, a, "echo a > /tmp/state")
	if got := root(t, b, "cat /tmp/state"); got != "saved\n" {
		t.Errorf("the second restored kernel's file holds %q, want %q", got, "saved\n")
	}
	for _, restored := range []*kernel.Kernel{a, b} {
		got := root(t, restored, "a=$(cat /tmp/count); sleep 0.3; b=$(cat /tmp/count); [ $b -gt $a ] && echo counting")
		if got != "counting\n" {
			t.Errorf("the process running at the snapshot does not run on after the restore: %q", got)
		}
	}
	if got := root(t, k, "cat /tmp/state"); got != "later\n" {
		t.Errorf("the saved kernel's file holds %q after restores, want %q", got, "later\n")
	}
}

func TestRestoredKernelKeepsTimeAndDiffersInRandomness(t *testing.T) {
	k := start(t, kernel.Config{})
	root(t, k, "true")
	snap := snapshot(t, k)
	time.Sleep(1500 * time.Millisecond)

	a, b := restore(t, kernel.Config{}, snap), restore(t, kernel.Config{}, snap)
	// The wall clock is the host's, not the snapshot's.
	now := time.Now().Unix()
	var guest int64
	for _, c := range strings.TrimSpace(root(t, a, "date +%s")) {
		guest = guest*10 + int64(c-'0')
	}
	if diff := guest - now; diff < -2 || diff > 2 {
		t.Errorf("the restored guest's wall clock is %d s off the host's", diff)
	}
	// Two restores of one snapshot must not share their random numbers.
	const draw = "head -c 16 /dev/urandom | sha256sum"
	if x, y := root(t, a, draw), root(t, b, draw); x == y {
		t.Errorf("two restores of one snapshot drew the same random bytes: %s", x)
	}
}

func TestSnapshotOfAStoppedTaskIsGivenUp(t *testing.T) {
	k := start(t, kernel.Config{})
	root(t, k, "setsid sh -c 'echo $$ > /tmp/stopped; kill -STOP $$' >/dev/null 2>&1 & sleep 0.2")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := k.Snapshot(ctx); !errors.Is(err, kernel.ErrNotParked) {
		t.Fatalf("snapshot with a stopped task: %v, want ErrNotParked", err)
	}
	// The kernel runs on, and a snapshot works once the task is gone.
	root(t, k, "kill -KILL $(cat /tmp/stopped); sleep 0.1")
	snapshot(t, k)
}

func TestRestoreRefusesWhatIsNotItsKernelsMemory(t *testing.T) {
	k := start(t, kernel.Config{})
	root(t, k, "true")
	snap := snapshot(t, k)

	otherBuild := *snap
	otherBuild.Kernel = "0000"
	outside := *snap
	outside.Pages = append(append([]kernel.PageRun(nil), snap.Pages...), kernel.PageRun{Offset: snap.MemoryBytes, Data: make([]byte, 4096)})
	unordered := *snap
	unordered.Pages = []kernel.PageRun{snap.Pages[1], snap.Pages[0]}
	partial := *snap
	partial.Pages = []kernel.PageRun{{Offset: 0, Data: make([]byte, 100)}}
	for name, bad := range map[string]*kernel.Snapshot{
		"another kernel build": &otherBuild, "a run outside the memory": &outside,
		"runs out of order": &unordered, "a partial page": &partial,
	} {
		if _, err := kernel.Restore(kernel.Config{}, bad); err == nil {
			t.Errorf("Restore accepted a snapshot with %s", name)
		}
	}
	if _, err := kernel.Restore(kernel.Config{MemoryBytes: snap.MemoryBytes * 2}, snap); err == nil {
		t.Error("Restore accepted another memory size than the snapshot's")
	}
}
