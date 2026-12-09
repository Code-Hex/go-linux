package p9_test

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/goccy/go-linux/internal/p9"
)

// More message types the tests send.
const (
	tStatfs      = 8
	tSymlink     = 16
	tMknod       = 18
	tRename      = 20
	tReadlink    = 22
	tSetattr     = 26
	tXattrwalk   = 30
	tXattrcreate = 32
	tReaddir     = 40
	tFsync       = 50
	tLock        = 52
	tGetlock     = 54
	tLink        = 70
	tRenameat    = 74
	tUnlinkat    = 76
	tAuth        = 102
	tFlush       = 108
	tRemove      = 122

	oExcl     = 0o200
	oTrunc    = 0o1000
	removeDir = 0x200

	// Fields of Tsetattr's valid mask.
	setMode     = 1
	setUID      = 2
	setGID      = 4
	setSize     = 8
	setATime    = 16
	setMTime    = 32
	setATimeSet = 128
	setMTimeSet = 256

	// The type bits of a qid.
	qidDir     = 0x80
	qidSymlink = 0x02
)

// fields reads the fields of a reply body in order.
type fields struct {
	t *testing.T
	b []byte
}

func fieldsOf(t *testing.T, body []byte) *fields { return &fields{t: t, b: body} }

func (f *fields) take(n int) []byte {
	f.t.Helper()
	if len(f.b) < n {
		f.t.Fatalf("the reply ends %d bytes early", n-len(f.b))
	}
	v := f.b[:n]
	f.b = f.b[n:]
	return v
}

func (f *fields) u8() uint8   { return f.take(1)[0] }
func (f *fields) u16() uint16 { return binary.LittleEndian.Uint16(f.take(2)) }
func (f *fields) u32() uint32 { return binary.LittleEndian.Uint32(f.take(4)) }
func (f *fields) u64() uint64 { return binary.LittleEndian.Uint64(f.take(8)) }
func (f *fields) str() string { return string(f.take(int(f.u16()))) }

func (f *fields) time() time.Time {
	sec, nsec := f.u64(), f.u64()
	return time.Unix(int64(sec), int64(nsec))
}

// qid is a qid as the server sends it.
type qid struct {
	typ     uint8
	version uint32
	path    uint64
}

func (f *fields) qid() qid { return qid{f.u8(), f.u32(), f.u64()} }

// walk walks fid to newfid through the names and returns the qids.
func (c *client) walk(fid, newfid uint32, names ...string) []qid {
	c.t.Helper()
	req := []any{fid, newfid, uint16(len(names))}
	for _, n := range names {
		req = append(req, n)
	}
	f := fieldsOf(c.t, c.ok(tWalk, req...))
	qids := make([]qid, f.u16())
	for i := range qids {
		qids[i] = f.qid()
	}
	return qids
}

// attr is an Rgetattr.
type attr struct {
	valid               uint64
	qid                 qid
	mode, uid, gid      uint32
	nlink, rdev, size   uint64
	blockSize, blocks   uint64
	atime, mtime, ctime time.Time
}

// getattr asks for the attributes of fid.
func (c *client) getattr(fid uint32) attr {
	c.t.Helper()
	f := fieldsOf(c.t, c.ok(tGetattr, fid, uint64(0x7ff)))
	return attr{
		valid: f.u64(), qid: f.qid(),
		mode: f.u32(), uid: f.u32(), gid: f.u32(),
		nlink: f.u64(), rdev: f.u64(), size: f.u64(),
		blockSize: f.u64(), blocks: f.u64(),
		atime: f.time(), mtime: f.time(), ctime: f.time(),
	}
}

// dirent is one entry of an Rreaddir.
type dirent struct {
	qid    qid
	offset uint64
	typ    uint8
	name   string
}

// readdir reads fid's directory from offset, up to count bytes.
func (c *client) readdir(fid uint32, offset uint64, count uint32) []dirent {
	c.t.Helper()
	f := fieldsOf(c.t, c.ok(tReaddir, fid, offset, count))
	data := fieldsOf(c.t, f.take(int(f.u32())))
	var list []dirent
	for len(data.b) > 0 {
		list = append(list, dirent{qid: data.qid(), offset: data.u64(), typ: data.u8(), name: data.str()})
	}
	return list
}

// read reads up to count bytes of fid at offset.
func (c *client) read(fid uint32, offset uint64, count uint32) string {
	c.t.Helper()
	f := fieldsOf(c.t, c.ok(tRead, fid, offset, count))
	return string(f.take(int(f.u32())))
}

// setattr sends a Tsetattr.
func setattr(fid, valid, mode uint32, size uint64, atime, mtime time.Time) []any {
	return []any{
		fid, valid, mode, uint32(0), uint32(0), size,
		uint64(atime.Unix()), uint64(atime.Nanosecond()),
		uint64(mtime.Unix()), uint64(mtime.Nanosecond()),
	}
}

// failsWithSomeErrno sends a request that must fail, with whatever
// error number the host gives.
func (c *client) failsWithSomeErrno(typ uint8, req ...any) {
	c.t.Helper()
	got, body := c.call(typ, msg(req...))
	if got != rLerror || errnoOf(got, body) == 0 {
		c.t.Fatalf("request %d answered with %d (errno %v), want an error", typ, got, errnoOf(got, body))
	}
}

// writeFile writes a host file below root.
func writeFile(t *testing.T, root, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// mkdirs makes host directories below root.
func mkdirs(t *testing.T, root string, names ...string) {
	t.Helper()
	for _, name := range names {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// symlink makes a host link below root.
func symlink(t *testing.T, root, name, target string) {
	t.Helper()
	if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
		t.Fatal(err)
	}
}

// serveFS attaches a connection to an export of fsys.
func serveFS(t *testing.T, fsys p9.FS) *client {
	t.Helper()
	server := p9.NewServer()
	export := server.Add(fsys, false)
	c := connect(t, server)
	c.attach(export)
	return c
}
