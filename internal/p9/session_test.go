package p9_test

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/goccy/go-linux/internal/hostfs"
	"github.com/goccy/go-linux/internal/p9"
)

// faultyFS fails where it is told to, as a file system fails when its
// storage does: Stat of the paths in stat, and StatFS with statfs. Its
// root is root when that is set.
type faultyFS struct {
	p9.FS
	stat   map[string]error
	statfs error
	root   *p9.Attr
}

func (f faultyFS) Stat(path string) (p9.Attr, error) {
	if err := f.stat[path]; err != nil {
		return p9.Attr{}, err
	}
	if path == "/" && f.root != nil {
		return *f.root, nil
	}
	return f.FS.Stat(path)
}

func (f faultyFS) StatFS() (p9.StatFS, error) {
	if f.statfs != nil {
		return p9.StatFS{}, f.statfs
	}
	return f.FS.StatFS()
}

// countingFS counts the files open of the file system it wraps.
type countingFS struct {
	p9.FS
	mu   sync.Mutex
	open int
}

func (c *countingFS) Open(path string, flags p9.OpenFlags) (p9.File, error) {
	f, err := c.FS.Open(path, flags)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.open++
	c.mu.Unlock()
	return &countedFile{File: f, fs: c}, nil
}

func (c *countingFS) opened() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.open
}

type countedFile struct {
	p9.File
	fs *countingFS
}

func (f *countedFile) Close() error {
	f.fs.mu.Lock()
	f.fs.open--
	f.fs.mu.Unlock()
	return f.File.Close()
}

// serveConn serves one connection and returns the client's end and a
// channel closed when the server is done with the connection.
func serveConn(t *testing.T, server *p9.Server) (*client, <-chan struct{}) {
	t.Helper()
	near, far := net.Pipe()
	pc := &pipeConn{Conn: far, t: t, reset: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		server.Serve(pc)
		close(done)
	}()
	t.Cleanup(func() {
		// The test may have closed its end already; a net.Pipe end
		// closes again without an error.
		if err := near.Close(); err != nil {
			t.Error(err)
		}
		<-done
	})
	return &client{t: t, conn: near, reset: pc.reset}, done
}

// TestVersionNegotiation pins the message size the server settles on,
// between its least and its most, the version it answers, and that a
// new version starts a new session, without the fids of the old.
func TestVersionNegotiation(t *testing.T) {
	server, export, _ := serveDir(t, false)
	c := connect(t, server)
	for _, test := range []struct {
		msize       uint32
		version     string
		wantMsize   uint32
		wantVersion string
	}{
		{1 << 20, "9P2000.L", 128 << 10, "9P2000.L"},
		{8192, "9P2000.u", 8192, "unknown"},
	} {
		f := fieldsOf(t, c.ok(tVersion, test.msize, test.version))
		if msize, version := f.u32(), f.str(); msize != test.wantMsize || version != test.wantVersion {
			t.Errorf("version %d %q: answered %d %q, want %d %q", test.msize, test.version, msize, version, test.wantMsize, test.wantVersion)
		}
	}
	c.fails(p9.EPROTO, tVersion, uint32(8192))
	// An msize the server cannot answer with one no larger is refused.
	c.fails(p9.EINVAL, tVersion, uint32(100), "9P2000.L")

	c.attach(export)
	c.walk(0, 1)
	c.ok(tVersion, uint32(128<<10), "9P2000.L")
	c.fails(p9.EBADF, tWalk, uint32(1), uint32(2), uint16(0))
}

// TestMessageSizeBoundsReads pins that a read returns no more than a
// message of the size the session settled on holds.
func TestMessageSizeBoundsReads(t *testing.T) {
	server, export, root := serveDir(t, false)
	writeFile(t, root, "big", string(make([]byte, 10000)))
	c := connect(t, server)
	c.ok(tVersion, uint32(4096), "9P2000.L")
	c.ok(tAttach, uint32(0), ^uint32(0), "user", export.Name(), uint32(0))
	c.walk(0, 1, "big")
	c.ok(tLopen, uint32(1), uint32(0))
	// The header and the count take 11 bytes of the 4096.
	if got := c.read(1, 0, 10000); len(got) != 4096-11 {
		t.Errorf("read %d bytes", len(got))
	}
}

// TestRequestsWithoutState pins the answers to the requests the server
// keeps no state for: authentication is refused, a flush is answered
// at once, locks are the guest's own, and device nodes and extended
// attributes are not supported.
func TestRequestsWithoutState(t *testing.T) {
	server, export, _ := serveDir(t, false)
	c := connect(t, server)
	c.ok(tVersion, uint32(128<<10), "9P2000.L")
	c.fails(p9.EOPNOTSUPP, tAuth, uint32(1), "user", "", uint32(0))
	c.attach(export)

	if body := c.ok(tFlush, uint16(1)); len(body) != 0 {
		t.Errorf("Rflush: %x", body)
	}

	lock := []any{uint32(0), uint8(1), uint32(0), uint64(0), uint64(10), uint32(42), "client"}
	if f := fieldsOf(t, c.ok(tLock, lock...)); f.u8() != 0 {
		t.Error("a lock was not granted")
	}
	c.fails(p9.EBADF, tLock, uint32(9))

	f := fieldsOf(t, c.ok(tGetlock, uint32(0), uint8(1), uint64(5), uint64(10), uint32(42), "client"))
	if typ, start, length, proc, client := f.u8(), f.u64(), f.u64(), f.u32(), f.str(); typ != 2 || start != 5 || length != 10 || proc != 42 || client != "client" {
		t.Errorf("getlock: type %d, %d+%d, proc %d, client %q; want the lock unlocked", typ, start, length, proc, client)
	}
	c.fails(p9.EBADF, tGetlock, uint32(9), uint8(1), uint64(5), uint64(10), uint32(42), "client")
	c.fails(p9.EPROTO, tGetlock, uint32(0), uint8(1))

	c.fails(p9.EOPNOTSUPP, tMknod, uint32(0), "dev", uint32(0o20644), uint32(1), uint32(3), uint32(0))
	c.fails(p9.EOPNOTSUPP, tXattrwalk, uint32(0), uint32(1), "user.x")
	c.fails(p9.EOPNOTSUPP, tXattrcreate, uint32(0), "user.x", uint64(1), uint32(0))
}

// TestAttach pins the attach of a session: once per user, always to
// the same export, and only to an export whose root is a directory.
func TestAttach(t *testing.T) {
	server, export, _ := serveDir(t, false)
	other := server.Add(hostfs.FromIOFS(fstest.MapFS{}), false)
	c := connect(t, server)
	c.ok(tVersion, uint32(128<<10), "9P2000.L")
	c.fails(p9.EPROTO, tAttach, uint32(0))
	c.attach(export)
	// Another user of the session attaches to the same export.
	c.ok(tAttach, uint32(1), ^uint32(0), "other", export.Name(), uint32(1001))
	c.fails(p9.ENOENT, tAttach, uint32(2), ^uint32(0), "user", other.Name(), uint32(0))

	for _, test := range []struct {
		name string
		fsys p9.FS
		want p9.Errno
	}{
		{"a root that fails", faultyFS{FS: hostfs.FromIOFS(fstest.MapFS{}), stat: map[string]error{"/": errors.New("the disk is gone")}}, p9.EIO},
		{"a root that is a file", faultyFS{FS: hostfs.FromIOFS(fstest.MapFS{}), root: &p9.Attr{Type: p9.TypeFile}}, p9.ENOTDIR},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := p9.NewServer()
			export := server.Add(test.fsys, false)
			c := connect(t, server)
			c.ok(tVersion, uint32(128<<10), "9P2000.L")
			c.fails(test.want, tAttach, uint32(0), ^uint32(0), "user", export.Name(), uint32(0))
		})
	}
}

// TestErrorsAnsweredByMeaning pins the Linux error number the guest
// gets for an error of a file system: an Errno as it is, a host error
// by its meaning, the errors of io/fs by theirs, and anything else EIO.
func TestErrorsAnsweredByMeaning(t *testing.T) {
	errs := map[string]error{
		"/errno":         fmt.Errorf("wrapped: %w", p9.EDQUOT),
		"/host":          &fs.PathError{Op: "lstat", Path: "host", Err: syscall.EACCES},
		"/unmapped-host": syscall.Errno(0xffff),
		"/not-exist":     fs.ErrNotExist,
		"/exist":         fs.ErrExist,
		"/permission":    fs.ErrPermission,
		"/invalid":       fs.ErrInvalid,
		"/other":         errors.New("the disk is on fire"),
	}
	c := serveFS(t, faultyFS{FS: hostfs.FromIOFS(fstest.MapFS{}), stat: errs})
	for name, want := range map[string]p9.Errno{
		"errno":         p9.EDQUOT,
		"host":          p9.EACCES,
		"unmapped-host": p9.EIO,
		"not-exist":     p9.ENOENT,
		"exist":         p9.EEXIST,
		"permission":    p9.EACCES,
		"invalid":       p9.EINVAL,
		"other":         p9.EIO,
	} {
		c.fails(want, tWalk, uint32(0), uint32(1), uint16(1), name)
	}
}

// TestStatFS pins the space the guest sees: the file system's, with a
// block size of 4096 where it knows none, and its errors.
func TestStatFS(t *testing.T) {
	root := t.TempDir()
	dir, err := hostfs.OpenDir(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := dir.Close(); err != nil {
			t.Error(err)
		}
	})
	want, err := dir.StatFS()
	if err != nil {
		t.Fatal(err)
	}
	c := serveFS(t, dir)
	f := fieldsOf(t, c.ok(tStatfs, uint32(0)))
	magic, bsize, blocks := f.u32(), f.u32(), f.u64()
	f.u64()
	f.u64()
	files := f.u64()
	f.u64()
	f.u64()
	if namelen := f.u32(); magic != 0x01021997 || bsize != want.BlockSize || blocks != want.Blocks || files == 0 || namelen != 255 {
		t.Errorf("statfs: magic %#x, block size %d, %d blocks, %d files, names of %d; want %+v", magic, bsize, blocks, files, namelen, want)
	}
	c.fails(p9.EBADF, tStatfs, uint32(9))

	unknown := serveFS(t, hostfs.FromIOFS(fstest.MapFS{}))
	f = fieldsOf(t, unknown.ok(tStatfs, uint32(0)))
	if magic, bsize, blocks := f.u32(), f.u32(), f.u64(); magic != 0x01021997 || bsize != 4096 || blocks != 0 {
		t.Errorf("statfs of unknown space: magic %#x, block size %d, %d blocks", magic, bsize, blocks)
	}

	failing := serveFS(t, faultyFS{FS: hostfs.FromIOFS(fstest.MapFS{}), statfs: fs.ErrPermission})
	failing.fails(p9.EACCES, tStatfs, uint32(0))
}

// TestSessionEndClosesItsFiles pins that the files a session opened are
// closed when the session starts over, when a fid is walked over or
// opened again, and when the connection ends.
func TestSessionEndClosesItsFiles(t *testing.T) {
	counting := &countingFS{FS: hostfs.FromIOFS(fstest.MapFS{"f": {Data: []byte("x")}})}
	server := p9.NewServer()
	export := server.Add(counting, false)
	c, done := serveConn(t, server)
	c.attach(export)

	c.walk(0, 1, "f")
	c.ok(tLopen, uint32(1), uint32(0))
	c.ok(tLopen, uint32(1), uint32(0))
	if n := counting.opened(); n != 1 {
		t.Errorf("after opening a fid twice %d files are open", n)
	}
	c.walk(0, 1, "f")
	if n := counting.opened(); n != 0 {
		t.Errorf("after a walk over the open fid %d files are open", n)
	}

	c.walk(0, 1, "f")
	c.ok(tLopen, uint32(1), uint32(0))
	c.ok(tVersion, uint32(128<<10), "9P2000.L")
	if n := counting.opened(); n != 0 {
		t.Errorf("after a new version %d files are open", n)
	}

	c.ok(tAttach, uint32(0), ^uint32(0), "user", export.Name(), uint32(0))
	c.walk(0, 1, "f")
	c.ok(tLopen, uint32(1), uint32(0))
	if err := c.conn.Close(); err != nil {
		t.Fatal(err)
	}
	<-done
	if n := counting.opened(); n != 0 {
		t.Errorf("after the connection ended %d files are open", n)
	}
}

// TestServerStopsAtABrokenConnection pins that the server stops serving
// a connection that ends inside a request, or before it takes the
// reply.
func TestServerStopsAtABrokenConnection(t *testing.T) {
	server := p9.NewServer()

	c, done := serveConn(t, server)
	// A request of 100 bytes, of which 7 come.
	if _, err := c.conn.Write([]byte{100, 0, 0, 0, tVersion, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := c.conn.Close(); err != nil {
		t.Fatal(err)
	}
	<-done

	c, done = serveConn(t, server)
	if _, err := c.conn.Write(append([]byte{21, 0, 0, 0, tVersion, 1, 0}, msg(uint32(8192), "9P2000.L")...)); err != nil {
		t.Fatal(err)
	}
	if err := c.conn.Close(); err != nil {
		t.Fatal(err)
	}
	<-done
}
