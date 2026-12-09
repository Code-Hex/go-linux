package linux_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
)

// program is a Config with one host program at /usr/bin/hosted.
func program(run func(ctx context.Context, p *linux.Process) int) linux.Config {
	return linux.Config{Programs: []linux.Program{{Path: "/usr/bin/hosted", Run: run}}}
}

func TestHostProgramRunsAsAGuestProcess(t *testing.T) {
	vm := boot(t, program(func(_ context.Context, p *linux.Process) int {
		dir, err := p.Dir()
		if err != nil {
			return failed(t, p, err)
		}
		var color string
		for _, kv := range p.Env() {
			if v, ok := strings.CutPrefix(kv, "COLOR="); ok {
				color = v
			}
		}
		writef(t, p.Stdout(), "args=%q dir=%s color=%s\n", p.Args(), dir, color)
		input, err := io.ReadAll(p.Stdin())
		if err != nil {
			return failed(t, p, err)
		}
		writef(t, p.Stderr(), "input=%q\n", input)
		return 7
	}))
	ctx := context.Background()

	// The program's name is what the shell called it by; the pipe and
	// the redirection are the guest's.
	res, err := vm.Exec(ctx, "sh", "-c", "cd /tmp && echo from a pipe | COLOR=red hosted one 'two words' 2>err; echo code=$?; cat err")
	if err != nil {
		t.Fatal(err)
	}
	want := "args=[\"hosted\" \"one\" \"two words\"] dir=/tmp color=red\ncode=7\ninput=\"from a pipe\\n\"\n"
	if res.Stdout != want || res.ExitCode != 0 {
		t.Errorf("host program run by a shell:\n got %+v\nwant stdout %q", res, want)
	}

	// Exec runs it like any program of the guest.
	cmd := vm.Command("/usr/bin/hosted")
	cmd.Stdin = strings.NewReader("typed")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	var exit *linux.ExitError
	if err := cmd.Run(ctx); !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatalf("exit of the host program: %v", err)
	}
	if !strings.HasPrefix(stdout.String(), `args=["/usr/bin/hosted"] `) || stderr.String() != "input=\"typed\"\n" {
		t.Errorf("host program run by Exec: stdout %q, stderr %q", stdout.String(), stderr.String())
	}
}

func TestHostProgramWorksOnTheGuestsFiles(t *testing.T) {
	steps := func(p *linux.Process) error {
		// Relative paths start at the process's working directory.
		if err := p.Mkdir("work", 0o755); err != nil {
			return err
		}
		f, err := p.OpenFile("work/data", linux.O_RDWR|linux.O_CREATE|linux.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		if _, err := f.Write([]byte("0123456789")); err != nil {
			return err
		}
		if _, err := f.WriteAt([]byte("AB"), 4); err != nil {
			return err
		}
		if _, err := f.Seek(-3, io.SeekEnd); err != nil {
			return err
		}
		tail, err := io.ReadAll(f)
		if err != nil {
			return err
		}
		part := make([]byte, 4)
		if _, err := f.ReadAt(part, 2); err != nil {
			return err
		}
		if err := f.Truncate(8); err != nil {
			return err
		}
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		if string(tail) != "789" || string(part) != "23AB" || info.Size() != 8 || !info.Mode().IsRegular() {
			return fmt.Errorf("tail %q, part %q, info %v %v", tail, part, info.Size(), info.Mode())
		}
		if _, err := p.OpenFile("work/data", linux.O_WRONLY|linux.O_CREATE|linux.O_EXCL, 0o644); !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("exclusive create of a file that exists: %w", err)
		}

		if err := p.Symlink("data", "work/link"); err != nil {
			return err
		}
		if err := p.Link("work/data", "work/twin"); err != nil {
			return err
		}
		if err := p.Rename("work/twin", "/tmp/work/moved"); err != nil {
			return err
		}
		target, err := p.Readlink("work/link")
		if err != nil {
			return err
		}
		through, err := p.Stat("work/link")
		if err != nil {
			return err
		}
		link, err := p.Lstat("work/link")
		if err != nil {
			return err
		}
		if target != "data" || !through.Mode().IsRegular() || link.Mode().Type() != fs.ModeSymlink || through.Sys().(*linux.FileStat).Nlink != 2 {
			return fmt.Errorf("link to %q, through it %v, itself %v", target, through.Mode(), link.Mode())
		}
		when := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
		if err := p.Chtimes("work/data", time.Time{}, when); err != nil {
			return err
		}
		if info, err := p.Stat("work/data"); err != nil || !info.ModTime().Equal(when) {
			return fmt.Errorf("modification time %v, %w", info, err)
		}

		dir, err := p.Open("/tmp/work")
		if err != nil {
			return err
		}
		entries, err := dir.ReadDir(-1)
		if err != nil {
			return err
		}
		var names []string
		for _, e := range entries {
			info, err := e.Info()
			if err != nil {
				return err
			}
			names = append(names, fmt.Sprintf("%s:%v:%d", e.Name(), e.Type(), info.Size()))
		}
		slices.Sort(names)
		if got := strings.Join(names, " "); got != "data:----------:8 link:L---------:4 moved:----------:8" {
			return fmt.Errorf("directory entries: %s", got)
		}
		if _, err := dir.ReadDir(1); !errors.Is(err, io.EOF) {
			return fmt.Errorf("ReadDir past the end: %w", err)
		}
		if err := dir.Close(); err != nil {
			return err
		}

		if err := p.Remove("work"); !errors.Is(err, linux.ENOTEMPTY) {
			return fmt.Errorf("remove of a directory with entries: %w", err)
		}
		if err := p.Unlink("work"); !errors.Is(err, linux.EISDIR) {
			return fmt.Errorf("unlink of a directory: %w", err)
		}
		if err := p.Rmdir("work/data"); !errors.Is(err, linux.ENOTDIR) {
			return fmt.Errorf("rmdir of a file: %w", err)
		}
		if _, err := p.OpenFile("work/link", linux.O_RDONLY|linux.O_NOFOLLOW, 0); !errors.Is(err, linux.ELOOP) {
			return fmt.Errorf("open of a symbolic link that is not to be followed: %w", err)
		}
		for _, name := range []string{"work/data", "work/link", "work/moved", "work"} {
			if err := p.Remove(name); err != nil {
				return err
			}
		}
		if _, err := p.Stat("work"); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("stat of the removed directory: %w", err)
		}
		return nil
	}
	vm := boot(t, program(func(_ context.Context, p *linux.Process) int {
		if err := steps(p); err != nil {
			return failed(t, p, err)
		}
		return 0
	}))
	if got := sh(t, vm, "cd /tmp && hosted && ls -A /tmp"); got != "" {
		t.Errorf("left in /tmp: %q", got)
	}
}

func TestHostProgramReadsALargeDirectoryAndFile(t *testing.T) {
	vm := boot(t, program(func(_ context.Context, p *linux.Process) int {
		dir, err := p.Open("/tmp/many")
		if err != nil {
			return failed(t, p, err)
		}
		count := 0
		for {
			entries, err := dir.ReadDir(100)
			count += len(entries)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return failed(t, p, err)
			}
		}
		f, err := p.Open("/tmp/big")
		if err != nil {
			return failed(t, p, err)
		}
		size, err := io.Copy(io.Discard, f)
		if err != nil {
			return failed(t, p, err)
		}
		out, err := p.OpenFile("/tmp/copy", linux.O_WRONLY|linux.O_CREATE, 0o644)
		if err != nil {
			return failed(t, p, err)
		}
		if _, err := out.Write(bytes.Repeat([]byte("abcdefg"), 1<<19)); err != nil {
			return failed(t, p, err)
		}
		writef(t, p.Stdout(), "%d entries, %d bytes\n", count, size)
		return 0
	}))
	// Names long enough that the entries need several requests, and a
	// file and a write of more than one request each.
	got := sh(t, vm, `mkdir /tmp/many && cd /tmp/many && for i in $(seq 3000); do : > "a-rather-long-name-of-a-file-number-$i"; done
		dd if=/dev/zero of=/tmp/big bs=1M count=3 2>/dev/null; hosted; wc -c < /tmp/copy; tail -c 7 /tmp/copy`)
	if got != "3000 entries, 3145728 bytes\n3670016\nabcdefg" {
		t.Errorf("large directory and file: %q", got)
	}
}

func TestHostProgramHasThePermissionsOfItsProcess(t *testing.T) {
	const path = "testdata/alpine.erofs"
	image, err := linux.OpenImageFile(path)
	if errors.Is(err, os.ErrNotExist) {
		t.Skipf("%s is absent: run `make testdata`", path)
	}
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, image)
	config := program(func(_ context.Context, p *linux.Process) int {
		_, err := p.OpenFile("/etc/owned-by-root", linux.O_WRONLY|linux.O_CREATE, 0o644)
		_, secret := p.Open("/etc/shadow")
		writef(t, p.Stdout(), "uid:%d create:%v read:%v\n", p.Uid(), errors.Is(err, fs.ErrPermission), errors.Is(secret, fs.ErrPermission))
		return 0
	})
	config.Image = image
	vm := boot(t, config)
	// The image's default user is not root.
	if got := sh(t, vm, "id -u; hosted"); got != "1000\nuid:1000 create:true read:true\n" {
		t.Errorf("as the default user: %q", got)
	}
	if got := output(t, vm, "hosted && ls /etc/owned-by-root"); got != "uid:0 create:false read:false\n/etc/owned-by-root\n" {
		t.Errorf("as root: %q", got)
	}
}

func TestKilledHostProgramIsCancelled(t *testing.T) {
	started := make(chan struct{})
	ended := make(chan error, 1)
	vm := boot(t, program(func(ctx context.Context, p *linux.Process) int {
		close(started)
		<-ctx.Done()
		_, err := p.Stdout().Write([]byte("late"))
		ended <- err
		return 0
	}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := vm.Exec(ctx, "hosted")
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Exec of the cancelled program: %v", err)
	}
	select {
	case err := <-ended:
		if !errors.Is(err, linux.ErrProcessGone) {
			t.Errorf("write of a program whose process is gone: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the host program was not cancelled")
	}
}

func TestClosedMachineCancelsItsHostPrograms(t *testing.T) {
	started := make(chan struct{})
	ended := make(chan struct{})
	vm, err := linux.New(program(func(ctx context.Context, _ *linux.Process) int {
		close(started)
		<-ctx.Done()
		close(ended)
		return 0
	}))
	if err != nil {
		t.Fatal(err)
	}
	execed := make(chan error, 1)
	go func() {
		_, err := vm.Exec(context.Background(), "hosted")
		execed <- err
	}()
	<-started
	if err := vm.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("the host program outlived its machine")
	}
	if err := <-execed; !errors.Is(err, linux.ErrStopped) {
		t.Errorf("the Exec of the program: %v, want ErrStopped", err)
	}
}

func TestMaxHostPrograms(t *testing.T) {
	release := make(chan struct{})
	var running sync.WaitGroup
	running.Add(2)
	config := program(func(context.Context, *linux.Process) int {
		running.Done()
		<-release
		return 0
	})
	config.Limits.MaxHostPrograms = 2
	vm := boot(t, config)
	ctx := context.Background()
	results := make(chan linux.Result, 2)
	for range 2 {
		go func() {
			res, err := vm.Exec(ctx, "hosted")
			if err != nil {
				t.Error(err)
			}
			results <- res
		}()
	}
	running.Wait()
	res, err := vm.Exec(ctx, "hosted")
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 126 || !strings.Contains(res.Stderr, "MaxHostPrograms") {
		t.Errorf("a host program over the limit: %+v", res)
	}
	close(release)
	for range 2 {
		if res := <-results; res.ExitCode != 0 {
			t.Errorf("a host program within the limit: %+v", res)
		}
	}
	// The ended ones made room.
	running.Add(1)
	if res, err := vm.Exec(ctx, "hosted"); err != nil || res.ExitCode != 0 {
		t.Errorf("a host program after the others ended: %+v, %v", res, err)
	}
}

func TestFileThatIsNoHostProgram(t *testing.T) {
	vm := boot(t, program(func(context.Context, *linux.Process) int { return 0 }))
	ctx := context.Background()
	for _, script := range []string{
		// A file of the guest's own that starts like a program's, small
		// and large.
		`printf '\177go-linux-program\n/usr/bin/other\n' > /tmp/own; chmod +x /tmp/own; /tmp/own`,
		`{ printf '\177go-linux-program\n'; dd if=/dev/zero bs=1k count=64 2>/dev/null; } > /tmp/large; chmod +x /tmp/large; /tmp/large`,
	} {
		res, err := vm.Exec(ctx, "sh", "-c", script)
		if err != nil {
			t.Fatal(err)
		}
		if res.ExitCode != 126 || !strings.Contains(res.Stderr, "not a program of this machine's host") {
			t.Errorf("%s: %+v", script, res)
		}
	}
	// A copy of a program's file is the program.
	if got := sh(t, vm, "cp /usr/bin/hosted /tmp/copy && /tmp/copy && echo ran"); got != "ran\n" {
		t.Errorf("copy of the program's file: %q", got)
	}
}

func TestProgramFileReplacesWhatIsAtItsPath(t *testing.T) {
	// /bin/hostname is a symbolic link to the base system's BusyBox:
	// the program takes the link's place, not BusyBox's.
	vm := boot(t, linux.Config{Programs: []linux.Program{
		{Path: "/bin/hostname", Run: func(_ context.Context, p *linux.Process) int {
			writef(t, p.Stdout(), "from the host\n")
			return 0
		}},
		{Path: "/opt/tools/bin/deep", Run: func(context.Context, *linux.Process) int { return 3 }},
	}})
	if got := sh(t, vm, "hostname; busybox true && echo busybox works; /opt/tools/bin/deep; echo $?"); got != "from the host\nbusybox works\n3\n" {
		t.Errorf("programs at an existing path and a new directory: %q", got)
	}
}

func TestRestoredMachineHasThePolicysPrograms(t *testing.T) {
	say := func(text string) func(context.Context, *linux.Process) int {
		return func(_ context.Context, p *linux.Process) int {
			writef(t, p.Stdout(), "%s", text)
			return 0
		}
	}
	started := make(chan struct{})
	vm := boot(t, linux.Config{Programs: []linux.Program{
		{Path: "/usr/bin/kept", Run: say("old kept\n")},
		{Path: "/usr/bin/dropped", Run: say("old dropped\n")},
		{Path: "/usr/bin/replaced", Run: say("old replaced\n")},
		{Path: "/usr/bin/waits", Run: func(ctx context.Context, _ *linux.Process) int {
			close(started)
			<-ctx.Done()
			return 0
		}},
	}})
	// The guest puts a file of its own where one program was, and one
	// host program runs while the snapshot is taken.
	sh(t, vm, "echo '#!/bin/sh\necho the guest own' > /usr/bin/replaced; (waits; echo waits=$? > /tmp/waits) > /dev/null 2>&1 &")
	<-started
	snap := snapshot(t, vm)

	restored := restore(t, snap, linux.Config{
		Limits: linux.Limits{MemoryBytes: 128 << 20},
		Programs: []linux.Program{
			{Path: "/usr/bin/kept", Run: say("new kept\n")},
			{Path: "/usr/bin/added", Run: say("new added\n")},
		},
	})
	got := sh(t, restored, `kept; added; replaced; dropped 2>/dev/null; echo dropped=$?
		while [ ! -e /tmp/waits ]; do sleep 0.1; done; cat /tmp/waits`)
	if want := "new kept\nnew added\nthe guest own\ndropped=127\nwaits=126\n"; got != want {
		t.Errorf("programs of the restored machine:\n got %q\nwant %q", got, want)
	}
	// The saved machine goes on with its own.
	if got := sh(t, vm, "kept; dropped"); got != "old kept\nold dropped\n" {
		t.Errorf("programs of the saved machine: %q", got)
	}

	// A machine restored without programs runs none of the saved ones.
	bare := restore(t, snap, linux.Config{Limits: linux.Limits{MemoryBytes: 128 << 20}})
	if got := sh(t, bare, "kept 2>/dev/null; echo $?; ls /usr/bin/kept /usr/bin/replaced 2>/dev/null; true"); got != "127\n/usr/bin/replaced\n" {
		t.Errorf("a machine restored without programs: %q", got)
	}
	// Nor has it the guest's end of host programs, or the kernel's rule
	// for their files.
	if got := sh(t, bare, "ls /usr/lib/go-linux/hostprog /proc/sys/fs/binfmt_misc/go-linux 2>/dev/null; true"); got != "" {
		t.Errorf("left in a machine restored without programs: %q", got)
	}
}

func TestHostProgramRunsWhereverItsProcessHasItsRoot(t *testing.T) {
	// A process confined to a directory tree (chroot) runs a program's
	// file there, and the program sees that tree.
	vm := boot(t, program(func(_ context.Context, p *linux.Process) int {
		dir, err := p.Dir()
		_, statErr := p.Stat("/only-here")
		_, outside := p.Stat("/usr/bin/hosted")
		writef(t, p.Stdout(), "dir=%s %v inside:%v outside:%v\n", dir, err, statErr == nil, outside == nil)
		return 0
	}))
	script := "mkdir /tmp/root && cp /usr/bin/hosted /tmp/root/hosted && touch /tmp/root/only-here && chroot /tmp/root /hosted"
	if got := output(t, vm, script); got != "dir=/ <nil> inside:true outside:false\n" {
		t.Errorf("a host program in a chroot: %q", got)
	}
}

func TestProgramPolicyIsValidatedBeforeBoot(t *testing.T) {
	run := func(context.Context, *linux.Process) int { return 0 }
	for name, programs := range map[string][]linux.Program{
		"a relative path": {{Path: "bin/tool", Run: run}},
		"the root":        {{Path: "/", Run: run}},
		"no Run":          {{Path: "/bin/tool"}},
		"a path twice":    {{Path: "/bin/tool", Run: run}, {Path: "/bin/../bin/tool", Run: run}},
	} {
		if vm, err := linux.New(linux.Config{Programs: programs}); err == nil {
			closeNow(t, vm)
			t.Errorf("New accepted %s", name)
		}
	}
}
