package hostfs

import (
	"errors"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/goccy/go-linux/internal/p9"
)

// memFS is a MapFS with every method that makes FromIOFS writable. Each
// changes the map as a file system changes its files and fails as one
// fails; and the file system refuses every change of the name refused,
// as a host refuses a file it does not let be changed.
type memFS struct {
	fstest.MapFS
	refused string
}

func newMemFS(files fstest.MapFS) *memFS { return &memFS{MapFS: files} }

// Lstat is MapFS's, except that a path through a regular file is no
// directory, as on a host.
func (m *memFS) Lstat(name string) (fs.FileInfo, error) {
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		if f := m.MapFS[dir]; f != nil && f.Mode.IsRegular() {
			return nil, &fs.PathError{Op: "lstat", Path: name, Err: p9.ENOTDIR}
		}
	}
	return m.MapFS.Lstat(name)
}

// change reports whether name may be changed, and how not.
func (m *memFS) change(op, name string) error {
	if name == m.refused {
		return &fs.PathError{Op: op, Path: name, Err: fs.ErrPermission}
	}
	if dir := path.Dir(name); dir != "." {
		fi, err := m.Lstat(dir)
		if err != nil {
			return &fs.PathError{Op: op, Path: name, Err: err}
		}
		if !fi.IsDir() {
			return &fs.PathError{Op: op, Path: name, Err: p9.ENOTDIR}
		}
	}
	return nil
}

// exists reports whether name is there.
func (m *memFS) exists(name string) bool {
	_, err := m.Lstat(name)
	return err == nil
}

func (m *memFS) WriteFile(name string, data []byte, perm fs.FileMode) error {
	if err := m.change("write", name); err != nil {
		return err
	}
	m.MapFS[name] = &fstest.MapFile{Data: slices.Clone(data), Mode: perm, ModTime: time.Now()}
	return nil
}

func (m *memFS) Mkdir(name string, perm fs.FileMode) error {
	if err := m.change("mkdir", name); err != nil {
		return err
	}
	if m.exists(name) {
		return &fs.PathError{Op: "mkdir", Path: name, Err: fs.ErrExist}
	}
	m.MapFS[name] = &fstest.MapFile{Mode: fs.ModeDir | perm}
	return nil
}

func (m *memFS) Remove(name string) error {
	if err := m.change("remove", name); err != nil {
		return err
	}
	if !m.exists(name) {
		return &fs.PathError{Op: "remove", Path: name, Err: fs.ErrNotExist}
	}
	for other := range m.MapFS {
		if strings.HasPrefix(other, name+"/") {
			return &fs.PathError{Op: "remove", Path: name, Err: p9.ENOTEMPTY}
		}
	}
	delete(m.MapFS, name)
	return nil
}

func (m *memFS) Rename(oldname, newname string) error {
	if err := m.change("rename", newname); err != nil {
		return err
	}
	if !m.exists(oldname) {
		return &fs.PathError{Op: "rename", Path: oldname, Err: fs.ErrNotExist}
	}
	for name, f := range m.MapFS {
		if name == oldname || strings.HasPrefix(name, oldname+"/") {
			delete(m.MapFS, name)
			m.MapFS[newname+name[len(oldname):]] = f
		}
	}
	return nil
}

func (m *memFS) Symlink(oldname, newname string) error {
	if err := m.change("symlink", newname); err != nil {
		return err
	}
	m.MapFS[newname] = &fstest.MapFile{Data: []byte(oldname), Mode: fs.ModeSymlink | 0o777}
	return nil
}

func (m *memFS) Link(oldname, newname string) error {
	if err := m.change("link", newname); err != nil {
		return err
	}
	f := m.MapFS[oldname]
	if f == nil {
		return &fs.PathError{Op: "link", Path: oldname, Err: fs.ErrNotExist}
	}
	m.MapFS[newname] = f
	return nil
}

func (m *memFS) Chmod(name string, mode fs.FileMode) error {
	if err := m.change("chmod", name); err != nil {
		return err
	}
	f := m.MapFS[name]
	if f == nil {
		return &fs.PathError{Op: "chmod", Path: name, Err: fs.ErrNotExist}
	}
	f.Mode = f.Mode.Type() | mode.Perm()
	return nil
}

// Chtimes keeps the modification time only; a zero time is left as it
// is, as os.Chtimes leaves it.
func (m *memFS) Chtimes(name string, _, mtime time.Time) error {
	if err := m.change("chtimes", name); err != nil {
		return err
	}
	f := m.MapFS[name]
	if f == nil {
		return &fs.PathError{Op: "chtimes", Path: name, Err: fs.ErrNotExist}
	}
	if !mtime.IsZero() {
		f.ModTime = mtime
	}
	return nil
}

// content is the content of the file at name in m, or "" with false
// when there is none.
func (m *memFS) content(name string) (string, bool) {
	f := m.MapFS[name]
	if f == nil {
		return "", false
	}
	return string(f.Data), true
}

// TestIOFSStat pins the attributes the guest sees of the files of an
// io/fs.FS: their permission bits without the set-id bits, sizes and
// times, links as links, and no identity of the host's, from which the
// server derives one of its own.
func TestIOFSStat(t *testing.T) {
	mtime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	fsys := FromIOFS(fstest.MapFS{
		"f":   {Data: []byte("hello"), Mode: 0o640 | fs.ModeSetgid, ModTime: mtime},
		"d/x": {Data: []byte("x")},
		"l":   {Data: []byte("f"), Mode: fs.ModeSymlink | 0o777},
	})
	a, err := fsys.Stat("/f")
	if err != nil {
		t.Fatal(err)
	}
	if a.Type != p9.TypeFile || a.Mode != 0o640 || a.Size != 5 || !a.MTime.Equal(mtime) {
		t.Errorf("file: %+v", a)
	}
	if a.Ino != 0 || a.Dev != 0 || a.Nlink != 0 {
		t.Errorf("file: inode %d, device %d, %d links; want none", a.Ino, a.Dev, a.Nlink)
	}
	if a, err := fsys.Stat("/d"); err != nil || a.Type != p9.TypeDir || a.Size != 0 {
		t.Errorf("directory: %+v, %v", a, err)
	}
	if a, err := fsys.Stat("/l"); err != nil || a.Type != p9.TypeSymlink {
		t.Errorf("link: %+v, %v", a, err)
	}
	if _, err := fsys.Stat("/missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing file: %v", err)
	}
	if s, err := fsys.StatFS(); err != nil || s != (p9.StatFS{}) {
		t.Errorf("the space of an io/fs.FS: %+v, %v; want unknown", s, err)
	}
}

// goneEntry is a directory entry whose file went away after the
// directory was read: an os.DirEntry's Info then fails so.
type goneEntry struct{}

func (goneEntry) Name() string      { return "gone" }
func (goneEntry) IsDir() bool       { return false }
func (goneEntry) Type() fs.FileMode { return 0 }
func (goneEntry) Info() (fs.FileInfo, error) {
	return nil, &fs.PathError{Op: "lstat", Path: "gone", Err: fs.ErrNotExist}
}

// vanishingFS lists a file that is gone by the time it is looked at.
type vanishingFS struct{ fstest.MapFS }

func (v vanishingFS) ReadDir(name string) ([]fs.DirEntry, error) {
	list, err := v.MapFS.ReadDir(name)
	if err != nil {
		return nil, err
	}
	return append(list, goneEntry{}), nil
}

// TestIOFSReadDir pins that a directory lists its names with their
// types, leaving out the names the guest could not name and the files
// that went away while it was read.
func TestIOFSReadDir(t *testing.T) {
	fsys := FromIOFS(vanishingFS{fstest.MapFS{
		"b":    {Data: []byte("b")},
		"a/x":  {Data: []byte("x")},
		"l":    {Data: []byte("b"), Mode: fs.ModeSymlink | 0o777},
		"\xff": {Data: []byte("not UTF-8")},
	}})
	list, err := fsys.ReadDir("/")
	if err != nil {
		t.Fatal(err)
	}
	want := []p9.DirEntry{{Name: "a", Type: p9.TypeDir}, {Name: "b", Type: p9.TypeFile}, {Name: "l", Type: p9.TypeSymlink}}
	if !slices.Equal(list, want) {
		t.Errorf("listed %+v, want %+v", list, want)
	}
	if _, err := fsys.ReadDir("/missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing directory: %v", err)
	}
}

// TestIOFSReadlink pins that links read as their targets, and that a
// target the guest could not name is refused.
func TestIOFSReadlink(t *testing.T) {
	fsys := FromIOFS(fstest.MapFS{
		"f":   {Data: []byte("x")},
		"l":   {Data: []byte("d/f"), Mode: fs.ModeSymlink | 0o777},
		"bad": {Data: []byte("\xff"), Mode: fs.ModeSymlink | 0o777},
	})
	if target, err := fsys.Readlink("/l"); err != nil || target != "d/f" {
		t.Errorf("readlink: %q, %v", target, err)
	}
	_, err := fsys.Readlink("/bad")
	wantErrno(t, "readlink of a target that is not UTF-8", err, p9.EILSEQ)
	if _, err := fsys.Readlink("/f"); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("readlink of a regular file: %v", err)
	}
}

// TestIOFSFileOpenForReading pins what a file open for reading does: it
// reads, tells its attributes, and refuses to change.
func TestIOFSFileOpenForReading(t *testing.T) {
	fsys := FromIOFS(fstest.MapFS{"f": {Data: []byte("hello"), Mode: 0o644}})
	if _, err := fsys.Open("/missing", p9.OpenFlags{Read: true}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("open of a missing file: %v", err)
	}
	f, err := fsys.Open("/f", p9.OpenFlags{Read: true})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, f)
	if a, err := f.Stat(); err != nil || a.Type != p9.TypeFile || a.Size != 5 || a.Mode != 0o644 {
		t.Errorf("stat: %+v, %v", a, err)
	}
	if _, err := f.WriteAt([]byte("x"), 0); !errors.Is(err, p9.EBADF) {
		t.Errorf("write: %v, want EBADF", err)
	}
	if err := f.Truncate(0); !errors.Is(err, p9.EBADF) {
		t.Errorf("truncate: %v, want EBADF", err)
	}
	if err := f.Sync(); err != nil {
		t.Errorf("sync: %v", err)
	}
}

// seekFile reads forward and seeks, but has no ReadAt.
type seekFile struct{ fs.File }

func (f seekFile) Seek(offset int64, whence int) (int64, error) {
	return f.File.(io.Seeker).Seek(offset, whence)
}

type seekFS struct{ fstest.MapFS }

func (s seekFS) Open(name string) (fs.File, error) {
	f, err := s.MapFS.Open(name)
	if err != nil {
		return nil, err
	}
	return seekFile{f}, nil
}

// TestIOFSReadsAtAnyOffsetOfASeekableFile pins that a file without
// ReadAt is read at an offset by seeking to it; an offset past the end,
// which MapFS's Seek refuses, reads as the end does.
func TestIOFSReadsAtAnyOffsetOfASeekableFile(t *testing.T) {
	fsys := FromIOFS(seekFS{fstest.MapFS{"f": {Data: []byte("0123456789")}}})
	f, err := fsys.Open("/f", p9.OpenFlags{Read: true})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, f)
	for _, step := range []struct {
		off  int64
		want string
	}{{4, "456"}, {0, "012"}, {8, "89"}, {10, ""}, {11, ""}, {1 << 20, ""}} {
		buf := make([]byte, 3)
		n, err := f.ReadAt(buf, step.off)
		if string(buf[:n]) != step.want || (err != nil && !errors.Is(err, io.EOF)) {
			t.Errorf("read at %d: %q, %v; want %q", step.off, buf[:n], err, step.want)
		}
	}
	if _, err := f.ReadAt(make([]byte, 3), -1); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("read before the start: %v", err)
	}
}

// TestIOFSForwardOnlyFileGoneFromItsName pins that a forward-only file
// whose name went away still reads on forward, and fails to go back,
// which takes opening the name again.
func TestIOFSForwardOnlyFileGoneFromItsName(t *testing.T) {
	files := fstest.MapFS{"f": {Data: []byte("0123456789")}}
	fsys := FromIOFS(forwardFS{files})
	f, err := fsys.Open("/f", p9.OpenFlags{Read: true})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, f)
	buf := make([]byte, 2)
	if n, err := f.ReadAt(buf, 4); n != 2 || err != nil || string(buf) != "45" {
		t.Errorf("read at 4: %q, %v", buf[:n], err)
	}
	delete(files, "f")
	if n, err := f.ReadAt(buf, 7); n != 2 || err != nil || string(buf) != "78" {
		t.Errorf("read on at 7: %q, %v", buf[:n], err)
	}
	if _, err := f.ReadAt(buf, 0); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("read back at 0: %v", err)
	}
}

// TestIOFSFileOpenForWriting pins the opens of a file for writing: what
// cannot be opened, and that an open that truncates empties the file
// for every open of it, or leaves nothing behind when the file system
// refuses.
func TestIOFSFileOpenForWriting(t *testing.T) {
	backing := newMemFS(fstest.MapFS{
		"f":   {Data: []byte("hello"), Mode: 0o644},
		"d/x": {Data: []byte("x")},
	})
	fsys := FromIOFS(backing)
	if _, err := fsys.Open("/missing", p9.OpenFlags{Write: true}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("open of a missing file: %v", err)
	}
	_, err := fsys.Open("/d", p9.OpenFlags{Write: true})
	wantErrno(t, "open of a directory for writing", err, p9.EPERM)

	backing.refused = "f"
	if _, err := fsys.Open("/f", p9.OpenFlags{Write: true, Truncate: true}); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("a truncating open the file system refuses: %v", err)
	}
	backing.refused = ""
	a, err := fsys.Open("/f", p9.OpenFlags{Read: true, Write: true})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, a)
	buf := make([]byte, 5)
	if n, err := a.ReadAt(buf, 0); n != 5 || string(buf) != "hello" {
		t.Errorf("after a refused truncation the file reads %q, %v", buf[:n], err)
	}

	b, err := fsys.Open("/f", p9.OpenFlags{Write: true, Truncate: true})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, b)
	if got, _ := backing.content("f"); got != "" {
		t.Errorf("after a truncating open the file holds %q", got)
	}
	if n, err := a.ReadAt(buf, 0); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("another open of the truncated file reads %q, %v", buf[:n], err)
	}
}

// largeFS is a memFS whose files all have the size large by their Stat,
// without taking the memory, and whose file unreadable can be seen but
// not read.
type largeFS struct {
	*memFS
	large      int64
	unreadable string
}

type sizedInfo struct {
	fs.FileInfo
	size int64
}

func (i sizedInfo) Size() int64 { return i.size }

func (l largeFS) Stat(name string) (fs.FileInfo, error) {
	fi, err := l.memFS.Stat(name)
	if err != nil {
		return nil, err
	}
	return sizedInfo{fi, l.large}, nil
}

func (l largeFS) ReadFile(name string) ([]byte, error) {
	if name == l.unreadable {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	return l.memFS.ReadFile(name)
}

// TestIOFSBoundsTheFilesItOpens pins that a file larger than the bound
// of the content held in memory is not opened for writing, and that an
// open that fails to read the file gives back what it took of the
// bound.
func TestIOFSBoundsTheFilesItOpens(t *testing.T) {
	backing := newMemFS(fstest.MapFS{"f": {Data: []byte("hello"), Mode: 0o644}})
	_, err := FromIOFS(largeFS{memFS: backing, large: MaxBufferedBytes + 1}).Open("/f", p9.OpenFlags{Write: true})
	wantErrno(t, "open of a file over the bound", err, p9.EFBIG)

	// The file takes the whole bound; if the failed open kept it, the
	// second would fail for the bound.
	fsys := FromIOFS(largeFS{memFS: backing, large: MaxBufferedBytes, unreadable: "f"})
	for range 2 {
		if _, err := fsys.Open("/f", p9.OpenFlags{Write: true}); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("open of an unreadable file: %v", err)
		}
	}
}

// TestIOFSCreate pins that a new file is made empty with its mode, and
// that a create the file system refuses fails.
func TestIOFSCreate(t *testing.T) {
	backing := newMemFS(fstest.MapFS{"f": {Data: []byte("x")}})
	fsys := FromIOFS(backing)
	f, err := fsys.Create("/new", 0o600|0o4000)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, f)
	if nf := backing.MapFS["new"]; nf == nil || len(nf.Data) != 0 || nf.Mode != 0o600 {
		t.Errorf("created %+v", nf)
	}
	if _, err := fsys.Create("/f/new", 0o600); !errors.Is(err, p9.ENOTDIR) {
		t.Errorf("create below a regular file: %v", err)
	}
	backing.refused = "refused"
	if _, err := fsys.Create("/refused", 0o600); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("a create the file system refuses: %v", err)
	}
	if _, ok := backing.content("refused"); ok {
		t.Error("a refused create made the file")
	}
}

// TestIOFSChanges pins the changes of names through the file system's
// methods, and the errors of the changes it refuses.
func TestIOFSChanges(t *testing.T) {
	backing := newMemFS(fstest.MapFS{"f": {Data: []byte("data"), Mode: 0o644}})
	fsys := FromIOFS(backing)

	if err := fsys.Mkdir("/d", 0o750|0o1000); err != nil {
		t.Fatal(err)
	}
	if a, err := fsys.Stat("/d"); err != nil || a.Type != p9.TypeDir || a.Mode != 0o750 {
		t.Errorf("made directory: %+v, %v", a, err)
	}
	if err := fsys.Mkdir("/d", 0o750); !errors.Is(err, fs.ErrExist) {
		t.Errorf("mkdir of an existing name: %v", err)
	}

	if err := fsys.Symlink("/l", "f"); err != nil {
		t.Fatal(err)
	}
	if target, err := fsys.Readlink("/l"); err != nil || target != "f" {
		t.Errorf("the made link: %q, %v", target, err)
	}

	if err := fsys.Link("/f", "/d/hard"); err != nil {
		t.Fatal(err)
	}
	if got, _ := backing.content("d/hard"); got != "data" {
		t.Errorf("the hard link holds %q", got)
	}

	if err := fsys.Rename("/missing", "/x"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("rename of a missing name: %v", err)
	}

	if err := fsys.Remove("/missing", false); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("remove of a missing name: %v", err)
	}
	wantErrno(t, "unlink of a directory", fsys.Remove("/d", false), p9.EISDIR)
	wantErrno(t, "rmdir of a file", fsys.Remove("/f", true), p9.ENOTDIR)
	wantErrno(t, "rmdir of a directory that is not empty", fsys.Remove("/d", true), p9.ENOTEMPTY)
	if err := fsys.Remove("/l", false); err != nil {
		t.Errorf("unlink of a link: %v", err)
	}
	if _, ok := backing.content("l"); ok {
		t.Error("the removed link is still there")
	}
}

// TestIOFSOpenFilesFollowARenamedDirectory pins that the files open for
// writing below a directory follow it when it is renamed.
func TestIOFSOpenFilesFollowARenamedDirectory(t *testing.T) {
	backing := newMemFS(fstest.MapFS{
		"d":   {Mode: fs.ModeDir | 0o755},
		"d/f": {Data: []byte("old"), Mode: 0o644},
	})
	fsys := FromIOFS(backing)
	f, err := fsys.Open("/d/f", p9.OpenFlags{Write: true})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, f)
	if err := fsys.Rename("/d", "/e"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("new"), 0); err != nil {
		t.Fatal(err)
	}
	if got, _ := backing.content("e/f"); got != "new" {
		t.Errorf("the renamed file holds %q", got)
	}
	if _, ok := backing.content("d/f"); ok {
		t.Error("a write made the old name again")
	}
}

// TestIOFSSetAttr pins the changes of attributes: a file's size, mode
// and times through the file system's methods, links taking none of
// them for their targets, and the changes it refuses.
func TestIOFSSetAttr(t *testing.T) {
	backing := newMemFS(fstest.MapFS{
		"f":   {Data: []byte("0123456789"), Mode: 0o644},
		"l":   {Data: []byte("f"), Mode: fs.ModeSymlink | 0o777},
		"d/x": {Data: []byte("x")},
	})
	fsys := FromIOFS(backing)
	size := uint64(3)
	mode := uint32(0o600)
	atime := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	mtime := time.Date(2002, 2, 2, 0, 0, 0, 0, time.UTC)

	if err := fsys.SetAttr("/f", p9.SetAttr{Size: &size, Mode: &mode, ATime: &atime, MTime: &mtime}); err != nil {
		t.Fatal(err)
	}
	if f := backing.MapFS["f"]; string(f.Data) != "012" || f.Mode != 0o600 || !f.ModTime.Equal(mtime) {
		t.Errorf("after the change: %q, mode %v, mtime %v", f.Data, f.Mode, f.ModTime)
	}
	// A change of the access time alone leaves the modification time.
	if err := fsys.SetAttr("/f", p9.SetAttr{ATime: &atime}); err != nil {
		t.Fatal(err)
	}
	if f := backing.MapFS["f"]; !f.ModTime.Equal(mtime) {
		t.Errorf("after a change of the access time the mtime is %v", f.ModTime)
	}

	other := uint32(0o640)
	if err := fsys.SetAttr("/l", p9.SetAttr{Mode: &other}); err != nil {
		t.Errorf("a mode change of a link: %v", err)
	}
	if f := backing.MapFS["f"]; f.Mode != 0o600 {
		t.Errorf("the link's target after a mode change of the link: mode %v", f.Mode)
	}
	wantErrno(t, "a size change of a link", fsys.SetAttr("/l", p9.SetAttr{Size: &size}), p9.EINVAL)
	wantErrno(t, "a size change of a directory", fsys.SetAttr("/d", p9.SetAttr{Size: &size}), p9.EPERM)
	tooLarge := uint64(MaxBufferedBytes + 1)
	wantErrno(t, "a size over the bound", fsys.SetAttr("/f", p9.SetAttr{Size: &tooLarge}), p9.EFBIG)
	if err := fsys.SetAttr("/missing", p9.SetAttr{Mode: &mode}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a change of a missing file: %v", err)
	}
	backing.refused = "f"
	if err := fsys.SetAttr("/f", p9.SetAttr{Mode: &other}); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("a mode change the file system refuses: %v", err)
	}
}

// TestIOFSSetAttrWithoutMethods pins that a change of mode or times of
// a file system without the methods for them is accepted and changes
// nothing, as on file systems that store neither.
func TestIOFSSetAttrWithoutMethods(t *testing.T) {
	mtime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	backing := writableFS{fstest.MapFS{"f": {Data: []byte("x"), Mode: 0o644, ModTime: mtime}}}
	fsys := FromIOFS(backing)
	mode := uint32(0o600)
	later := mtime.Add(time.Hour)
	if err := fsys.SetAttr("/f", p9.SetAttr{Mode: &mode, MTime: &later}); err != nil {
		t.Fatal(err)
	}
	if f := backing.MapFS["f"]; f.Mode != 0o644 || !f.ModTime.Equal(mtime) {
		t.Errorf("after the change: mode %v, mtime %v", f.Mode, f.ModTime)
	}
}

// TestIOFSFileOpenForWritingKeepsItsContent pins what a file open for
// writing does with its content: reads end at its end, a write before
// the start is refused, a grown file is zero-filled even over what a
// truncation cut off, and a write the file system refuses fails.
func TestIOFSFileOpenForWritingKeepsItsContent(t *testing.T) {
	backing := newMemFS(fstest.MapFS{"f": {Mode: 0o644}})
	fsys := FromIOFS(backing)
	f, err := fsys.Open("/f", p9.OpenFlags{Read: true, Write: true})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, f)

	if _, err := f.WriteAt([]byte("abcdef"), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(2); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("z"), 4); err != nil {
		t.Fatal(err)
	}
	if got, _ := backing.content("f"); got != "ab\x00\x00z" {
		t.Errorf("the file holds %q", got)
	}
	if a, err := f.Stat(); err != nil || a.Size != 5 || a.Mode != 0o644 || a.Type != p9.TypeFile {
		t.Errorf("stat: %+v, %v", a, err)
	}
	buf := make([]byte, 8)
	if n, err := f.ReadAt(buf, 5); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("read at the end: %q, %v", buf[:n], err)
	}
	if n, err := f.ReadAt(buf, -1); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("read before the start: %q, %v", buf[:n], err)
	}
	_, err = f.WriteAt([]byte("x"), -1)
	wantErrno(t, "write before the start", err, p9.EINVAL)
	if err := f.Sync(); err != nil {
		t.Errorf("sync: %v", err)
	}

	backing.refused = "f"
	if _, err := f.WriteAt([]byte("y"), 0); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("a write the file system refuses: %v", err)
	}
	backing.refused = ""

	// Gone from the file system behind the server's back, the file
	// cannot tell its attributes.
	delete(backing.MapFS, "f")
	if _, err := f.Stat(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stat of a file gone from its file system: %v", err)
	}
}

// closeFailsOnceFS hands out files that only read forward and whose
// first Close fails while it closes the file, as an *os.File's may.
type closeFailsOnceFS struct {
	fstest.MapFS
	closes int
}

type closeFailsOnceFile struct {
	fs.File
	fsys   *closeFailsOnceFS
	closed bool
}

func (f *closeFailsOnceFile) Read(p []byte) (int, error) {
	if f.closed {
		return 0, fs.ErrClosed
	}
	return f.File.Read(p)
}

func (f *closeFailsOnceFile) Close() error {
	if f.closed {
		return fs.ErrClosed
	}
	f.closed = true
	if f.fsys.closes++; f.fsys.closes == 1 {
		return errors.New("a close that fails once")
	}
	return nil
}

func (s *closeFailsOnceFS) Open(name string) (fs.File, error) {
	f, err := s.MapFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &closeFailsOnceFile{File: f, fsys: s}, nil
}

// A forward-only file read again from its start opens its name again:
// the old handle is done with, and the reads go on through the new one
// whatever the old one's close says.
func TestIOFSForwardOnlyFileOutlivesAFailedClose(t *testing.T) {
	fsys := FromIOFS(&closeFailsOnceFS{MapFS: fstest.MapFS{"f": {Data: []byte("0123456789abcdef")}}})
	f, err := fsys.Open("/f", p9.OpenFlags{Read: true})
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	for _, step := range []struct {
		off  int64
		want string
	}{{8, "89ab"}, {0, "0123"}, {0, "0123"}, {12, "cdef"}} {
		if n, err := f.ReadAt(buf, step.off); err != nil || string(buf[:n]) != step.want {
			t.Errorf("read at %d: %q, %v; want %q", step.off, buf[:n], err, step.want)
		}
	}
	if err := f.Close(); err != nil {
		t.Errorf("the close of the handle in use: %v", err)
	}
}
