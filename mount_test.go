package linux_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	linux "github.com/goccy/go-linux"
)

// sh runs a shell script in the guest and returns its standard output,
// failing the test unless it exits with code 0.
func sh(t *testing.T, vm *linux.Machine, script string) string {
	t.Helper()
	res, err := vm.Exec(context.Background(), "sh", "-c", script)
	if err != nil {
		t.Fatalf("%s: %v", script, err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("%s: exit code %d, stderr %q", script, res.ExitCode, res.Stderr)
	}
	return res.Stdout
}

func hostDir(t *testing.T, path string) *linux.HostDir {
	t.Helper()
	dir, err := linux.OpenHostDir(path)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, dir)
	return dir
}

func TestHostDirMountReadsAndWritesTheHostDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("from the host\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/mnt/host", FS: hostDir(t, root)}}})

	if got := sh(t, vm, "cat /mnt/host/hello.txt"); got != "from the host\n" {
		t.Errorf("guest read %q", got)
	}
	if got := sh(t, vm, "ls /mnt/host"); got != "hello.txt\nsub\n" {
		t.Errorf("guest listing %q", got)
	}

	sh(t, vm, `cd /mnt/host &&
		echo from the guest > sub/new.txt &&
		echo more >> sub/new.txt &&
		mkdir -p deep/er &&
		mv hello.txt deep/er/moved.txt &&
		ln -s moved.txt deep/er/link &&
		chmod 600 sub/new.txt &&
		cat deep/er/link`)
	if data, err := os.ReadFile(filepath.Join(root, "sub", "new.txt")); err != nil || string(data) != "from the guest\nmore\n" {
		t.Errorf("host sees %q, %v", data, err)
	}
	if fi, err := os.Stat(filepath.Join(root, "sub", "new.txt")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("host mode %v, %v; want 0600", fi.Mode(), err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "deep", "er", "moved.txt")); err != nil || string(data) != "from the host\n" {
		t.Errorf("renamed file %q, %v", data, err)
	}
	if target, err := os.Readlink(filepath.Join(root, "deep", "er", "link")); err != nil || target != "moved.txt" {
		t.Errorf("link target %q, %v", target, err)
	}

	sh(t, vm, "rm -r /mnt/host/deep /mnt/host/sub")
	if list, err := os.ReadDir(root); err != nil || len(list) != 0 {
		t.Errorf("after rm -r the host directory holds %v, %v", list, err)
	}

	// A large file crosses many messages in both directions.
	sh(t, vm, "dd if=/dev/urandom of=/tmp/big bs=1024 count=3000 2>/dev/null && cp /tmp/big /mnt/host/big && cmp /tmp/big /mnt/host/big")
	if fi, err := os.Stat(filepath.Join(root, "big")); err != nil || fi.Size() != 3000<<10 {
		t.Errorf("large file on the host: %v, %v", fi, err)
	}
}

func TestHostDirMountKeepsTheGuestInsideTheDirectory(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("host secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(outside, "shared")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	// Links out of the directory, made on the host and by the guest.
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "absolute")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..", filepath.Join(root, "up")); err != nil {
		t.Fatal(err)
	}
	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/mnt/host", FS: hostDir(t, root)}}})

	ctx := context.Background()
	for _, script := range []string{
		"cat /mnt/host/absolute",
		"cat /mnt/host/up/secret",
		"cat /mnt/host/../secret",
		"ln -s ../secret /mnt/host/mine && cat /mnt/host/mine",
	} {
		res, err := vm.Exec(ctx, "sh", "-c", script)
		if err != nil {
			t.Fatal(err)
		}
		if res.ExitCode == 0 || strings.Contains(res.Stdout, "host secret") {
			t.Errorf("%s: reached the host's file: %+v", script, res)
		}
	}
}

func TestReadOnlyMountRefusesChanges(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/ro", FS: hostDir(t, root), ReadOnly: true}}})

	if got := sh(t, vm, "cat /ro/file"); got != "kept" {
		t.Errorf("guest read %q", got)
	}
	ctx := context.Background()
	for _, script := range []string{"echo x > /ro/file", "echo x > /ro/new", "rm /ro/file", "mkdir /ro/dir", "mv /ro/file /ro/other"} {
		res, err := vm.Exec(ctx, "sh", "-c", script)
		if err != nil {
			t.Fatal(err)
		}
		if res.ExitCode == 0 {
			t.Errorf("%s succeeded on a read-only mount", script)
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, "file")); err != nil || string(data) != "kept" {
		t.Errorf("host file %q, %v", data, err)
	}
	if list, err := os.ReadDir(root); err != nil || len(list) != 1 {
		t.Errorf("the host directory changed: %v, %v", list, err)
	}
}

func TestIOFSMountIsReadOnlyWithoutWriteMethods(t *testing.T) {
	fsys := fstest.MapFS{
		"a.txt":     {Data: []byte("alpha\n")},
		"dir/b.txt": {Data: []byte("beta\n")},
	}
	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/data", FS: fsys}}})

	if got := sh(t, vm, "cat /data/a.txt /data/dir/b.txt && ls /data"); got != "alpha\nbeta\na.txt\ndir\n" {
		t.Errorf("guest sees %q", got)
	}
	res, err := vm.Exec(context.Background(), "sh", "-c", "echo x > /data/new")
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode == 0 || !strings.Contains(res.Stderr, "Read-only") {
		t.Errorf("a write to a file system without write methods: %+v", res)
	}
}

// memFS is a writable file system that shares no type with this
// module: only the standard signatures Mount.FS documents.
type memFS struct {
	mu    sync.Mutex
	files fstest.MapFS
}

func (m *memFS) Open(name string) (fs.File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// A copy, so that a file read while it is written is not shared.
	snapshot := fstest.MapFS{}
	for k, v := range m.files {
		snapshot[k] = v
	}
	return snapshot.Open(name)
}

func (m *memFS) WriteFile(name string, data []byte, perm fs.FileMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[name] = &fstest.MapFile{Data: append([]byte(nil), data...), Mode: perm}
	return nil
}

func (m *memFS) Mkdir(name string, perm fs.FileMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[name] = &fstest.MapFile{Mode: fs.ModeDir | perm}
	return nil
}

func (m *memFS) Remove(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, name)
	return nil
}

func (m *memFS) Rename(oldname, newname string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, f := range m.files {
		if name == oldname || strings.HasPrefix(name, oldname+"/") {
			delete(m.files, name)
			m.files[newname+name[len(oldname):]] = f
		}
	}
	return nil
}

func (m *memFS) read(name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f := m.files[name]; f != nil {
		return string(f.Data)
	}
	return ""
}

func TestIOFSMountWritesThroughStandardMethods(t *testing.T) {
	fsys := &memFS{files: fstest.MapFS{"seed.txt": {Data: []byte("seed\n"), Mode: 0o644}}}
	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/work", FS: fsys}}})

	sh(t, vm, `cd /work &&
		echo one > out.txt && echo two >> out.txt &&
		echo more >> seed.txt &&
		mkdir d && mv out.txt d/moved.txt &&
		dd if=/dev/urandom of=/tmp/big bs=1024 count=600 2>/dev/null && cp /tmp/big big && cmp /tmp/big big`)
	if got := fsys.read("d/moved.txt"); got != "one\ntwo\n" {
		t.Errorf("moved file holds %q", got)
	}
	if got := fsys.read("seed.txt"); got != "seed\nmore\n" {
		t.Errorf("appended file holds %q", got)
	}
	if got := len(fsys.read("big")); got != 600<<10 {
		t.Errorf("large file holds %d bytes", got)
	}
	// A file renamed while the guest has it open keeps its new name.
	sh(t, vm, `cd /work && exec 3> held.txt && echo a >&3 && mv held.txt renamed.txt && echo b >&3 && exec 3>&- && test ! -e held.txt`)
	if got := fsys.read("renamed.txt"); got != "a\nb\n" {
		t.Errorf("file renamed while open holds %q", got)
	}
	sh(t, vm, "rm /work/renamed.txt && test ! -e /work/renamed.txt")
}

func TestMountPolicyIsValidatedBeforeBoot(t *testing.T) {
	fsys := fstest.MapFS{}
	for name, mounts := range map[string][]linux.Mount{
		"relative path": {{Path: "mnt", FS: fsys}},
		"root":          {{Path: "/", FS: fsys}},
		"no fs":         {{Path: "/mnt"}},
		"twice":         {{Path: "/mnt", FS: fsys}, {Path: "/mnt/", FS: fsys}},
	} {
		if vm, err := linux.New(linux.Config{Mounts: mounts}); err == nil {
			closeNow(t, vm)
			t.Errorf("%s: New succeeded", name)
		}
	}
}
