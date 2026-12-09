package linux_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/net"
)

func snapshot(t *testing.T, vm *linux.Machine) *linux.Snapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	snap, err := vm.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func restore(t *testing.T, snap *linux.Snapshot, config linux.Config) *linux.Machine {
	t.Helper()
	vm, err := linux.Restore(snap, config)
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

// output runs a shell script as root and returns what it printed.
func output(t *testing.T, vm *linux.Machine, script string) string {
	t.Helper()
	cmd := vm.Command("sh", "-c", script)
	cmd.User = "root"
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(context.Background()); err != nil {
		t.Fatalf("%q: %v\n%s", script, err, stderr.String())
	}
	return out.String()
}

func TestSnapshotTakenRightAfterNewWaitsForTheGuest(t *testing.T) {
	vm := boot(t, linux.Config{})
	snap := snapshot(t, vm)
	if got := output(t, restore(t, snap, linux.Config{}), "echo up"); got != "up\n" {
		t.Errorf("restored machine: %q", got)
	}
}

func TestRestoredMachinesStartFromTheSnapshotAndDiverge(t *testing.T) {
	vm := boot(t, linux.Config{})
	output(t, vm, "echo template > /tmp/state")
	snap := snapshot(t, vm)
	output(t, vm, "echo original > /tmp/state")

	// The snapshot goes through its file form on the way.
	var file bytes.Buffer
	n, err := snap.WriteTo(&file)
	if err != nil || n != int64(file.Len()) {
		t.Fatalf("WriteTo = %d, %v; wrote %d bytes", n, err, file.Len())
	}
	if machine := int(snap.MemoryBytes()); file.Len() > machine/2 {
		t.Errorf("the snapshot file has %d bytes for a machine of %d: unused memory was not left out", file.Len(), machine)
	}
	read, err := linux.ReadSnapshot(bytes.NewReader(file.Bytes()))
	if err != nil {
		t.Fatal(err)
	}

	a := restore(t, read, linux.Config{Process: linux.ProcessConfig{Env: []string{"WHO=a"}}})
	b := restore(t, read, linux.Config{})
	if got := output(t, a, "cat /tmp/state; echo $WHO > /tmp/state"); got != "template\n" {
		t.Errorf("first restored machine starts with %q, want %q", got, "template\n")
	}
	if got := output(t, b, "cat /tmp/state"); got != "template\n" {
		t.Errorf("second restored machine starts with %q, want %q", got, "template\n")
	}
	if got := output(t, a, "cat /tmp/state"); got != "a\n" {
		t.Errorf("first restored machine holds %q after its own change, want %q", got, "a\n")
	}
	if got := output(t, vm, "cat /tmp/state"); got != "original\n" {
		t.Errorf("the saved machine holds %q, want %q", got, "original\n")
	}

	// A restored machine can be saved in turn.
	if got := output(t, restore(t, snapshot(t, a), linux.Config{}), "cat /tmp/state"); got != "a\n" {
		t.Errorf("machine restored from a restored machine's snapshot holds %q, want %q", got, "a\n")
	}
}

func TestSnapshotKeepsBackgroundProgramsAndEndsCommands(t *testing.T) {
	vm := boot(t, linux.Config{})
	output(t, vm, `setsid sh -c 'n=0; while :; do n=$((n+1)); echo $n > /tmp/next; mv /tmp/next /tmp/tick; sleep 0.01; done' >/dev/null 2>&1 &
		while [ ! -s /tmp/tick ]; do sleep 0.01; done`)
	// A program a Cmd runs when the snapshot is taken.
	held := vm.Command("sh", "-c", "echo $$ > /tmp/held; exec sleep 600")
	if err := held.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	output(t, vm, "while [ ! -s /tmp/held ]; do sleep 0.01; done")
	snap := snapshot(t, vm)

	restored := restore(t, snap, linux.Config{})
	if got := output(t, restored, "a=$(cat /tmp/tick); sleep 0.3; [ $(cat /tmp/tick) -gt $a ] && echo ticking"); got != "ticking\n" {
		t.Errorf("the background program does not run on in the restored machine: %q", got)
	}
	// Nobody holds the other end of the Cmd's program there: it ends.
	got := output(t, restored, "for i in $(seq 100); do kill -0 $(cat /tmp/held) 2>/dev/null || { echo ended; exit; }; sleep 0.05; done; echo alive")
	if got != "ended\n" {
		t.Errorf("the saved machine's Cmd program in the restored machine: %q, want it ended", got)
	}
	// In the saved machine it runs on, and its Cmd still controls it.
	if got := output(t, vm, "kill -0 $(cat /tmp/held) && echo alive"); got != "alive\n" {
		t.Errorf("the Cmd's program in the saved machine after the snapshot: %q", got)
	}
	if err := held.Signal(linux.SIGTERM); err != nil {
		t.Fatal(err)
	}
	var exit *linux.ExitError
	if err := held.Wait(); !errors.As(err, &exit) || exit.Signal() != linux.SIGTERM {
		t.Errorf("Wait of the signalled program = %v, want signal 15", err)
	}
}

func TestRestoreMountsThePolicysFileSystems(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	for dir, text := range map[string]string{first: "first", second: "second"} {
		if err := os.WriteFile(filepath.Join(dir, "name"), []byte(text+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	firstDir, err := linux.OpenHostDir(first)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, firstDir)
	secondDir, err := linux.OpenHostDir(second)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, secondDir)

	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/work", FS: firstDir}, {Path: "/gone", FS: firstDir}}})
	// A program that sits in the mount and holds a file of it open.
	output(t, vm, `cd /work && setsid sh -c 'exec 3<name; while :; do sleep 0.05; done' >/dev/null 2>&1 &
		sleep 0.1; cat /work/name`)
	snap := snapshot(t, vm)

	// Another directory at the same path, a new mount, and one less.
	restored := restore(t, snap, linux.Config{Mounts: []linux.Mount{
		{Path: "/work", FS: secondDir},
		{Path: "/data", FS: fstest.MapFS{"hello": {Data: []byte("from io/fs\n")}}},
	}})
	if got := output(t, restored, "cat /work/name /data/hello"); got != "second\nfrom io/fs\n" {
		t.Errorf("mounts of the restored machine: %q", got)
	}
	if got := output(t, restored, "echo written > /work/new; ls /gone | wc -l; grep -c ' 9p ' /proc/mounts"); got != "0\n2\n" {
		t.Errorf("the saved machine's mounts in the restored one (files under /gone, 9p mounts): %q, want 0 and 2", got)
	}
	if data, err := os.ReadFile(filepath.Join(second, "new")); err != nil || string(data) != "written\n" {
		t.Errorf("file written in the restored machine's mount: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(first, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the restored machine wrote into the saved machine's directory: %v", err)
	}
	// The saved machine keeps its own mounts.
	if got := output(t, vm, "cat /work/name /gone/name"); got != "first\nfirst\n" {
		t.Errorf("mounts of the saved machine after the snapshot: %q", got)
	}
}

func TestRestoredMachineFollowsItsOwnNetworkPolicy(t *testing.T) {
	port := serveHTTP(t, "hello from the host\n")
	site := []*net.AllowPolicy{net.Allow("service.test")}
	fetch := fmt.Sprintf("wget -q -T 5 -O - http://service.test:%d/ 2>&1 || echo failed", port)

	vm := bootOnWorld(t, linux.NetworkConfig{Allow: site})
	if got := output(t, vm, fetch); got != "hello from the host\n" {
		t.Fatalf("fetch in the saved machine: %q", got)
	}
	snap := snapshot(t, vm)

	open := func(config linux.NetworkConfig) *linux.Machine {
		restored, err := linux.RestoreOnNetwork(snap, linux.Config{Network: config}, worldLookup, worldDial)
		if err != nil {
			t.Fatal(err)
		}
		closeAtEnd(t, restored)
		return restored
	}
	if got := output(t, open(linux.NetworkConfig{Allow: site}), fetch); got != "hello from the host\n" {
		t.Errorf("fetch in a machine restored with the site allowed: %q", got)
	}
	// The saved machine reached the site; a restored one without the
	// rule does not, by name or by the address the guest was given.
	closed := open(linux.NetworkConfig{})
	if got := output(t, closed, fetch); !strings.HasSuffix(got, "failed\n") {
		t.Errorf("fetch in a machine restored with no network rule: %q, want a failure", got)
	}
	byAddress := fmt.Sprintf("wget -q -T 5 -O - http://%s:%d/ 2>&1 || echo failed", worldNames["service.test"], port)
	if got := output(t, closed, byAddress); !strings.HasSuffix(got, "failed\n") {
		t.Errorf("fetch by address in a machine restored with no network rule: %q, want a failure", got)
	}
}

func TestRestoreRefusesAPolicyThatDoesNotFitTheSnapshot(t *testing.T) {
	vm := boot(t, linux.Config{})
	snap := snapshot(t, vm)

	cases := map[string]linux.Config{
		"another memory size":           {Limits: linux.Limits{MemoryBytes: 512 << 20}},
		"a network the machine had not": {Network: linux.NetworkConfig{Allow: []*net.AllowPolicy{net.AllowAll()}}},
		"an image the machine had not":  {Image: memoryImage(make([]byte, 4096))},
		"an invalid mount":              {Mounts: []linux.Mount{{Path: "relative", FS: fstest.MapFS{}}}},
	}
	for name, config := range cases {
		if restored, err := linux.Restore(snap, config); err == nil {
			closeNow(t, restored)
			t.Errorf("Restore accepted a Config with %s", name)
		}
	}
}

type memoryImage []byte

func (m memoryImage) ReadAt(p []byte, off int64) (int, error) {
	return bytes.NewReader(m).ReadAt(p, off)
}
func (m memoryImage) Size() int64 { return int64(len(m)) }

func TestReadSnapshotRefusesBrokenFiles(t *testing.T) {
	vm := boot(t, linux.Config{})
	var file bytes.Buffer
	if _, err := snapshot(t, vm).WriteTo(&file); err != nil {
		t.Fatal(err)
	}
	good := file.Bytes()
	flipped := bytes.Replace(good, []byte(`"memoryBytes":134217728`), []byte(`"memoryBytes":999999999`), 1)
	if bytes.Equal(flipped, good) {
		t.Fatal("the snapshot header does not carry the memory size as expected")
	}
	huge := bytes.Replace(good, []byte(`"memoryBytes":134217728`), []byte(`"memoryBytes":1099511627776`), 1)
	for name, data := range map[string][]byte{
		"an empty file":             nil,
		"another file":              []byte("#!/bin/sh\necho not a snapshot\n"),
		"a truncated file":          good[:len(good)/2],
		"a changed memory size":     flipped,
		"a claimed terabyte of RAM": huge[:len(huge)/2],
	} {
		if _, err := linux.ReadSnapshot(bytes.NewReader(data)); err == nil {
			t.Errorf("ReadSnapshot accepted %s", name)
		}
	}
	if _, err := linux.ReadSnapshot(io.LimitReader(bytes.NewReader(good), int64(len(good)))); err != nil {
		t.Errorf("ReadSnapshot of the unchanged file: %v", err)
	}
}

func TestSnapshotOfAnImageMachineNeedsTheSameImage(t *testing.T) {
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
	output(t, vm, "echo installed > /usr/share/marker")
	snap := snapshot(t, vm)

	restored := restore(t, snap, linux.Config{Image: image})
	res, err := restored.Exec(context.Background(), "sh", "-c", "cat /usr/share/marker; id -un; . /etc/os-release; echo $ID")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "installed\nuser\nalpine\n" {
		t.Errorf("restored image machine: %+v", res)
	}
	if other, err := linux.Restore(snap, linux.Config{}); err == nil {
		closeNow(t, other)
		t.Error("Restore accepted the base system for a snapshot of an image machine")
	}
}

func TestSnapshotOfAStoppedMachine(t *testing.T) {
	vm := boot(t, linux.Config{})
	if _, err := vm.Exec(context.Background(), "true"); err != nil {
		t.Fatal(err)
	}
	if err := vm.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.Snapshot(context.Background()); !errors.Is(err, linux.ErrStopped) {
		t.Errorf("Snapshot after Close: %v, want ErrStopped", err)
	}
}

func TestSnapshotBlockedByAStoppedProgram(t *testing.T) {
	vm := boot(t, linux.Config{})
	output(t, vm, "setsid sh -c 'echo $$ > /tmp/stopped; kill -STOP $$' >/dev/null 2>&1 & sleep 0.2")
	if _, err := vm.Snapshot(context.Background()); !errors.Is(err, linux.ErrSnapshotBlocked) {
		t.Fatalf("Snapshot with a stopped program: %v, want ErrSnapshotBlocked", err)
	}
	output(t, vm, "kill -CONT $(cat /tmp/stopped); sleep 0.1")
	snapshot(t, vm)
}

func TestSnapshotsOfABusyMachine(t *testing.T) {
	dir := t.TempDir()
	host, err := linux.OpenHostDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, host)
	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/work", FS: host}}})
	// Programs in every state a snapshot meets: one computes, one
	// pipes, one writes a mounted host directory, one sleeps.
	output(t, vm, `for job in 'while :; do :; done' \
			'while :; do seq 1 2000 | sort -rn | tail -n 1 > /tmp/piping && mv /tmp/piping /tmp/piped; done' \
			'n=0; while :; do n=$((n+1)); echo $n > /work/next && mv /work/next /work/count; done' \
			'while :; do sleep 0.01; done'; do
			setsid sh -c "$job" >/dev/null 2>&1 &
		done
		while [ ! -s /work/count ] || [ ! -s /tmp/piped ]; do sleep 0.01; done`)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// While snapshots are taken from several goroutines, programs run.
	stop := make(chan struct{})
	ran := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				ran <- nil
				return
			default:
			}
			res, err := vm.Exec(ctx, "sh", "-c", "seq 1 500 | wc -l")
			if err == nil && res.Stdout != "500\n" {
				err = fmt.Errorf("program beside the snapshots printed %q", res.Stdout)
			}
			if err != nil {
				ran <- err
				return
			}
		}
	}()
	const takers, each = 3, 5
	var blocked atomic.Int64
	snaps := make(chan *linux.Snapshot, takers*each)
	failed := make(chan error, takers)
	for range takers {
		go func() {
			for range each {
				snap, err := vm.Snapshot(ctx)
				// A machine in the middle of its work may refuse: it
				// then runs on, and is asked again.
				for try := 0; errors.Is(err, linux.ErrSnapshotBlocked) && try < 5; try++ {
					blocked.Add(1)
					snap, err = vm.Snapshot(ctx)
				}
				if err != nil {
					failed <- err
					return
				}
				snaps <- snap
			}
			failed <- nil
		}()
	}
	for range takers {
		if err := <-failed; err != nil {
			t.Fatalf("snapshot of the busy machine: %v", err)
		}
	}
	if n := blocked.Load(); n > 0 {
		t.Logf("%d snapshots were refused once and taken on a later try", n)
	}
	close(stop)
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	close(snaps)

	var last *linux.Snapshot
	for snap := range snaps {
		last = snap
	}
	// The machine went on through all of it, and a snapshot of it
	// resumes with its programs: the pipe job runs on (its files are in
	// the machine's memory).
	// The count is waited for to go on, up to 30 seconds of the guest,
	// as the pipe job's result below is.
	if got := output(t, vm, "a=$(cat /work/count); for i in $(seq 1500); do [ $(cat /work/count) -gt $a ] && { echo running; exit; }; sleep 0.02; done; echo stuck"); got != "running\n" {
		t.Errorf("the saved machine's programs after the snapshots: %q", got)
	}
	restored := restore(t, last, linux.Config{})
	// The job's next result is waited for up to 30 seconds of the guest:
	// a slow runner (the race detector) takes seconds for one.
	if got := output(t, restored, "rm /tmp/piped; for i in $(seq 1500); do [ -s /tmp/piped ] && { cat /tmp/piped; exit; }; sleep 0.02; done; echo stuck"); got != "1\n" {
		t.Errorf("the pipe job in the restored machine: %q, want its result 1", got)
	}
}

func TestAbandonedSnapshotLeavesTheMachineUsable(t *testing.T) {
	vm := boot(t, linux.Config{})
	output(t, vm, "true")
	for range 20 {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := vm.Snapshot(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Snapshot with a cancelled context: %v", err)
		}
	}
	for _, wait := range []time.Duration{50 * time.Microsecond, 500 * time.Microsecond, 2 * time.Millisecond} {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		_, err := vm.Snapshot(ctx)
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Snapshot with a %s deadline: %v", wait, err)
		}
	}
	if got := output(t, restore(t, snapshot(t, vm), linux.Config{}), "echo up"); got != "up\n" {
		t.Errorf("machine restored after abandoned snapshots: %q", got)
	}
}
