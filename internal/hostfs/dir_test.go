package hostfs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/goccy/go-linux/internal/p9"
)

// openTestDir opens a new host directory as a Dir, closed when the test
// ends, and returns it with the directory's path.
func openTestDir(t *testing.T) (*Dir, string) {
	t.Helper()
	root := t.TempDir()
	dir, err := OpenDir(root)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, dir)
	return dir, root
}

// writeHostFile writes a host file of the directory at root.
func writeHostFile(t *testing.T, root, name, data string, perm fs.FileMode) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, []byte(data), perm); err != nil {
		t.Fatal(err)
	}
	// The umask may have taken bits away.
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
}

// hostContent is the content of a host file of the directory at root.
func hostContent(t *testing.T, root, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestOpenDirOfNoDirectory pins that OpenDir fails for a path that is
// not there or is not a directory.
func TestOpenDirOfNoDirectory(t *testing.T) {
	root := t.TempDir()
	if _, err := OpenDir(filepath.Join(root, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing directory: %v", err)
	}
	writeHostFile(t, root, "file", "x", 0o644)
	if dir, err := OpenDir(filepath.Join(root, "file")); err == nil {
		closeNow(t, dir)
		t.Error("a regular file opened as a directory")
	}
}

// TestDirIOFS pins that the directory reads as an io/fs.FS.
func TestDirIOFS(t *testing.T) {
	dir, root := openTestDir(t)
	writeHostFile(t, root, "a.txt", "alpha", 0o644)
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeHostFile(t, root, "sub/b.txt", "beta", 0o644)
	if err := fstest.TestFS(dir.IOFS(), "a.txt", "sub/b.txt"); err != nil {
		t.Error(err)
	}
}

// TestDirStat pins the attributes the guest sees of a host file, a
// directory and a link: the host's permission bits without the set-id
// bits, its size and modification time, and its identity.
func TestDirStat(t *testing.T) {
	dir, root := openTestDir(t)
	writeHostFile(t, root, "file", "hello", 0o755|fs.ModeSetuid)
	mtime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(root, "file"), mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}

	a, err := dir.Stat("/file")
	if err != nil {
		t.Fatal(err)
	}
	if a.Type != p9.TypeFile || a.Mode != 0o755 || a.Size != 5 || !a.MTime.Equal(mtime) {
		t.Errorf("file: %+v", a)
	}
	if a.Ino == 0 || a.Nlink != 1 {
		t.Errorf("file: inode %d, %d links; want the host's", a.Ino, a.Nlink)
	}
	if a, err := dir.Stat("/sub"); err != nil || a.Type != p9.TypeDir || a.Mode != 0o750 || a.Size != 0 {
		t.Errorf("directory: %+v, %v", a, err)
	}
	if a, err := dir.Stat("/link"); err != nil || a.Type != p9.TypeSymlink || a.Size != 4 {
		t.Errorf("link: %+v, %v", a, err)
	}
	if a, err := dir.Stat("/"); err != nil || a.Type != p9.TypeDir {
		t.Errorf("the root: %+v, %v", a, err)
	}
	if _, err := dir.Stat("/missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing file: %v", err)
	}
}

// TestDirReadDir pins that a directory lists its names with their
// types and identities, and that listing what is no directory fails.
func TestDirReadDir(t *testing.T) {
	dir, root := openTestDir(t)
	writeHostFile(t, root, "file", "x", 0o644)
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	list, err := dir.ReadDir("/")
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(list, func(a, b p9.DirEntry) int { return strings.Compare(a.Name, b.Name) })
	want := []struct {
		name string
		typ  p9.FileType
	}{{"file", p9.TypeFile}, {"link", p9.TypeSymlink}, {"sub", p9.TypeDir}}
	if len(list) != len(want) {
		t.Fatalf("listed %+v", list)
	}
	for i, e := range list {
		a, err := dir.Stat("/" + e.Name)
		if err != nil {
			t.Fatal(err)
		}
		if e.Name != want[i].name || e.Type != want[i].typ || e.Ino != a.Ino || e.Dev != a.Dev {
			t.Errorf("entry %+v, want %s of type %d and inode %d", e, want[i].name, want[i].typ, a.Ino)
		}
	}
	if _, err := dir.ReadDir("/missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing directory: %v", err)
	}
	if _, err := dir.ReadDir("/file"); err == nil {
		t.Error("a regular file listed as a directory")
	}
}

// TestDirOpenFlags pins that a file opens for reading, writing or both,
// optionally cut to nothing first, and that each open does only what
// it was opened for.
func TestDirOpenFlags(t *testing.T) {
	dir, root := openTestDir(t)
	writeHostFile(t, root, "f", "hello", 0o644)

	r, err := dir.Open("/f", p9.OpenFlags{Read: true})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, r)
	buf := make([]byte, 5)
	if n, err := r.ReadAt(buf, 0); n != 5 || string(buf) != "hello" {
		t.Errorf("read: %q, %v", buf[:n], err)
	}
	if _, err := r.WriteAt([]byte("x"), 0); err == nil {
		t.Error("a write through a file opened for reading")
	}

	w, err := dir.Open("/f", p9.OpenFlags{Write: true})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, w)
	if _, err := w.WriteAt([]byte("J"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ReadAt(buf, 0); err == nil {
		t.Error("a read through a file opened for writing")
	}
	if got := hostContent(t, root, "f"); got != "Jello" {
		t.Errorf("after a write the file holds %q", got)
	}

	rw, err := dir.Open("/f", p9.OpenFlags{Read: true, Write: true, Truncate: true})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, rw)
	if a, err := rw.Stat(); err != nil || a.Size != 0 {
		t.Errorf("after an open that truncates: %+v, %v", a, err)
	}
	if _, err := rw.WriteAt([]byte("new"), 0); err != nil {
		t.Fatal(err)
	}
	if n, err := rw.ReadAt(buf, 0); n != 3 || string(buf[:n]) != "new" || !errors.Is(err, io.EOF) {
		t.Errorf("read back: %q, %v", buf[:n], err)
	}

	if _, err := dir.Open("/missing", p9.OpenFlags{Read: true}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("open of a missing file: %v", err)
	}
}

// TestDirFile pins what an open host file does: its size changes, its
// content reaches the host, and it is gone once closed.
func TestDirFile(t *testing.T) {
	dir, root := openTestDir(t)
	f, err := dir.Create("/f", 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if a, err := dir.Stat("/f"); err != nil || a.Mode != 0o600 {
		t.Errorf("created: %+v, %v", a, err)
	}
	if _, err := f.WriteAt([]byte("0123456789"), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(4); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if got := hostContent(t, root, "f"); got != "0123" {
		t.Errorf("the host file holds %q", got)
	}
	if a, err := f.Stat(); err != nil || a.Size != 4 || a.Type != p9.TypeFile {
		t.Errorf("stat: %+v, %v", a, err)
	}
	closeNow(t, f)
	if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("stat of a closed file: %v", err)
	}
	if _, err := dir.Create("/f", 0o600); !errors.Is(err, fs.ErrExist) {
		t.Errorf("create of an existing name: %v", err)
	}
}

// TestDirChanges pins the changes of names: directories, links, hard
// links, renames and removals, each as the host makes it.
func TestDirChanges(t *testing.T) {
	dir, root := openTestDir(t)
	writeHostFile(t, root, "f", "data", 0o644)

	if err := dir.Mkdir("/d", 0o700); err != nil {
		t.Fatal(err)
	}
	if a, err := dir.Stat("/d"); err != nil || a.Type != p9.TypeDir || a.Mode != 0o700 {
		t.Errorf("made directory: %+v, %v", a, err)
	}
	if err := dir.Mkdir("/d", 0o700); !errors.Is(err, fs.ErrExist) {
		t.Errorf("mkdir of an existing name: %v", err)
	}

	if err := dir.Symlink("/l", "d/../f"); err != nil {
		t.Fatal(err)
	}
	if target, err := dir.Readlink("/l"); err != nil || target != "d/../f" {
		t.Errorf("readlink: %q, %v", target, err)
	}
	if _, err := dir.Readlink("/f"); err == nil {
		t.Error("readlink of a regular file")
	}
	// The guest could not name a target that is not UTF-8.
	if err := os.Symlink("\xff", filepath.Join(root, "bad")); err != nil {
		t.Fatal(err)
	}
	_, err := dir.Readlink("/bad")
	wantErrno(t, "readlink of a target that is not UTF-8", err, p9.EILSEQ)

	if err := dir.Link("/f", "/d/hard"); err != nil {
		t.Fatal(err)
	}
	if a, err := dir.Stat("/f"); err != nil || a.Nlink != 2 {
		t.Errorf("after a hard link: %+v, %v", a, err)
	}
	if got := hostContent(t, root, "d/hard"); got != "data" {
		t.Errorf("the hard link holds %q", got)
	}

	if err := dir.Rename("/d/hard", "/moved"); err != nil {
		t.Fatal(err)
	}
	if got := hostContent(t, root, "moved"); got != "data" {
		t.Errorf("the renamed file holds %q", got)
	}
	if err := dir.Rename("/missing", "/other"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("rename of a missing name: %v", err)
	}

	if err := dir.Remove("/d", true); err != nil {
		t.Errorf("rmdir of an empty directory: %v", err)
	}
	if err := dir.Remove("/moved", false); err != nil {
		t.Errorf("unlink: %v", err)
	}
	if err := dir.Remove("/moved", false); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("unlink of a missing name: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "moved")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the host still has the removed file: %v", err)
	}
}

// TestDirSetAttr pins the changes of attributes: a file's size, mode
// and times, and that a link takes none of them for its target.
func TestDirSetAttr(t *testing.T) {
	dir, root := openTestDir(t)
	writeHostFile(t, root, "f", "0123456789", 0o644)
	if err := os.Symlink("f", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	size := uint64(3)
	mode := uint32(0o600)
	atime := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	mtime := time.Date(2002, 2, 2, 0, 0, 0, 0, time.UTC)

	if err := dir.SetAttr("/f", p9.SetAttr{Size: &size, Mode: &mode, ATime: &atime, MTime: &mtime}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(root, "f"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 3 || fi.Mode().Perm() != 0o600 || !fi.ModTime().Equal(mtime) {
		t.Errorf("after the change: size %d, mode %v, mtime %v", fi.Size(), fi.Mode(), fi.ModTime())
	}

	// A change of the access time alone leaves the modification time.
	later := time.Date(2003, 3, 3, 0, 0, 0, 0, time.UTC)
	if err := dir.SetAttr("/f", p9.SetAttr{ATime: &later}); err != nil {
		t.Fatal(err)
	}
	if a, err := dir.Stat("/f"); err != nil || !a.MTime.Equal(mtime) {
		t.Errorf("after a change of the access time: %+v, %v", a, err)
	}

	// A change of the mode alone leaves the times.
	if err := dir.SetAttr("/f", p9.SetAttr{Mode: &mode}); err != nil {
		t.Fatal(err)
	}
	if a, err := dir.Stat("/f"); err != nil || a.Mode != 0o600 || !a.MTime.Equal(mtime) {
		t.Errorf("after a change of the mode: %+v, %v", a, err)
	}

	// The link's target keeps its mode; a link has no size to set.
	other := uint32(0o640)
	if err := dir.SetAttr("/link", p9.SetAttr{Mode: &other}); err != nil {
		t.Errorf("a mode change of a link: %v", err)
	}
	if a, err := dir.Stat("/f"); err != nil || a.Mode != 0o600 {
		t.Errorf("the link's target after a mode change of the link: %+v, %v", a, err)
	}
	wantErrno(t, "a size change of a link", dir.SetAttr("/link", p9.SetAttr{Size: &size}), p9.EINVAL)

	// The host refuses to open a directory for writing.
	if err := dir.SetAttr("/d", p9.SetAttr{Size: &size}); !errors.Is(err, syscall.EISDIR) {
		t.Errorf("a size change of a directory: %v", err)
	}
	if err := dir.SetAttr("/missing", p9.SetAttr{Mode: &mode}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a change of a missing file: %v", err)
	}
}
