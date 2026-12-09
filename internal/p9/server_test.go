package p9_test

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/goccy/go-linux/internal/hostfs"
	"github.com/goccy/go-linux/internal/p9"
)

// Message types the tests send; a reply is the request's plus one.
const (
	tLopen   = 12
	tLcreate = 14
	tGetattr = 24
	tMkdir   = 72
	tVersion = 100
	tAttach  = 104
	tWalk    = 110
	tRead    = 116
	tWrite   = 118
	tClunk   = 120
	rLerror  = 7

	oWronly = 1
	oRdwr   = 2
)

// pipeConn is one end of an in-process connection, as the server
// takes it.
type pipeConn struct {
	net.Conn
	t     *testing.T
	reset chan struct{}
}

func (c *pipeConn) Reset() {
	select {
	case <-c.reset:
	default:
		close(c.reset)
	}
	// The end may be closed already; a net.Pipe end closes again
	// without an error.
	if err := c.Close(); err != nil {
		c.t.Error(err)
	}
}

// client speaks 9P2000.L to a server, one request at a time.
type client struct {
	t    *testing.T
	conn net.Conn
	// reset is closed when the server reset the connection.
	reset chan struct{}
	tag   uint16
}

// connect opens a connection the server serves until the test ends.
func connect(t *testing.T, server *p9.Server) *client {
	t.Helper()
	near, far := net.Pipe()
	pc := &pipeConn{Conn: far, t: t, reset: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		server.Serve(pc)
		close(done)
	}()
	t.Cleanup(func() {
		// The server may have closed the connection already; a
		// net.Pipe end closes again without an error.
		if err := near.Close(); err != nil {
			t.Error(err)
		}
		<-done
	})
	return &client{t: t, conn: near, reset: pc.reset}
}

// msg builds a message body from integers (by their width), strings
// (length-prefixed) and raw bytes.
func msg(fields ...any) []byte {
	var b []byte
	for _, f := range fields {
		switch v := f.(type) {
		case uint8:
			b = append(b, v)
		case uint16:
			b = binary.LittleEndian.AppendUint16(b, v)
		case uint32:
			b = binary.LittleEndian.AppendUint32(b, v)
		case uint64:
			b = binary.LittleEndian.AppendUint64(b, v)
		case string:
			b = binary.LittleEndian.AppendUint16(b, uint16(len(v)))
			b = append(b, v...)
		case []byte:
			b = append(b, v...)
		default:
			panic(fmt.Sprintf("msg: %T", f))
		}
	}
	return b
}

// call sends one request and returns the reply's type and body.
func (c *client) call(typ uint8, body []byte) (uint8, []byte) {
	c.t.Helper()
	c.tag++
	req := binary.LittleEndian.AppendUint32(nil, uint32(7+len(body)))
	req = append(req, typ)
	req = binary.LittleEndian.AppendUint16(req, c.tag)
	req = append(req, body...)
	if _, err := c.conn.Write(req); err != nil {
		c.t.Fatalf("send: %v", err)
	}
	head := make([]byte, 7)
	if _, err := io.ReadFull(c.conn, head); err != nil {
		c.t.Fatalf("reply: %v", err)
	}
	if tag := binary.LittleEndian.Uint16(head[5:]); tag != c.tag {
		c.t.Fatalf("reply tag %d, want %d", tag, c.tag)
	}
	reply := make([]byte, binary.LittleEndian.Uint32(head)-7)
	if _, err := io.ReadFull(c.conn, reply); err != nil {
		c.t.Fatalf("reply body: %v", err)
	}
	return head[4], reply
}

// ok sends a request that must succeed and returns the reply's body.
func (c *client) ok(typ uint8, fields ...any) []byte {
	c.t.Helper()
	got, body := c.call(typ, msg(fields...))
	if got != typ+1 {
		c.t.Fatalf("request %d answered with %d (errno %v)", typ, got, errnoOf(got, body))
	}
	return body
}

// fails sends a request that must be answered with the error number.
func (c *client) fails(want p9.Errno, typ uint8, fields ...any) {
	c.t.Helper()
	got, body := c.call(typ, msg(fields...))
	if got != rLerror || errnoOf(got, body) != want {
		c.t.Fatalf("request %d answered with %d (errno %v), want %v", typ, got, errnoOf(got, body), want)
	}
}

func errnoOf(typ uint8, body []byte) p9.Errno {
	if typ != rLerror || len(body) < 4 {
		return 0
	}
	return p9.Errno(binary.LittleEndian.Uint32(body))
}

// attach opens a session on the export, with fid 0 at its root.
func (c *client) attach(export *p9.Export) {
	c.t.Helper()
	c.ok(tVersion, uint32(128<<10), "9P2000.L")
	c.ok(tAttach, uint32(0), ^uint32(0), "user", export.Name(), uint32(0))
}

func serveDir(t *testing.T, readOnly bool) (*p9.Server, *p9.Export, string) {
	t.Helper()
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
	server := p9.NewServer()
	return server, server.Add(dir, readOnly), root
}

func TestSessionReadsAndWritesFiles(t *testing.T) {
	server, export, root := serveDir(t, false)
	if err := os.WriteFile(filepath.Join(root, "greeting"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := connect(t, server)
	c.attach(export)

	c.ok(tWalk, uint32(0), uint32(1), uint16(1), "greeting")
	c.ok(tLopen, uint32(1), uint32(0))
	data := c.ok(tRead, uint32(1), uint64(1), uint32(100))
	if n := binary.LittleEndian.Uint32(data); n != 4 || string(data[4:]) != "ello" {
		t.Fatalf("read from offset 1: %q", data[4:])
	}
	// A read past the end is no bytes, not an error.
	if data := c.ok(tRead, uint32(1), uint64(99), uint32(100)); binary.LittleEndian.Uint32(data) != 0 {
		t.Fatalf("read past the end: %q", data)
	}

	c.ok(tWalk, uint32(0), uint32(2), uint16(0))
	c.ok(tLcreate, uint32(2), "made", uint32(oRdwr), uint32(0o600), uint32(0))
	c.ok(tWrite, uint32(2), uint64(0), uint32(3), []byte("abc"))
	c.ok(tWrite, uint32(2), uint64(5), uint32(1), []byte("z"))
	c.ok(tClunk, uint32(2))
	if got, err := os.ReadFile(filepath.Join(root, "made")); err != nil || string(got) != "abc\x00\x00z" {
		t.Fatalf("the host file holds %q, %v", got, err)
	}
	c.fails(p9.EBADF, tRead, uint32(2), uint64(0), uint32(1))
}

func TestWalkStaysBelowTheRoot(t *testing.T) {
	server, export, root := serveDir(t, false)
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := connect(t, server)
	c.attach(export)

	// ".." from the root is the root.
	qids := c.ok(tWalk, uint32(0), uint32(1), uint16(3), "..", "..", "sub")
	if n := binary.LittleEndian.Uint16(qids); n != 3 {
		t.Fatalf("walk walked %d of 3 names", n)
	}
	for name, want := range map[string]p9.Errno{
		"a/b":      p9.EINVAL,
		"":         p9.EINVAL,
		".":        p9.EINVAL,
		"a\x00b":   p9.EINVAL,
		"\xff\xfe": p9.EILSEQ,
		"missing":  p9.ENOENT,
	} {
		c.fails(want, tWalk, uint32(0), uint32(9), uint16(1), name)
	}
	c.fails(p9.EINVAL, tMkdir, uint32(0), "..", uint32(0o755), uint32(0))
	c.fails(p9.EINVAL, tLcreate, uint32(0), "x/y", uint32(oRdwr), uint32(0o600), uint32(0))
}

func TestMalformedRequestsAreAnsweredNotObeyed(t *testing.T) {
	server, export, _ := serveDir(t, false)
	c := connect(t, server)

	// Before the attach nothing is served.
	c.ok(tVersion, uint32(128<<10), "9P2000.L")
	c.fails(p9.EBADF, tWalk, uint32(0), uint32(1), uint16(0))
	c.fails(p9.ENOENT, tAttach, uint32(0), ^uint32(0), "user", "no-such-export", uint32(0))
	c.attach(export)

	// A message shorter than its fields, and a string longer than the
	// message.
	c.fails(p9.EPROTO, tWalk, uint32(0))
	c.fails(p9.EPROTO, tWalk, uint32(0), uint32(1), uint16(1), uint16(500), []byte("ab"))
	c.fails(p9.EPROTO, tWrite, uint32(0), uint64(0), uint32(1<<30))
	c.fails(p9.EBADF, tGetattr, uint32(77), uint64(0))
	c.fails(p9.EOPNOTSUPP, 250)

	// A second connection cannot take the export over.
	other := connect(t, server)
	other.ok(tVersion, uint32(128<<10), "9P2000.L")
	other.fails(p9.EBUSY, tAttach, uint32(0), ^uint32(0), "user", export.Name(), uint32(0))

	// A message larger than the server's maximum ends the connection.
	huge := binary.LittleEndian.AppendUint32(nil, 1<<30)
	if _, err := c.conn.Write(huge); err != nil {
		t.Fatal(err)
	}
	<-c.reset
}

func TestReadOnlyExportRefusesChanges(t *testing.T) {
	server, export, root := serveDir(t, true)
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := connect(t, server)
	c.attach(export)
	c.ok(tWalk, uint32(0), uint32(1), uint16(1), "file")
	c.fails(p9.EROFS, tLopen, uint32(1), uint32(oWronly))
	c.fails(p9.EROFS, tLopen, uint32(1), uint32(0o1000)) // truncate
	c.fails(p9.EROFS, tLcreate, uint32(0), "new", uint32(oRdwr), uint32(0o600), uint32(0))
	c.fails(p9.EROFS, tMkdir, uint32(0), "dir", uint32(0o755), uint32(0))
	c.fails(p9.EROFS, 122, uint32(1)) // Tremove
	c.ok(tWalk, uint32(0), uint32(1), uint16(1), "file")
	c.ok(tLopen, uint32(1), uint32(0))
	if got, err := os.ReadFile(filepath.Join(root, "file")); err != nil || string(got) != "kept" {
		t.Fatalf("the host file holds %q, %v", got, err)
	}
}

func TestOpenFilesAreBounded(t *testing.T) {
	server, export, root := serveDir(t, false)
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	c := connect(t, server)
	c.attach(export)
	const limit = 1024
	for fid := uint32(1); fid <= limit; fid++ {
		c.ok(tWalk, uint32(0), fid, uint16(1), "file")
		c.ok(tLopen, fid, uint32(0))
	}
	c.ok(tWalk, uint32(0), uint32(limit+1), uint16(1), "file")
	c.fails(p9.ENFILE, tLopen, uint32(limit+1), uint32(0))
	c.ok(tWalk, uint32(0), uint32(limit+2), uint16(0))
	c.fails(p9.ENFILE, tLcreate, uint32(limit+2), "new", uint32(oRdwr), uint32(0o600), uint32(0))
	// Closing one makes room for one.
	c.ok(tClunk, uint32(1))
	c.ok(tLopen, uint32(limit+1), uint32(0))
}

func TestRemovedExportEndsItsConnection(t *testing.T) {
	server, export, _ := serveDir(t, false)
	c := connect(t, server)
	c.attach(export)
	export.Remove()
	<-c.reset
	again := connect(t, server)
	again.ok(tVersion, uint32(128<<10), "9P2000.L")
	again.fails(p9.ENOENT, tAttach, uint32(0), ^uint32(0), "user", export.Name(), uint32(0))
}
