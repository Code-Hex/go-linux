package p9_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/goccy/go-linux/internal/hostfs"
	"github.com/goccy/go-linux/internal/p9"
)

// hostFile is the content of a host file below root.
func hostFile(t *testing.T, root, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestLopen pins the opens of a fid: of files, truncating them, of
// directories, and the opens refused: of a name gone or changed from a
// file to a directory on the host since its walk.
func TestLopen(t *testing.T) {
	server, export, root := serveDir(t, false)
	writeFile(t, root, "f", "hello")
	writeFile(t, root, "gone", "x")
	writeFile(t, root, "changed", "x")
	mkdirs(t, root, "d")
	c := connect(t, server)
	c.attach(export)

	c.walk(0, 1, "f")
	if q := fieldsOf(t, c.ok(tLopen, uint32(1), uint32(oRdwr|oTrunc))).qid(); q.typ != 0 {
		t.Errorf("opened file: %+v", q)
	}
	if got := hostFile(t, root, "f"); got != "" {
		t.Errorf("after a truncating open the host file holds %q", got)
	}
	c.fails(p9.EBADF, tLopen, uint32(9), uint32(0))
	c.fails(p9.EPROTO, tLopen, uint32(1))

	c.walk(0, 2, "gone")
	if err := os.Remove(filepath.Join(root, "gone")); err != nil {
		t.Fatal(err)
	}
	c.fails(p9.ENOENT, tLopen, uint32(2), uint32(0))

	c.walk(0, 3, "changed")
	if err := os.Remove(filepath.Join(root, "changed")); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, root, "changed")
	c.fails(p9.ESTALE, tLopen, uint32(3), uint32(0))

	// A directory opens, but does not read or write as a file.
	c.walk(0, 4, "d")
	if q := fieldsOf(t, c.ok(tLopen, uint32(4), uint32(0))).qid(); q.typ != qidDir {
		t.Errorf("opened directory: %+v", q)
	}
	c.fails(p9.EISDIR, tRead, uint32(4), uint64(0), uint32(10))
	c.fails(p9.EISDIR, tWrite, uint32(4), uint64(0), uint32(1), []byte("x"))
}

// TestLopenOfAFileSystemThatCannotChange pins that a file system that
// cannot change refuses an open for writing, though its export is not
// read-only.
func TestLopenOfAFileSystemThatCannotChange(t *testing.T) {
	c := serveFS(t, hostfs.FromIOFS(fstest.MapFS{"f": {Data: []byte("x")}}))
	c.walk(0, 1, "f")
	c.fails(p9.EROFS, tLopen, uint32(1), uint32(oWronly))
	c.ok(tLopen, uint32(1), uint32(0))
}

// TestLcreateOfAnExistingName pins that Tlcreate of a name that exists
// opens the file there, unless it is exclusive or no regular file is
// there.
func TestLcreateOfAnExistingName(t *testing.T) {
	server, export, root := serveDir(t, false)
	writeFile(t, root, "f", "old")
	mkdirs(t, root, "d")
	symlink(t, root, "l", "f")
	c := connect(t, server)
	c.attach(export)

	c.walk(0, 1)
	c.ok(tLcreate, uint32(1), "f", uint32(oRdwr), uint32(0o600), uint32(0))
	c.ok(tWrite, uint32(1), uint64(0), uint32(3), []byte("new"))
	if got := hostFile(t, root, "f"); got != "new" {
		t.Errorf("the host file holds %q", got)
	}
	c.walk(0, 2)
	c.ok(tLcreate, uint32(2), "f", uint32(oWronly|oTrunc), uint32(0o600), uint32(0))
	if got := hostFile(t, root, "f"); got != "" {
		t.Errorf("after a truncating create the host file holds %q", got)
	}

	c.walk(0, 3)
	c.fails(p9.EEXIST, tLcreate, uint32(3), "f", uint32(oRdwr|oExcl), uint32(0o600), uint32(0))
	c.fails(p9.EISDIR, tLcreate, uint32(3), "d", uint32(oRdwr), uint32(0o600), uint32(0))
	c.fails(p9.EEXIST, tLcreate, uint32(3), "l", uint32(oRdwr), uint32(0o600), uint32(0))
	c.walk(0, 4, "d")
	c.walk(4, 5, "..", "l")
	c.fails(p9.ENOTDIR, tLcreate, uint32(5), "x", uint32(oRdwr), uint32(0o600), uint32(0))
	c.fails(p9.EPROTO, tLcreate, uint32(3), "x")
}

// TestReadAndWrite pins reads and writes of open files: large reads,
// and the reads and writes refused, by the server or by the host.
func TestReadAndWrite(t *testing.T) {
	server, export, root := serveDir(t, false)
	content := strings.Repeat("0123456789", 1000)
	writeFile(t, root, "big", content)
	c := connect(t, server)
	c.attach(export)

	c.walk(0, 1, "big")
	c.ok(tLopen, uint32(1), uint32(0))
	if got := c.read(1, 1, 8192); got != content[1:8193] {
		t.Errorf("read %d bytes, want 8192 from offset 1", len(got))
	}
	c.fails(p9.EPROTO, tRead, uint32(1), uint64(0))
	c.fails(p9.EBADF, tWrite, uint32(1), uint64(0), uint32(1), []byte("x"))

	// A fid walked but not opened.
	c.walk(0, 2, "big")
	c.fails(p9.EBADF, tRead, uint32(2), uint64(0), uint32(10))
	c.fails(p9.EBADF, tWrite, uint32(2), uint64(0), uint32(1), []byte("x"))
	c.fails(p9.EBADF, tWrite, uint32(9), uint64(0), uint32(1), []byte("x"))
	c.fails(p9.EPROTO, tWrite, uint32(2), uint64(0))

	c.walk(0, 3, "big")
	c.ok(tLopen, uint32(3), uint32(oWronly))
	c.fails(p9.EBADF, tRead, uint32(3), uint64(0), uint32(10))
	if f := fieldsOf(t, c.ok(tWrite, uint32(3), uint64(0), uint32(2), []byte("ab"))); f.u32() != 2 {
		t.Error("a write did not write its 2 bytes")
	}
	if got := hostFile(t, root, "big"); got[:4] != "ab23" {
		t.Errorf("after the write the host file starts %q", got[:4])
	}
}

// TestFsync pins that a sync of an open file, or of a fid with nothing
// open, is answered.
func TestFsync(t *testing.T) {
	server, export, root := serveDir(t, false)
	writeFile(t, root, "f", "x")
	c := connect(t, server)
	c.attach(export)
	c.walk(0, 1, "f")
	c.ok(tFsync, uint32(1), uint32(0))
	c.ok(tLopen, uint32(1), uint32(oRdwr))
	c.ok(tFsync, uint32(1), uint32(0))
	c.fails(p9.EBADF, tFsync, uint32(9), uint32(0))
}

// TestGetattr pins the attributes the guest gets: the file type in the
// mode, the owner every file shows, link counts, sizes in blocks, and
// the access and change times that default to the modification time;
// for an open file through its handle, after its name is gone.
func TestGetattr(t *testing.T) {
	server, export, root := serveDir(t, false)
	writeFile(t, root, "f", strings.Repeat("x", 1000))
	if err := os.Chmod(filepath.Join(root, "f"), 0o640); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2020, 1, 2, 3, 4, 5, 6000, time.UTC)
	if err := os.Chtimes(filepath.Join(root, "f"), mtime, mtime); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, root, "d")
	symlink(t, root, "l", "f")
	c := connect(t, server)
	c.attach(export)

	c.walk(0, 1, "f")
	a := c.getattr(1)
	if a.valid != 0x7ff || a.qid.typ != 0 || a.mode != 0o100640 || a.uid != p9.DefaultOwner || a.gid != p9.DefaultOwner {
		t.Errorf("file: %+v", a)
	}
	if a.nlink != 1 || a.size != 1000 || a.blockSize != 4096 || a.blocks != 2 {
		t.Errorf("file: %d links, %d bytes, %d blocks of %d", a.nlink, a.size, a.blocks, a.blockSize)
	}
	if !a.mtime.Equal(mtime) || !a.atime.Equal(mtime) || !a.ctime.Equal(mtime) {
		t.Errorf("file times: %v, %v, %v; want %v", a.atime, a.mtime, a.ctime, mtime)
	}
	c.walk(0, 2, "d")
	if a := c.getattr(2); a.mode&0o170000 != 0o040000 || a.qid.typ != qidDir || a.nlink < 2 {
		t.Errorf("directory: %+v", a)
	}
	c.walk(0, 3, "l")
	if a := c.getattr(3); a.mode&0o170000 != 0o120000 || a.qid.typ != qidSymlink {
		t.Errorf("link: %+v", a)
	}

	c.ok(tLopen, uint32(1), uint32(0))
	if err := os.Remove(filepath.Join(root, "f")); err != nil {
		t.Fatal(err)
	}
	if a := c.getattr(1); a.size != 1000 {
		t.Errorf("an open file whose name is gone: %+v", a)
	}
	c.walk(0, 4, "l")
	if err := os.Remove(filepath.Join(root, "l")); err != nil {
		t.Fatal(err)
	}
	c.fails(p9.ENOENT, tGetattr, uint32(4), uint64(0))
}

// TestGetattrOfFilesWithoutLinkCounts pins the link counts the guest
// gets from a file system that has none: 1 for a file, 2 for a
// directory.
func TestGetattrOfFilesWithoutLinkCounts(t *testing.T) {
	c := serveFS(t, hostfs.FromIOFS(fstest.MapFS{"d/f": {Data: []byte("x")}}))
	c.walk(0, 1, "d")
	c.walk(0, 2, "d", "f")
	if d, f := c.getattr(1), c.getattr(2); d.nlink != 2 || f.nlink != 1 {
		t.Errorf("a directory has %d links, a file %d", d.nlink, f.nlink)
	}
}

// TestSetattr pins the changes of attributes: mode, size and times as
// given or as now, the owner ignored, and the size of an open file set
// through its handle, after its name is gone.
func TestSetattr(t *testing.T) {
	server, export, root := serveDir(t, false)
	writeFile(t, root, "f", "0123456789")
	writeFile(t, root, "g", "0123456789")
	writeFile(t, root, "h", "0123456789")
	c := connect(t, server)
	c.attach(export)
	c.walk(0, 1, "f")
	atime := time.Unix(1000000000, 0)
	mtime := time.Unix(1100000000, 500)

	all := uint32(setMode | setUID | setGID | setSize | setATime | setATimeSet | setMTime | setMTimeSet)
	c.ok(tSetattr, setattr(1, all, 0o170600, 4, atime, mtime)...)
	fi, err := os.Stat(filepath.Join(root, "f"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 4 || fi.Mode().Perm() != 0o600 || !fi.ModTime().Equal(mtime) {
		t.Errorf("after the change: %d bytes, mode %v, mtime %v", fi.Size(), fi.Mode(), fi.ModTime())
	}

	// The owner alone is no change.
	c.ok(tSetattr, setattr(1, setUID|setGID, 0, 0, time.Time{}, time.Time{})...)
	// Times as now. The host may store times coarser than the clock.
	before := time.Now().Add(-time.Second)
	c.ok(tSetattr, setattr(1, setATime|setMTime, 0, 0, time.Time{}, time.Time{})...)
	after := time.Now().Add(time.Second)
	if fi, err := os.Stat(filepath.Join(root, "f")); err != nil || fi.ModTime().Before(before) || fi.ModTime().After(after) {
		t.Errorf("after setting the times to now: %v, %v", fi.ModTime(), err)
	}

	// The size of an open file whose name is gone.
	c.walk(0, 2, "g")
	c.ok(tLopen, uint32(2), uint32(oRdwr))
	if err := os.Remove(filepath.Join(root, "g")); err != nil {
		t.Fatal(err)
	}
	c.ok(tSetattr, setattr(2, setSize, 0, 3, time.Time{}, time.Time{})...)
	if a := c.getattr(2); a.size != 3 {
		t.Errorf("an open file whose name is gone has %d bytes", a.size)
	}
	// The size of an open file through its handle, its mode by name.
	c.walk(0, 3, "h")
	c.ok(tLopen, uint32(3), uint32(oRdwr))
	c.ok(tSetattr, setattr(3, setSize|setMode, 0o640, 2, time.Time{}, time.Time{})...)
	if fi, err := os.Stat(filepath.Join(root, "h")); err != nil || fi.Size() != 2 || fi.Mode().Perm() != 0o640 {
		t.Errorf("after the change of an open file: %v, %v", fi, err)
	}
	// A handle open for reading only cannot set the size.
	c.walk(0, 4, "h")
	c.ok(tLopen, uint32(4), uint32(0))
	c.failsWithSomeErrno(tSetattr, setattr(4, setSize, 0, 1, time.Time{}, time.Time{})...)

	c.fails(p9.EBADF, tSetattr, setattr(9, setMode, 0o600, 0, time.Time{}, time.Time{})...)
	c.fails(p9.EPROTO, tSetattr, uint32(1), uint32(setMode))
}
