package p9_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/goccy/go-linux/internal/hostfs"
	"github.com/goccy/go-linux/internal/p9"
)

// hostTarget is the target of a host link below root.
func hostTarget(t *testing.T, root, name string) string {
	t.Helper()
	target, err := os.Readlink(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	return target
}

// hostGone reports a host name below root that is still there.
func hostGone(t *testing.T, root, name string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(root, name)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s is still on the host: %v", name, err)
	}
}

// TestWalk pins the walks of names: down and back up through "..",
// links as links, a walk that stops partway binding no fid, and the
// walks refused.
func TestWalk(t *testing.T) {
	server, export, root := serveDir(t, false)
	mkdirs(t, root, "a/b")
	writeFile(t, root, "a/f", "x")
	symlink(t, root, "a/l", "f")
	c := connect(t, server)
	c.attach(export)

	qids := c.walk(0, 1, "a", "b", "..", "f")
	if len(qids) != 4 || qids[0].typ != qidDir || qids[1].typ != qidDir || qids[3].typ != 0 {
		t.Fatalf("walked %+v", qids)
	}
	if qids[2] != qids[0] {
		t.Errorf("a/b/.. is %+v, a is %+v", qids[2], qids[0])
	}
	if q := c.walk(0, 2, "a", "l"); q[1].typ != qidSymlink {
		t.Errorf("a link walked as %+v", q[1])
	}

	f := fieldsOf(t, c.ok(tWalk, uint32(0), uint32(3), uint16(3), "a", "missing", "f"))
	if n := f.u16(); n != 1 {
		t.Errorf("a walk that stops at its second name walked %d", n)
	}
	c.fails(p9.EBADF, tGetattr, uint32(3), uint64(0))

	c.walk(0, 4, "a", "f")
	c.fails(p9.ENOTDIR, tWalk, uint32(4), uint32(5), uint16(1), "x")
	c.fails(p9.ENAMETOOLONG, tWalk, uint32(0), uint32(5), uint16(1), strings.Repeat("n", 256))
	c.fails(p9.EBADF, tWalk, uint32(9), uint32(5), uint16(0))
}

// TestQidsOfFilesWithoutInodes pins the qids of a file system that has
// no inode numbers: made from the path, the same for a path each time,
// different for different paths, and with a version that is never 0
// (which would tell the guest not to cache the file).
func TestQidsOfFilesWithoutInodes(t *testing.T) {
	c := serveFS(t, hostfs.FromIOFS(fstest.MapFS{
		"d/f":   {Data: []byte("x")},
		"g":     {Data: []byte("y")},
		"epoch": {ModTime: time.Unix(0, 0)},
	}))
	first, again, other := c.walk(0, 1, "d", "f"), c.walk(0, 2, "d", "f"), c.walk(0, 3, "g")
	if first[1].path != again[1].path || first[1].path == other[0].path || first[0].path == first[1].path {
		t.Errorf("qids: d/f %+v and again %+v, g %+v, d %+v", first[1], again[1], other[0], first[0])
	}
	if first[1].path&(1<<63) == 0 {
		t.Errorf("a qid made from a path is %#x, want the top bit set", first[1].path)
	}
	c.walk(0, 4, "epoch")
	if a := c.getattr(4); a.qid.version == 0 {
		t.Errorf("an empty file of time 0 has qid version 0")
	}
}

// TestMkdirAndSymlink pins the making of directories and links, and the
// ones refused.
func TestMkdirAndSymlink(t *testing.T) {
	server, export, root := serveDir(t, false)
	writeFile(t, root, "f", "x")
	c := connect(t, server)
	c.attach(export)

	if q := fieldsOf(t, c.ok(tMkdir, uint32(0), "d", uint32(0o750), uint32(0))).qid(); q.typ != qidDir {
		t.Errorf("made directory: %+v", q)
	}
	// The host may take bits away (its umask), but no more.
	fi, err := os.Stat(filepath.Join(root, "d"))
	if err != nil || !fi.IsDir() || fi.Mode().Perm()&^0o750 != 0 || fi.Mode().Perm()&0o700 != 0o700 {
		t.Errorf("the host directory: %v, %v", fi, err)
	}
	c.fails(p9.EEXIST, tMkdir, uint32(0), "d", uint32(0o750), uint32(0))
	c.fails(p9.EPROTO, tMkdir, uint32(0), "e")
	c.walk(0, 1, "f")
	c.fails(p9.ENOTDIR, tMkdir, uint32(1), "x", uint32(0o755), uint32(0))

	if q := fieldsOf(t, c.ok(tSymlink, uint32(0), "l", "d", uint32(0))).qid(); q.typ != qidSymlink {
		t.Errorf("made link: %+v", q)
	}
	if target := hostTarget(t, root, "l"); target != "d" {
		t.Errorf("the host link points to %q", target)
	}
	c.fails(p9.EEXIST, tSymlink, uint32(0), "l", "d", uint32(0))
	c.fails(p9.EILSEQ, tSymlink, uint32(0), "bad", "\xff", uint32(0))
}

// TestReadlink pins that a link reads as its target, and what is no
// link does not.
func TestReadlink(t *testing.T) {
	server, export, root := serveDir(t, false)
	writeFile(t, root, "f", "x")
	symlink(t, root, "l", "some/where")
	c := connect(t, server)
	c.attach(export)
	c.walk(0, 1, "l")
	if target := fieldsOf(t, c.ok(tReadlink, uint32(1))).str(); target != "some/where" {
		t.Errorf("readlink: %q", target)
	}
	c.walk(0, 2, "f")
	c.fails(p9.EINVAL, tReadlink, uint32(2))
	c.fails(p9.EBADF, tReadlink, uint32(9))
}

// TestLink pins the making of hard links: of regular files only, in a
// directory.
func TestLink(t *testing.T) {
	server, export, root := serveDir(t, false)
	writeFile(t, root, "f", "data")
	mkdirs(t, root, "d")
	c := connect(t, server)
	c.attach(export)
	c.walk(0, 1, "f")
	c.walk(0, 2, "d")

	c.ok(tLink, uint32(2), uint32(1), "hard")
	if got, err := os.ReadFile(filepath.Join(root, "d", "hard")); err != nil || string(got) != "data" {
		t.Errorf("the hard link holds %q, %v", got, err)
	}
	if a := c.getattr(1); a.nlink != 2 {
		t.Errorf("the linked file has %d links", a.nlink)
	}
	c.fails(p9.EPERM, tLink, uint32(0), uint32(2), "dirlink")
	c.fails(p9.ENOTDIR, tLink, uint32(1), uint32(1), "x")
	c.fails(p9.EBADF, tLink, uint32(9), uint32(1), "x")
	c.fails(p9.EBADF, tLink, uint32(0), uint32(9), "x")
	c.fails(p9.EINVAL, tLink, uint32(0), uint32(1), "a/b")
}

// TestRemovals pins the removals of names by Tunlinkat and Tremove, and
// the ones refused.
func TestRemovals(t *testing.T) {
	server, export, root := serveDir(t, false)
	writeFile(t, root, "f", "x")
	writeFile(t, root, "g", "y")
	mkdirs(t, root, "d")
	c := connect(t, server)
	c.attach(export)

	c.fails(p9.EISDIR, tUnlinkat, uint32(0), "d", uint32(0))
	c.fails(p9.ENOTDIR, tUnlinkat, uint32(0), "f", uint32(removeDir))
	c.fails(p9.EINVAL, tUnlinkat, uint32(0), "..", uint32(0))
	c.fails(p9.EBADF, tUnlinkat, uint32(9), "f", uint32(0))
	c.ok(tUnlinkat, uint32(0), "f", uint32(0))
	c.ok(tUnlinkat, uint32(0), "d", uint32(removeDir))
	hostGone(t, root, "f")
	hostGone(t, root, "d")
	c.fails(p9.ENOENT, tUnlinkat, uint32(0), "f", uint32(0))

	// Tremove removes the fid's file and lets the fid go, even when it
	// refuses to remove the root.
	c.walk(0, 1, "g")
	c.ok(tRemove, uint32(1))
	hostGone(t, root, "g")
	c.fails(p9.EBADF, tGetattr, uint32(1), uint64(0))
	c.walk(0, 2)
	c.fails(p9.EBUSY, tRemove, uint32(2))
	c.fails(p9.EBADF, tGetattr, uint32(2), uint64(0))
	c.fails(p9.EBADF, tRemove, uint32(9))
	c.fails(p9.EBADF, tClunk, uint32(9))
}

// TestRenames pins the renames by Trenameat and Trename: the fids below
// the old name follow it, and the renames refused.
func TestRenames(t *testing.T) {
	server, export, root := serveDir(t, false)
	mkdirs(t, root, "d", "e")
	writeFile(t, root, "d/f", "x")
	c := connect(t, server)
	c.attach(export)
	c.walk(0, 1, "d")
	c.walk(0, 2, "e")
	c.walk(0, 3, "d", "f")

	c.ok(tRenameat, uint32(1), "f", uint32(2), "g")
	hostGone(t, root, "d/f")
	if a := c.getattr(3); a.size != 1 {
		t.Errorf("the fid of the renamed file: %+v", a)
	}
	c.ok(tRename, uint32(2), uint32(0), "moved")
	if got, err := os.ReadFile(filepath.Join(root, "moved", "g")); err != nil || string(got) != "x" {
		t.Errorf("after the renames the host has %q, %v", got, err)
	}
	// The fid below the renamed directory follows it too: at its old
	// name there is nothing.
	if a := c.getattr(3); a.size != 1 {
		t.Errorf("the fid of the file in the renamed directory: %+v", a)
	}

	c.ok(tRenameat, uint32(0), "moved", uint32(0), "moved")
	c.fails(p9.EINVAL, tRenameat, uint32(0), "moved", uint32(2), "inner")
	c.fails(p9.EBUSY, tRename, uint32(0), uint32(0), "x")
	c.fails(p9.ENOENT, tRenameat, uint32(0), "missing", uint32(0), "x")
	c.fails(p9.ENOTDIR, tRenameat, uint32(3), "g", uint32(0), "x")
	c.fails(p9.ENOTDIR, tRenameat, uint32(0), "moved", uint32(3), "x")
	c.fails(p9.EINVAL, tRenameat, uint32(0), "..", uint32(0), "x")
	c.fails(p9.EBADF, tRename, uint32(9), uint32(0), "x")
	c.fails(p9.ENOTDIR, tRename, uint32(3), uint32(3), "x")
	c.fails(p9.EINVAL, tRename, uint32(3), uint32(0), "a/b")
}

// TestReaddir pins the listing of a directory: "." and ".." first, each
// entry with its type, qid and the offset of the next, in parts as the
// count allows; the listing is the one taken at offset 0.
func TestReaddir(t *testing.T) {
	server, export, root := serveDir(t, false)
	writeFile(t, root, "a", "x")
	mkdirs(t, root, "b/sub")
	symlink(t, root, "c", "a")
	c := connect(t, server)
	c.attach(export)
	c.walk(0, 1)

	list := c.readdir(1, 0, 8192)
	types := map[string]uint8{}
	for i, e := range list {
		if e.offset != uint64(i+1) {
			t.Errorf("entry %d %q has offset %d", i, e.name, e.offset)
		}
		types[e.name] = e.typ
	}
	if len(list) != 5 || list[0].name != "." || list[1].name != ".." {
		t.Fatalf("listed %+v", list)
	}
	want := map[string]uint8{".": 4, "..": 4, "a": 8, "b": 4, "c": 10}
	for name, typ := range want {
		if types[name] != typ {
			t.Errorf("%q listed of type %d, want %d", name, types[name], typ)
		}
	}
	walked := c.walk(0, 2, "a")
	for _, e := range list {
		if e.name == "a" && e.qid != (qid{typ: 0, path: walked[0].path}) {
			t.Errorf("a listed with qid %+v, walked to %+v", e.qid, walked[0])
		}
	}

	// "." and ".." take 25 and 26 bytes.
	if part := c.readdir(1, 0, 51); len(part) != 2 {
		t.Errorf("a count for two entries listed %+v", part)
	}
	writeFile(t, root, "later", "x")
	if rest := c.readdir(1, 2, 8192); len(rest) != 3 {
		t.Errorf("the rest of the listing: %+v", rest)
	}
	if again := c.readdir(1, 0, 8192); len(again) != 6 {
		t.Errorf("a listing from the start again: %+v", again)
	}

	// The entries of a directory below the root, ".." its parent.
	c.walk(0, 3, "b")
	sub := c.readdir(3, 0, 8192)
	if len(sub) != 3 || sub[1].name != ".." || sub[2].name != "sub" || sub[2].typ != 4 {
		t.Errorf("listed b: %+v", sub)
	}
	// "." and ".." are the files Tgetattr tells of: the root is its own
	// parent.
	rootPath, bPath := c.getattr(1).qid.path, c.getattr(3).qid.path
	for _, e := range []struct {
		name      string
		got, want uint64
	}{
		{"the root's .", list[0].qid.path, rootPath},
		{"the root's ..", list[1].qid.path, rootPath},
		{"b's .", sub[0].qid.path, bPath},
		{"b's ..", sub[1].qid.path, rootPath},
	} {
		if e.got != e.want {
			t.Errorf("%s listed with the inode %#x, Tgetattr gives %#x", e.name, e.got, e.want)
		}
	}

	c.fails(p9.ENOTDIR, tReaddir, uint32(2), uint64(0), uint32(8192))
	c.fails(p9.EBADF, tReaddir, uint32(9), uint64(0), uint32(8192))
	c.fails(p9.EPROTO, tReaddir, uint32(1), uint64(0))
	c.walk(0, 4, "b", "sub")
	if err := os.Remove(filepath.Join(root, "b", "sub")); err != nil {
		t.Fatal(err)
	}
	c.fails(p9.ENOENT, tReaddir, uint32(4), uint64(0), uint32(8192))
}
