package linux_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/internal/ocitest"
	"github.com/goccy/go-linux/oci"
)

// New refuses a Config the kernel cannot run: less memory than the
// kernel takes itself, and an image that is no whole number of
// sectors.
func TestNewRefusesWhatTheKernelCannotRun(t *testing.T) {
	for name, config := range map[string]linux.Config{
		"a megabyte of memory":        {Limits: linux.Limits{MemoryBytes: 1 << 20}},
		"an image of 1000 bytes":      {Image: memoryImage(make([]byte, 1000))},
		"an image of no bytes at all": {Image: memoryImage(nil)},
	} {
		if vm, err := linux.New(config); err == nil {
			if err := vm.Close(); err != nil {
				t.Error(err)
			}
			t.Errorf("New accepted %s", name)
		}
	}
}

// A mount the guest cannot make fails New, with what the guest's tool
// said over how it exited.
func TestNewReportsAMountTheGuestCannotMake(t *testing.T) {
	vm, err := linux.New(linux.Config{
		Limits: linux.Limits{MemoryBytes: 128 << 20},
		// A file of the base system, where no directory can be.
		Mounts: []linux.Mount{{Path: "/etc/passwd", FS: fstest.MapFS{}}},
	})
	if err == nil {
		if err := vm.Close(); err != nil {
			t.Error(err)
		}
		t.Fatal("New mounted a file system at a file")
	}
	var exit *linux.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() == 0 {
		t.Errorf("a mount at a file: %v (%#v)", err, exit)
	}
}

// A kernel that panics stops the machine: what ran, and what comes
// after, fail with ErrStopped.
func TestKernelPanicStopsTheMachine(t *testing.T) {
	vm := boot(t, linux.Config{})
	ctx := context.Background()
	crash := vm.Command("sh", "-c", "echo c > /proc/sysrq-trigger")
	crash.User = "root"
	if err := crash.Run(ctx); !errors.Is(err, linux.ErrStopped) {
		t.Errorf("a program that crashes the kernel: %v, want ErrStopped", err)
	}
	if _, err := vm.Exec(ctx, "true"); !errors.Is(err, linux.ErrStopped) {
		t.Errorf("Exec after the panic: %v, want ErrStopped", err)
	}
}

// A missing image file is fs.ErrNotExist.
func TestOpenImageFileOfAMissingFile(t *testing.T) {
	if image, err := linux.OpenImageFile(filepath.Join(t.TempDir(), "absent.erofs")); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			if err := image.Close(); err != nil {
				t.Error(err)
			}
		}
		t.Errorf("OpenImageFile of a missing file: %v, want fs.ErrNotExist", err)
	}
}

// errUnreadable is the error of an image that cannot be read.
var errUnreadable = errors.New("the image cannot be read")

// unreadableImage is an image of 4096 bytes whose reads fail.
type unreadableImage struct{}

func (unreadableImage) ReadAt([]byte, int64) (int, error) { return 0, errUnreadable }
func (unreadableImage) Size() int64                       { return 4096 }

// failingImage is an OCI image that reads as its image does until it is
// made to fail.
type failingImage struct {
	*oci.Image
	failing atomic.Bool
}

func (i *failingImage) ReadAt(p []byte, off int64) (int, error) {
	if i.failing.Load() {
		return 0, errUnreadable
	}
	return i.Image.ReadAt(p, off)
}

// A snapshot tells the image of its machine by its first bytes: an
// image that cannot be read is an error of Snapshot, and of Restore.
func TestSnapshotAndRestoreReportAnImageThatCannotBeRead(t *testing.T) {
	image := &failingImage{Image: loadImage(t, ocitest.Small(t, ocitest.ARM64, "read once\n"))}
	vm := boot(t, linux.Config{Image: image})
	if got := sh(t, vm, "cat /content"); got != "read once\n" {
		t.Fatalf("the image's file: %q", got)
	}
	image.failing.Store(true)
	if _, err := vm.Snapshot(context.Background()); !errors.Is(err, errUnreadable) {
		t.Errorf("Snapshot of a machine whose image fails: %v", err)
	}

	snap := snapshot(t, boot(t, linux.Config{}))
	if vm, err := linux.Restore(snap, linux.Config{Image: unreadableImage{}}); !errors.Is(err, errUnreadable) {
		if err == nil {
			if err := vm.Close(); err != nil {
				t.Error(err)
			}
		}
		t.Errorf("Restore with an image that cannot be read: %v", err)
	}
}

// A closed machine refuses its services with ErrStopped: one closed
// before its guest came up, and those that would first put the guest's
// end in place, and that find it there.
func TestClosedMachineRefusesItsServices(t *testing.T) {
	// A refusal that waited for the guest would wait for ever.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	unbooted, err := linux.New(linux.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := unbooted.Close(); err != nil {
		t.Fatal(err)
	}
	// A machine that has run a program, and so has booted, but has not
	// the guest's end yet.
	fresh := boot(t, linux.Config{})
	if _, err := fresh.Exec(ctx, "true"); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}
	used := boot(t, linux.Config{})
	// The guest's end is put in place, and the host serves its
	// processes.
	var archive bytes.Buffer
	if err := used.CopyFrom(ctx, "/etc/passwd", &archive); err != nil {
		t.Fatal(err)
	}
	fsys, err := used.FS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.Close(); err != nil {
		t.Fatal(err)
	}
	if err := used.Close(); err != nil {
		t.Fatal(err)
	}
	for _, vm := range []*linux.Machine{unbooted, fresh, used} {
		for name, err := range map[string]error{
			"Exec":     errorOf(vm.Exec(ctx, "true")),
			"Dial":     errorOf(vm.Dial(ctx, "tcp", "127.0.0.1:80")),
			"WaitFor":  vm.WaitFor(ctx, "tcp", "127.0.0.1:80"),
			"CopyTo":   vm.CopyTo(ctx, "/tmp", bytes.NewReader(archive.Bytes())),
			"CopyFrom": vm.CopyFrom(ctx, "/etc/passwd", &bytes.Buffer{}),
			"FS":       errorOf(vm.FS(ctx)),
		} {
			if !errors.Is(err, linux.ErrStopped) {
				t.Errorf("%s of a closed machine: %v, want ErrStopped", name, err)
			}
		}
	}
}

// What is not a path of the machine is refused before the guest is
// asked.
func TestCopyRefusesWhatIsNoPath(t *testing.T) {
	vm := boot(t, linux.Config{})
	ctx := context.Background()
	for name, want := range map[string]error{"": fs.ErrNotExist, "/tmp/a\x00b": fs.ErrInvalid, "/" + strings.Repeat("a", 5000): linux.ENAMETOOLONG} {
		if err := vm.CopyTo(ctx, name, bytes.NewReader(nil)); !errors.Is(err, want) {
			t.Errorf("CopyTo %q: %v, want %v", name, err, want)
		}
		if err := vm.CopyFrom(ctx, name, &bytes.Buffer{}); !errors.Is(err, want) {
			t.Errorf("CopyFrom %q: %v, want %v", name, err, want)
		}
	}
}

// The guest's copy end tells the error number it failed with by its
// exit code, above a base; any other code, as a crash of a Go runtime
// gives (2), or a signal, is a failure without one, which the error
// tells by how the copy's end ended.
func TestCopyErrorNumberIsTheExitCodeAboveItsBase(t *testing.T) {
	vm := boot(t, linux.Config{})
	ctx := context.Background()
	// The guest's end is installed by the first copy.
	if err := vm.CopyFrom(ctx, "/etc/passwd", io.Discard); err != nil {
		t.Fatal(err)
	}
	for end, want := range map[string]error{
		"exit 1": nil, "exit 2": nil, "exit 64": nil, "exit 255": nil, "kill -9 $$": nil,
		"exit 66": linux.ENOENT, "exit 77": linux.EACCES,
	} {
		replace := vm.Command("sh", "-c", `rm -f "$1" && cat > "$1" && chmod 755 "$1"`, "sh", "/usr/lib/go-linux/copy")
		replace.Stdin = strings.NewReader("#!/bin/sh\necho failed >&2\n" + end + "\n")
		if err := replace.Run(ctx); err != nil {
			t.Fatal(err)
		}
		err := vm.CopyFrom(ctx, "/etc/passwd", io.Discard)
		var failed *linux.CopyError
		if !errors.As(err, &failed) || failed.Said != "failed" || failed.Path != "/etc/passwd" {
			t.Errorf("a copy end that ends with %q: %v", end, err)
			continue
		}
		var exit *linux.ExitError
		switch {
		case want != nil && !errors.Is(failed.Err, want):
			t.Errorf("a copy end that ends with %q: %v, want the error number %v", end, failed.Err, want)
		case want == nil && !errors.As(failed.Err, &exit):
			t.Errorf("a copy end that ends with %q: %v, want how it ended", end, failed.Err)
		}
	}
}

// errorAfter is a reader that fails after what it gives.
type errorAfter struct {
	r   io.Reader
	err error
}

func (e *errorAfter) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if errors.Is(err, io.EOF) {
		err = e.err
	}
	return n, err
}

// An archive that fails to be read is the copy's failure, also when it
// fails between two entries, where what the guest read looks whole.
func TestCopyToReportsTheArchivesReadError(t *testing.T) {
	vm := boot(t, linux.Config{})
	var first bytes.Buffer
	w := tar.NewWriter(&first)
	if err := w.WriteHeader(&tar.Header{Name: "a", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	broken := errors.New("the archive's source broke")
	if err := vm.CopyTo(context.Background(), "/tmp/in", &errorAfter{r: &first, err: broken}); !errors.Is(err, broken) {
		t.Errorf("a copy of an archive that broke after its first entry: %v, want its error", err)
	}
}
