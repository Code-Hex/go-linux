package oci_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/internal/ocitest"
	"github.com/goccy/go-linux/oci"
)

func TestMachineRunsAnImagesPrograms(t *testing.T) {
	image := load(t, ocitest.Archived(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.TestImage(t)})), options(t))
	vm := boot(t, image, linux.Config{})
	ctx := context.Background()

	// A program runs as the image's user, with the user's groups and
	// home, in the image's working directory, which is made for it,
	// with the image's environment.
	got := sh(t, vm, `echo "$(id -u):$(id -g) $(id -G) $HOME $(pwd) $GREETING $PATH"; stat -c '%U %a' .`)
	if want := "1000:1000 1000 2000 /home/app /work/made hello /bin\napp 755\n"; got != want {
		t.Errorf("a program of the image:\n got %q\nwant %q", got, want)
	}
	// The image's files are those of its layers, laid over each other.
	got = sh(t, vm, `cd /; cat data/keep data/replaced data/second-name data/added-through-link data/dir/inside/deeper
		ls data emptied; readlink link; stat -c %h data/keep; cat secret 2>&1 || true`)
	want := "from the first layer\nnew\nfrom the first layer\ny\nnow a directory\n" +
		"data:\nadded-through-link\ndir\nkeep\nreplaced\nsecond-name\n\nemptied:\nnew\n" +
		"data\n2\ncat: can't open 'secret': Permission denied\n"
	if got != want {
		t.Errorf("the image's files:\n got %q\nwant %q", got, want)
	}
	// The kernel's file systems and the devices are where programs
	// look for them.
	if got := sh(t, vm, "cat /proc/self/comm; ls -d /sys/kernel /dev/null /tmp; echo out > /dev/null"); got != "cat\n/dev/null\n/sys/kernel\n/tmp\n" {
		t.Errorf("proc, sys, dev and tmp of the image's root: %q", got)
	}

	// The image's own program: its entrypoint with its default
	// arguments, or with those given.
	for args, want := range map[string]string{"": "default arguments\n", "echo given $0 $SHARED": "given /bin/sh image\n"} {
		var out bytes.Buffer
		cmd := vm.Entrypoint()
		if args != "" {
			cmd = vm.Entrypoint(args)
		}
		cmd.Stdout = &out
		if err := cmd.Run(ctx); err != nil || out.String() != want {
			t.Errorf("entrypoint with %q: %q, %v", args, out.String(), err)
		}
	}
}

func TestPolicyAndCommandOverrideAnImagesConfiguration(t *testing.T) {
	image := load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.TestImage(t)}), options(t))
	vm := boot(t, image, linux.Config{Process: linux.ProcessConfig{
		Env: []string{"SHARED=policy", "ADDED=by the policy"}, WorkDir: "/data", User: "root",
	}})
	ctx := context.Background()
	const show = `echo "$(id -u):$(id -g) $(id -G) $(pwd) $SHARED $ADDED $GREETING $HOME"`
	if got := sh(t, vm, show); got != "0:0 0 /data policy by the policy hello /root\n" {
		t.Errorf("under the policy: %q", got)
	}
	for user, want := range map[string]string{
		"app":         "1000:1000 1000 2000 / command by the policy hello /home/app\n",
		"app:staff":   "1000:50 50 / command by the policy hello /home/app\n",
		"1000:2000":   "1000:2000 2000 / command by the policy hello /home/app\n",
		"4242":        "7:7 7 / command by the policy hello /\n",
		"12345":       "12345:0 0 / command by the policy hello /\n",
		"12345:extra": "12345:2000 2000 / command by the policy hello /\n",
	} {
		var out, stderr bytes.Buffer
		cmd := vm.Command("sh", "-c", show)
		cmd.User, cmd.Dir, cmd.Env = user, "/", []string{"SHARED=command"}
		cmd.Stdout, cmd.Stderr = &out, &stderr
		if err := cmd.Run(ctx); err != nil || out.String() != want {
			t.Errorf("as %s: %q, %v, %s", user, out.String(), err, stderr.String())
		}
	}
	// What cannot run says why, with the exit codes of a shell.
	for name, c := range map[string]struct {
		user string
		args []string
		code int
		says string
	}{
		"a user the image does not have":    {"nobody", []string{"id"}, 126, "the image has no user nobody"},
		"a group the image does not have":   {"app:nogroup", []string{"id"}, 126, "the image has no group nogroup"},
		"a program the image does not have": {"", []string{"no-such-program"}, 127, "no-such-program: no such file or directory"},
		"a file that is no program":         {"", []string{"/etc/passwd"}, 126, "/etc/passwd: permission denied"},
	} {
		var stderr bytes.Buffer
		cmd := vm.Command(c.args[0], c.args[1:]...)
		cmd.User, cmd.Stderr = c.user, &stderr
		var exit *linux.ExitError
		err := cmd.Run(ctx)
		if !asExit(err, &exit) || exit.ExitCode() != c.code || !strings.Contains(stderr.String(), c.says) {
			t.Errorf("%s: %v, stderr %q", name, err, stderr.String())
		}
	}
}

func TestMachinesOfOneImageKeepTheirOwnChanges(t *testing.T) {
	image := load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.TestImage(t)}), options(t))
	config := linux.Config{Process: linux.ProcessConfig{User: "root", WorkDir: "/"}}
	first, second := boot(t, image, config), boot(t, image, config)
	sh(t, first, "echo changed > data/keep && rm data/replaced && mkdir made && echo x > made/file")
	if got := sh(t, first, "cat data/keep; ls data made"); got != "changed\ndata:\nadded-through-link\ndir\nkeep\nsecond-name\n\nmade:\nfile\n" {
		t.Errorf("the machine that changed its files: %q", got)
	}
	if got := sh(t, second, "cat data/keep data/replaced; ls -d made 2>&1 || true"); got != "from the first layer\nnew\nls: made: No such file or directory\n" {
		t.Errorf("another machine of the image: %q", got)
	}
}

func asExit(err error, exit **linux.ExitError) bool { return errors.As(err, exit) }

func TestImageWithoutShellOrUsers(t *testing.T) {
	// An image that is one program: no shell, no /etc, no directories
	// but the root.
	c := ocitest.ARM64
	c.Config = ocitest.ImageSection{Entrypoint: []string{"/busybox", "echo"}, Cmd: []string{"from", "the", "image"}, User: "1234:5678"}
	image := load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.Build(t, c, ocitest.Layer(t, ocitest.File("busybox", ocitest.Busybox(t), 0o755)))}), options(t))
	vm := boot(t, image, linux.Config{})
	ctx := context.Background()
	var out bytes.Buffer
	cmd := vm.Entrypoint()
	cmd.Stdout = &out
	if err := cmd.Run(ctx); err != nil || out.String() != "from the image\n" {
		t.Errorf("the image's program: %q, %v", out.String(), err)
	}
	res, err := vm.Exec(ctx, "/busybox", "sh", "-c", `/busybox id -u; /busybox id -g; echo "$HOME $PATH"; /busybox pwd`)
	if err != nil || res.Stdout != "1234\n5678\n/ /usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\n/\n" {
		t.Errorf("a program of the image: %+v, %v", res, err)
	}
	// A machine without an image's program has none to run.
	if err := boot(t, load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.Small(t, ocitest.ARM64, "x")}), options(t)), linux.Config{}).Entrypoint().Run(ctx); err == nil {
		t.Error("the program of an image that names none: ran")
	}
}

func TestSnapshotOfAMachineOnAnImage(t *testing.T) {
	image := load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.TestImage(t)}), options(t))
	config := linux.Config{Image: image, Limits: linux.Limits{MemoryBytes: 128 << 20}, Process: linux.ProcessConfig{User: "root", WorkDir: "/"}}
	vm := boot(t, image, config)
	sh(t, vm, "echo before the snapshot > /data/made")
	snap, err := vm.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	restored, err := linux.Restore(snap, config)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, restored)
	// The restored machine has the image's root with the changes
	// made, and runs the image's programs.
	if got := sh(t, restored, "cat /data/made /data/keep; id -u"); got != "before the snapshot\nfrom the first layer\n0\n" {
		t.Errorf("the restored machine: %q", got)
	}
	// Another image is not the saved machine's.
	other := load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.Small(t, ocitest.ARM64, "another\n")}), options(t))
	config.Image = other
	if vm, err := linux.Restore(snap, config); err == nil {
		closeNow(t, vm)
		t.Error("restored on another image")
	}
}

// BenchmarkMachineOnAnImage measures a machine on a container image:
// boot from New to the result of its first program and its Close, and
// exec one program of the image on a running machine.
func BenchmarkMachineOnAnImage(b *testing.B) {
	image, err := oci.Load(ocitest.Layout(b, map[string]*built{"linux/arm64": ocitest.TestImage(b)}), oci.Options{CacheDir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	closeAtEnd(b, image)
	ctx := context.Background()
	config := linux.Config{Image: image}
	b.Run("boot", func(b *testing.B) {
		for b.Loop() {
			vm, err := linux.New(config)
			if err != nil {
				b.Fatal(err)
			}
			if res, err := vm.Exec(ctx, "true"); err != nil || res.ExitCode != 0 {
				b.Fatal(err, res)
			}
			if err := vm.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("exec", func(b *testing.B) {
		vm, err := linux.New(config)
		if err != nil {
			b.Fatal(err)
		}
		closeAtEnd(b, vm)
		for b.Loop() {
			if res, err := vm.Exec(ctx, "true"); err != nil || res.ExitCode != 0 {
				b.Fatal(err, res)
			}
		}
	})
}

func TestImagesProcessesAreItsOwn(t *testing.T) {
	image := load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.TestImage(t)}), options(t))
	vm := boot(t, image, linux.Config{Process: linux.ProcessConfig{User: "root"}})
	ctx := context.Background()
	// The image's programs see each other and the root's first
	// process, and nothing of the machine's own: its session service
	// is not among them, and cannot be signalled.
	got := sh(t, vm, `sleep 100 & for p in /proc/[0-9]*; do cat $p/comm; done | sort | tr '\n' ' '; kill %1
		echo; kill -9 -1 2>/dev/null; echo survived`)
	names, rest, _ := strings.Cut(got, "\n")
	for _, name := range strings.Fields(names) {
		// The script's own programs and the root's first process.
		if !slices.Contains([]string{"init", "sh", "sleep", "cat", "sort", "tr"}, name) {
			t.Errorf("an image's program sees the process %q", name)
		}
	}
	if !strings.Contains(names, "init ") || !strings.Contains(names, "sleep ") || rest != "survived\n" {
		t.Errorf("the processes an image's program sees: %q", got)
	}
	if got := sh(t, vm, "echo still running programs"); got != "still running programs\n" {
		t.Errorf("after a program signalled every process it sees: %q", got)
	}

	// A program that is hung up ends, and what it started goes with it
	// or is left to the root's first process, which takes its end.
	cut, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if _, err := vm.Exec(cut, "sh", "-c", "sleep 1000"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a program cut short: %v", err)
	}
	// A program ended by a signal is reported with the signal.
	res, err := vm.Exec(ctx, "sh", "-c", "kill -TERM $$")
	if err != nil || res.Signal != linux.SIGTERM {
		t.Errorf("a program that ends itself by a signal: %+v, %v", res, err)
	}
	// Children that outlive their parent do not stay behind as
	// processes that have ended.
	sh(t, vm, "(sleep 0.2 &) ; true")
	time.Sleep(time.Second)
	if got := sh(t, vm, `for p in /proc/[0-9]*; do cat $p/comm; done | sort | tr '\n' ' '`); strings.Contains(got, "sleep") {
		t.Errorf("processes left: %q", got)
	}
}

func TestImageKeepsExtendedAttributes(t *testing.T) {
	// The capability to bind ports below 1024, as the kernel keeps it
	// in a file's security.capability attribute (struct vfs_cap_data,
	// version 2, effective): the same program with and without it.
	const bindLowPorts = "\x01\x00\x00\x02\x00\x04\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"
	entries := append(ocitest.Tools(t),
		ocitest.File("etc/passwd", "root:x:0:0:root:/root:/bin/sh\napp:x:1000:1000:app:/:/bin/sh\n", 0o644),
		ocitest.Xattr(ocitest.File("caps/busybox", ocitest.Busybox(t), 0o755), "security.capability", bindLowPorts),
		ocitest.Xattr(ocitest.Xattr(ocitest.File("noted", "x\n", 0o644), "user.note", "kept"), "other.space", "dropped"),
		ocitest.Xattr(ocitest.Dir("labelled/", 0o755), "trusted.label", "a directory's"),
	)
	config := ocitest.ARM64
	config.Config = ocitest.ImageSection{User: "app", Env: []string{"PATH=/bin"}}
	image := load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.Build(t, config, ocitest.Layer(t, entries...))}), options(t))
	vm := boot(t, image, linux.Config{})
	ctx := context.Background()

	// A user who is not root listens on port 80 with the program that
	// has the capability, and is refused with the one that has not.
	const listen = `/bin/busybox timeout 1 %s nc -l -p 80 2>&1; true`
	// (It listens until its second is over and it is ended.)
	if got := sh(t, vm, fmt.Sprintf(listen, "/caps/busybox")); strings.Contains(got, "denied") || !strings.Contains(got, "Terminated") {
		t.Errorf("listening on port 80 with the capability: %q", got)
	}
	if got := sh(t, vm, fmt.Sprintf(listen, "/bin/busybox")); !strings.Contains(got, "Permission denied") {
		t.Errorf("listening on port 80 without the capability: %q", got)
	}

	// The attributes come out again with the files, and go in with
	// them.
	attributes := func(name string) map[string]string {
		t.Helper()
		var archive bytes.Buffer
		if err := vm.CopyFrom(ctx, name, &archive); err != nil {
			t.Fatal(err)
		}
		header, err := tar.NewReader(&archive).Next()
		if err != nil {
			t.Fatal(err)
		}
		return header.PAXRecords
	}
	for name, want := range map[string]map[string]string{
		"/noted":        {"SCHILY.xattr.user.note": "kept"},
		"/labelled":     {"SCHILY.xattr.trusted.label": "a directory's"},
		"/caps/busybox": {"SCHILY.xattr.security.capability": bindLowPorts},
	} {
		got := attributes(name)
		for record, value := range want {
			if got[record] != value {
				t.Errorf("%s: %s is %q, want %q", name, record, got[record], value)
			}
		}
		if _, ok := got["SCHILY.xattr.other.space"]; ok {
			t.Errorf("%s: an attribute of a name space the image cannot keep: %q", name, got)
		}
	}
	in := bytes.NewReader(ocitest.Layer(t, ocitest.Xattr(ocitest.File("copied", "y\n", 0o644), "trusted.origin", "the host")))
	if err := vm.CopyTo(ctx, "/tmp/in", in); err != nil {
		t.Fatal(err)
	}
	if got := attributes("/tmp/in/copied"); got["SCHILY.xattr.trusted.origin"] != "the host" {
		t.Errorf("the attributes of a file copied in: %q", got)
	}
}

// A program of an image ended by a signal ends by it, whichever signal
// it is: those the Go runtime takes notice of and those it catches and
// leaves.
func TestImagesProgramEndsByItsSignal(t *testing.T) {
	image := load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.TestImage(t)}), options(t))
	vm := boot(t, image, linux.Config{})
	ctx := context.Background()
	for _, sig := range []linux.Signal{linux.SIGTERM, linux.SIGUSR1, linux.SIGUSR2, linux.SIGHUP, linux.SIGKILL} {
		err := vm.Command("sh", "-c", fmt.Sprintf("kill -%d $$", sig)).Run(ctx)
		var exit *linux.ExitError
		if !errors.As(err, &exit) || exit.Signal() != sig || exit.ExitCode() != -1 {
			t.Errorf("a program that ended by %v: %v", sig, err)
		}
	}
}

func TestImagesProgramIsKilledAndSignalled(t *testing.T) {
	image := load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.TestImage(t)}), options(t))
	vm := boot(t, image, linux.Config{Process: linux.ProcessConfig{User: "root"}})
	ctx := context.Background()
	// A program that takes no notice of the signals that ask it to end
	// is ended all the same when it is killed: the signal that cannot
	// be passed on ends what stands for the program in the base
	// system, and the root's first process ends the program for it.
	cmd := vm.Command("sh", "-c", `trap "" HUP TERM INT; echo $$ > /tmp/stubborn; echo started; while :; do sleep 1; done`)
	said, out := io.Pipe()
	cmd.Stdout = out
	if err := cmd.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(said, make([]byte, len("started\n"))); err != nil {
		t.Fatal(err)
	}
	drained := drain(said)
	if err := cmd.Signal(linux.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if got := sh(t, vm, "sleep 0.3; kill -0 $(cat /tmp/stubborn) && echo runs"); got != "runs\n" {
		t.Errorf("after a signal the program ignores: %q", got)
	}
	if err := cmd.Signal(linux.SIGKILL); err != nil {
		t.Fatal(err)
	}
	var exit *linux.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.Signal() != linux.SIGKILL {
		t.Errorf("the end of a killed program: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Error(err)
	}
	if err := <-drained; err != nil {
		t.Errorf("the rest of the output: %v", err)
	}
	gone := false
	for range 50 {
		if sh(t, vm, "kill -0 $(cat /tmp/stubborn) 2>/dev/null && echo runs; true") == "" {
			gone = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !gone {
		t.Error("the killed program still runs")
	}
	// A signal that the program handles reaches it.
	res, err := vm.Exec(ctx, "sh", "-c", `trap 'echo asked to end; exit 3' TERM; kill -TERM $$; sleep 5`)
	if err != nil || res.Stdout != "asked to end\n" || res.ExitCode != 3 {
		t.Errorf("a program that handles a signal: %+v, %v", res, err)
	}
}

func TestImagesConfigurationOfItsProgram(t *testing.T) {
	// An image whose program takes a moment to be ready, says how to
	// find that out, and wants SIGINT to end.
	config := ocitest.ARM64
	config.Config = ocitest.ImageSection{
		Env: []string{"PATH=/bin"},
		Entrypoint: []string{"/bin/sh", "-c", `trap 'echo stopped by INT > /tmp/stopped; exit 0' INT
			sleep 0.5; touch /tmp/ready; nc -lk -p 9000 -e echo served &
			while :; do sleep 0.1; done`},
		ExposedPorts: map[string]struct{}{"9000/tcp": {}, "53/udp": {}},
		Volumes:      map[string]struct{}{"/var/data": {}},
		StopSignal:   "SIGINT",
		Healthcheck:  &ocitest.Healthcheck{Test: []string{"CMD-SHELL", "test -e /tmp/ready"}, Interval: int64(30 * time.Second), Retries: 3},
	}
	image := load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.Build(t, config, ocitest.Layer(t, ocitest.Tools(t)...))}), options(t))
	said := image.Config()
	if !slices.Equal(said.ExposedPorts, []string{"53/udp", "9000/tcp"}) || !slices.Equal(said.Volumes, []string{"/var/data"}) ||
		said.StopSignal != linux.SIGINT || said.Healthcheck == nil || said.Healthcheck.Interval != 30*time.Second || said.Healthcheck.Retries != 3 {
		t.Errorf("the image's configuration: %+v, health check %+v", said, said.Healthcheck)
	}
	vm := boot(t, image, linux.Config{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	program := vm.Entrypoint()
	if err := program.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// Not ready at once: the check fails until the program is, and
	// its port takes no connection.
	early, soon := context.WithTimeout(ctx, 100*time.Millisecond)
	if err := vm.WaitHealthy(early); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the health check before the program is ready: %v", err)
	}
	soon()
	if err := vm.WaitHealthy(ctx); err != nil {
		t.Fatal(err)
	}
	if err := vm.WaitFor(ctx, "tcp", "127.0.0.1:9000"); err != nil {
		t.Fatal(err)
	}
	conn, err := vm.Dial(ctx, "tcp", "127.0.0.1:9000")
	if err != nil {
		t.Fatal(err)
	}
	if answer, err := io.ReadAll(conn); err != nil || string(answer) != "served\n" {
		t.Errorf("the program's server: %q, %v", answer, err)
	}
	if err := conn.Close(); err != nil {
		t.Error(err)
	}
	unserved, never := context.WithTimeout(ctx, 200*time.Millisecond)
	if err := vm.WaitFor(unserved, "tcp", "127.0.0.1:9001"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting for a port nobody serves: %v", err)
	}
	never()

	// Stopped with the image's signal, the program ends itself.
	if err := program.Stop(ctx); err != nil {
		t.Errorf("the stopped program's end: %v", err)
	}
	if got := sh(t, vm, "cat /tmp/stopped"); got != "stopped by INT\n" {
		t.Errorf("what the program did when stopped: %q", got)
	}
	// One that takes no notice is killed when its time is up.
	stubborn := vm.Command("sh", "-c", `trap "" INT; echo started; while :; do sleep 0.1; done`)
	heard, out := io.Pipe()
	stubborn.Stdout = out
	if err := stubborn.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(heard, make([]byte, len("started\n"))); err != nil {
		t.Fatal(err)
	}
	drained := drain(heard)
	grace, over := context.WithTimeout(ctx, 300*time.Millisecond)
	defer over()
	var exit *linux.ExitError
	if err := stubborn.Stop(grace); !errors.As(err, &exit) || exit.Signal() != linux.SIGKILL {
		t.Errorf("the end of a program that ignores its stop signal: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Error(err)
	}
	if err := <-drained; err != nil {
		t.Errorf("the rest of the output: %v", err)
	}

	// An image without a check has none to wait for.
	plain := boot(t, load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.Small(t, ocitest.ARM64, "x")}), options(t)), linux.Config{})
	if err := plain.WaitHealthy(ctx); !errors.Is(err, linux.ErrNoHealthcheck) {
		t.Errorf("the health check of an image without one: %v", err)
	}
}

func TestImageWithoutANetworkFindsItsOwnNameAndNoOther(t *testing.T) {
	image := load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.TestImage(t)}), options(t))
	vm := boot(t, image, linux.Config{})
	// The machine's own name is in the image's files, and a question
	// for any other name is answered at once, with "no such name": a
	// program does not wait for a name server that is not there.
	start := time.Now()
	got := sh(t, vm, `name=$(hostname); [ "$name" = "$(cat /etc/hostname)" ] && while read address known; do [ "$known" != "$name" ] || echo "own name at $address"; done < /etc/hosts
		nslookup nowhere.test > /dev/null 2>&1 || echo "no such name"`)
	if got != "own name at 127.0.0.1\nno such name\n" {
		t.Errorf("names in a machine without a network: %q", got)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("asking for a name took %v", took)
	}
}

// KillImagePrograms ends every program of the image's root with SIGKILL;
// a machine without an image has none to end.
func TestKillImageProgramsEndsTheImagesPrograms(t *testing.T) {
	image := load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.TestImage(t)}), options(t))
	vm := boot(t, image, linux.Config{})
	ctx := context.Background()
	long := vm.Command("sleep", "1000")
	if err := long.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := vm.KillImagePrograms(ctx); err != nil {
		t.Fatal(err)
	}
	var exit *linux.ExitError
	if err := long.Wait(); !errors.As(err, &exit) || exit.Signal() != linux.SIGKILL {
		t.Errorf("a program of the image after KillImagePrograms: %v", err)
	}
	// A program whose Start has returned is ended, even one the image's
	// first process has not started yet: KillImagePrograms right after
	// Start.
	for range 10 {
		var started []*linux.Cmd
		for range 3 {
			cmd := vm.Command("sleep", "1000")
			if err := cmd.Start(ctx); err != nil {
				t.Fatal(err)
			}
			started = append(started, cmd)
		}
		if err := vm.KillImagePrograms(ctx); err != nil {
			t.Fatal(err)
		}
		for _, cmd := range started {
			// A program that outlived the call would not end: the
			// deadline makes that a failure, not a wait for the test's
			// timeout.
			ended := make(chan error, 1)
			go func() { ended <- cmd.Wait() }()
			select {
			case err := <-ended:
				if !errors.As(err, &exit) || exit.Signal() != linux.SIGKILL {
					t.Fatalf("a program started right before KillImagePrograms: %v", err)
				}
			case <-time.After(time.Minute):
				t.Fatal("a program started right before KillImagePrograms outlived it")
			}
		}
	}
	// The machine runs programs of the image after it as before.
	if got := sh(t, vm, "echo after"); got != "after\n" {
		t.Errorf("a program after KillImagePrograms: %q", got)
	}
	plain, err := linux.New(linux.Config{Limits: linux.Limits{MemoryBytes: 128 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, plain)
	if err := plain.KillImagePrograms(ctx); err != nil {
		t.Errorf("KillImagePrograms of a machine without an image: %v", err)
	}
}

// An FS of an image machine is no program of the image: it outlives
// KillImagePrograms.
func TestFSOutlivesKillImagePrograms(t *testing.T) {
	image := load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.TestImage(t)}), options(t))
	vm := boot(t, image, linux.Config{})
	ctx := context.Background()
	fsys, err := vm.FS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, fsys)
	if err := vm.KillImagePrograms(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fsys.ReadFile("etc/passwd"); err != nil {
		t.Errorf("a read of the FS after KillImagePrograms: %v", err)
	}
}

// An FS of an image machine holds as many files open as the image's
// programs may.
func TestFSOfAnImageHoldsManyFilesOpen(t *testing.T) {
	image := load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.TestImage(t)}), options(t))
	vm := boot(t, image, linux.Config{})
	fsys, err := vm.FS(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, fsys)
	var open []fs.File
	defer func() {
		for _, f := range open {
			if err := f.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	for i := range 5000 {
		f, err := fsys.Open("etc/passwd")
		if err != nil {
			t.Fatalf("open #%d: %v", i+1, err)
		}
		open = append(open, f)
	}
}
