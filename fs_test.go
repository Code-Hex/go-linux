package linux_test

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/internal/ocitest"
)

func openFS(t *testing.T, vm *linux.Machine) *linux.FS {
	t.Helper()
	fsys, err := vm.FS(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, fsys)
	return fsys
}

// The host and the guest see each other's changes through an FS, with
// no copy in between.
func TestFSReadsAndWritesTheGuestsFiles(t *testing.T) {
	vm := boot(t, linux.Config{})
	fsys := openFS(t, vm)
	ctx := context.Background()

	if err := fsys.Mkdir("tmp/from-host", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile("tmp/from-host/greeting", []byte("hello from Go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := vm.Exec(ctx, "sh", "-c", "cat /tmp/from-host/greeting; echo made by the guest > /tmp/from-guest; mkdir -p /tmp/tree/sub; echo a > /tmp/tree/a; echo b > /tmp/tree/sub/b; ln -s a /tmp/tree/to-a")
	if err != nil || res.ExitCode != 0 || res.Stdout != "hello from Go\n" {
		t.Fatalf("the guest read %+v, %v", res, err)
	}
	if got, err := fsys.ReadFile("tmp/from-guest"); err != nil || string(got) != "made by the guest\n" {
		t.Fatalf("the host read %q, %v", got, err)
	}
	if err := fstest.TestFS(mustSub(t, fsys, "tmp/tree"), "a", "sub/b", "to-a"); err != nil {
		t.Fatal(err)
	}
	if target, err := fsys.ReadLink("tmp/tree/to-a"); err != nil || target != "a" {
		t.Errorf("ReadLink: %q, %v", target, err)
	}
	if info, err := fsys.Lstat("tmp/tree/to-a"); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("Lstat of a link: %v, %v", info, err)
	}
	if err := fsys.Rename("tmp/from-guest", "tmp/renamed"); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Remove("tmp/renamed"); err != nil {
		t.Fatal(err)
	}
	if res, err := vm.Exec(ctx, "sh", "-c", "ls /tmp/renamed /tmp/from-guest"); err != nil || res.ExitCode == 0 {
		t.Errorf("a removed file is still there: %+v, %v", res, err)
	}
	// io/fs's errors and names.
	if _, err := fsys.Open("tmp/missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing file: %v, want fs.ErrNotExist", err)
	}
	var pe *fs.PathError
	if _, err := fsys.Stat("tmp/missing"); !errors.As(err, &pe) || pe.Path != "tmp/missing" {
		t.Errorf("a missing file's error names %v", err)
	}
	if _, err := fsys.Open("/etc/passwd"); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("a rooted name: %v, want fs.ErrInvalid", err)
	}
	// The file of the FS's process is gone from the guest.
	if res, err := vm.Exec(ctx, "sh", "-c", "ls -a / | grep go-linux-fs"); err != nil || res.ExitCode == 0 {
		t.Errorf("the FS's program file is in the guest: %q, %v", res.Stdout, err)
	}
}

func mustSub(t *testing.T, fsys fs.FS, dir string) fs.FS {
	t.Helper()
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

// On a machine of a container image, the FS is the image's root as its
// programs see it, and reads as root.
func TestFSOfAContainerImage(t *testing.T) {
	vm := boot(t, linux.Config{Image: loadImage(t, ocitest.TestImage(t))})
	fsys := openFS(t, vm)
	for name, want := range map[string]string{
		"data/keep":     "from the first layer\n",
		"data/replaced": "new\n",
		"secret":        "for root\n",
	} {
		if got, err := fsys.ReadFile(name); err != nil || string(got) != want {
			t.Errorf("%s: %q, %v; want %q", name, got, err, want)
		}
	}
	entries, err := fsys.ReadDir("data")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	// added-through-link: the upper layer adds it through "link", a
	// symbolic link to data in the layer below.
	if got := strings.Join(names, " "); got != "added-through-link dir keep replaced second-name" {
		t.Errorf("data has %q", got)
	}
}

// An FS ends with Close, and a machine's FS can be another machine's
// mount.
func TestFSCloseAndMount(t *testing.T) {
	source := boot(t, linux.Config{})
	ctx := context.Background()
	if _, err := source.Exec(ctx, "sh", "-c", "echo shared > /tmp/note"); err != nil {
		t.Fatal(err)
	}
	fsys := openFS(t, source)
	reader := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/mnt/source", FS: mustSub(t, fsys, "tmp")}}})
	res, err := reader.Exec(ctx, "cat", "/mnt/source/note")
	if err != nil || res.Stdout != "shared\n" {
		t.Fatalf("the other machine read %+v, %v", res, err)
	}
	if err := fsys.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := fsys.ReadFile("tmp/note"); !errors.Is(err, linux.ErrProcessGone) {
		t.Errorf("after Close: %v, want ErrProcessGone", err)
	}
}
