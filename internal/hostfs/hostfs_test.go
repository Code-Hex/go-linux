package hostfs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/goccy/go-linux/internal/p9"
)

func wantErrno(t *testing.T, what string, err error, want p9.Errno) {
	t.Helper()
	var got p9.Errno
	if !errors.As(err, &got) || got != want {
		t.Errorf("%s: %v, want %v", what, err, want)
	}
}

// closeNow closes c and reports its error.
func closeNow(t *testing.T, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Error(err)
	}
}

// closeAtEnd closes c when the test ends and reports its error.
func closeAtEnd(t *testing.T, c io.Closer) {
	t.Helper()
	t.Cleanup(func() { closeNow(t, c) })
}

func TestDirNeverLeavesItsDirectory(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(outside, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "file")); err != nil {
		t.Fatal(err)
	}
	dir, err := OpenDir(root)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, dir)

	// The links are seen as links, and nothing goes through them.
	if a, err := dir.Stat("/out"); err != nil || a.Type != p9.TypeSymlink {
		t.Errorf("a link out of the directory: %+v, %v", a, err)
	}
	if target, err := dir.Readlink("/file"); err != nil || target != filepath.Join(outside, "secret") {
		t.Errorf("readlink: %q, %v", target, err)
	}
	for _, path := range []string{"/out/secret", "/file", "/../secret"} {
		if f, err := dir.Open(path, p9.OpenFlags{Read: true}); err == nil {
			closeNow(t, f)
			t.Errorf("open %s reached outside the directory", path)
		}
	}
	if _, err := dir.Stat("/out/secret"); err == nil {
		t.Error("stat went through a link out of the directory")
	}
	if f, err := dir.Create("/out/planted", 0o644); err == nil {
		closeNow(t, f)
		t.Error("create went through a link out of the directory")
	}
	if err := dir.Rename("/file", "/out/moved"); err == nil {
		t.Error("rename went through a link out of the directory")
	}
	if _, err := os.Stat(filepath.Join(outside, "planted")); err == nil {
		t.Error("a file was made outside the directory")
	}
}

func TestDirOpensOnlyRegularFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := OpenDir(root)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, dir)
	_, err = dir.Open("/sub", p9.OpenFlags{Read: true})
	wantErrno(t, "open of a directory", err, p9.EISDIR)
	wantErrno(t, "rmdir of nothing", dir.Remove("/sub", false), p9.EISDIR)

	f, err := dir.Create("/file", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, f)
	wantErrno(t, "unlink asked as rmdir", dir.Remove("/file", true), p9.ENOTDIR)
	// An open file outlives its name.
	if err := dir.Remove("/file", false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("still here"), 0); err != nil {
		t.Errorf("write to a removed open file: %v", err)
	}
	if a, err := f.Stat(); err != nil || a.Size != 10 {
		t.Errorf("stat of a removed open file: %+v, %v", a, err)
	}
}

func TestIOFSWithoutWriteMethodsIsReadOnly(t *testing.T) {
	fsys := FromIOFS(fstest.MapFS{"a.txt": {Data: []byte("alpha")}})
	f, err := fsys.Open("/a.txt", p9.OpenFlags{Read: true})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, f)
	buf := make([]byte, 3)
	if n, err := f.ReadAt(buf, 2); n != 3 || (err != nil && !errors.Is(err, io.EOF)) || string(buf) != "pha" {
		t.Errorf("read at 2: %q, %v", buf[:n], err)
	}
	_, err = fsys.Open("/a.txt", p9.OpenFlags{Write: true})
	wantErrno(t, "open for writing", err, p9.EROFS)
	_, err = fsys.Create("/b.txt", 0o644)
	wantErrno(t, "create", err, p9.EROFS)
	wantErrno(t, "mkdir", fsys.Mkdir("/d", 0o755), p9.EROFS)
	wantErrno(t, "remove", fsys.Remove("/a.txt", false), p9.EROFS)
	wantErrno(t, "rename", fsys.Rename("/a.txt", "/b.txt"), p9.EROFS)
	wantErrno(t, "symlink", fsys.Symlink("/l", "a.txt"), p9.EOPNOTSUPP)
	wantErrno(t, "link", fsys.Link("/a.txt", "/l"), p9.EPERM)
}

// forwardFile reads forward only: no ReaderAt, no Seeker.
type forwardFile struct{ fs.File }

type forwardFS struct{ fstest.MapFS }

func (f forwardFS) Open(name string) (fs.File, error) {
	file, err := f.MapFS.Open(name)
	if err != nil {
		return nil, err
	}
	return forwardFile{file}, nil
}

func TestIOFSReadsAtAnyOffsetOfAForwardOnlyFile(t *testing.T) {
	fsys := FromIOFS(forwardFS{fstest.MapFS{"f": {Data: []byte("0123456789")}}})
	f, err := fsys.Open("/f", p9.OpenFlags{Read: true})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, f)
	for _, step := range []struct {
		off  int64
		want string
	}{{4, "456"}, {7, "789"}, {0, "012"}, {9, "9"}, {20, ""}} {
		buf := make([]byte, 3)
		n, err := f.ReadAt(buf, step.off)
		if string(buf[:n]) != step.want || (err != nil && !errors.Is(err, io.EOF)) {
			t.Errorf("read at %d: %q, %v; want %q", step.off, buf[:n], err, step.want)
		}
	}
}

// writableFS adds WriteFile, Remove and Rename to a MapFS.
type writableFS struct{ fstest.MapFS }

func (w writableFS) WriteFile(name string, data []byte, perm fs.FileMode) error {
	w.MapFS[name] = &fstest.MapFile{Data: append([]byte(nil), data...), Mode: perm}
	return nil
}

func (w writableFS) Remove(name string) error {
	delete(w.MapFS, name)
	return nil
}

func (w writableFS) Rename(oldname, newname string) error {
	w.MapFS[newname] = w.MapFS[oldname]
	delete(w.MapFS, oldname)
	return nil
}

func TestIOFSWritesThroughWriteFile(t *testing.T) {
	backing := writableFS{fstest.MapFS{"f": {Data: []byte("hello"), Mode: 0o644}}}
	fsys := FromIOFS(backing)

	// Two opens of one file share its content.
	a, err := fsys.Open("/f", p9.OpenFlags{Read: true, Write: true})
	if err != nil {
		t.Fatal(err)
	}
	b, err := fsys.Open("/f", p9.OpenFlags{Write: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.WriteAt([]byte("J"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := b.WriteAt([]byte("!"), 7); err != nil {
		t.Fatal(err)
	}
	if got := string(backing.MapFS["f"].Data); got != "Jello\x00\x00!" {
		t.Errorf("after two writers the file holds %q", got)
	}

	// The open file follows a rename, and outlives its removal without
	// bringing the name back.
	if err := fsys.Rename("/f", "/g"); err != nil {
		t.Fatal(err)
	}
	if err := a.Truncate(2); err != nil {
		t.Fatal(err)
	}
	if got := string(backing.MapFS["g"].Data); got != "Je" || backing.MapFS["f"] != nil {
		t.Errorf("after the rename: g holds %q, f is %v", got, backing.MapFS["f"])
	}
	if err := fsys.Remove("/g", false); err != nil {
		t.Fatal(err)
	}
	if _, err := b.WriteAt([]byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	if backing.MapFS["g"] != nil {
		t.Error("a write to a removed open file made its name again")
	}
	if st, err := b.Stat(); err != nil || st.Size != 2 {
		t.Errorf("stat of the removed open file: %+v, %v", st, err)
	}
	closeNow(t, a)
	closeNow(t, b)

	created, err := fsys.Create("/new", 0o600)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, created)
	_, err = fsys.Create("/new", 0o600)
	wantErrno(t, "create of an existing name", err, p9.EEXIST)
}

func TestIOFSBoundsWhatItHoldsInMemory(t *testing.T) {
	backing := writableFS{fstest.MapFS{}}
	fsys := FromIOFS(backing)
	f, err := fsys.Create("/big", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt([]byte("x"), MaxBufferedBytes)
	wantErrno(t, "a write beyond the bound", err, p9.EFBIG)
	wantErrno(t, "a truncate beyond the bound", f.Truncate(MaxBufferedBytes+1), p9.EFBIG)
	if err := f.Truncate(1 << 20); err != nil {
		t.Fatal(err)
	}
	// The bound is shared by the open files, and given back on close.
	g, err := fsys.Create("/other", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	wantErrno(t, "a second file over the shared bound", g.Truncate(MaxBufferedBytes), p9.EFBIG)
	closeNow(t, f)
	if err := g.Truncate(MaxBufferedBytes - 4096); err != nil {
		t.Errorf("after the first file closed: %v", err)
	}
	closeNow(t, g)
}
