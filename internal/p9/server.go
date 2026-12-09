package p9

import (
	"encoding/binary"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Port is the server's vsock port: the one the guest's mount helper
// connects to.
const Port = 564

const (
	// maxMessage is the msize the server offers: the largest message,
	// header included. The guest's mount helper asks for the same.
	maxMessage  = 128 << 10
	minMessage  = 4096
	versionName = "9P2000.L"
	headerSize  = 7

	// maxFids bounds the paths a guest holds on one mount, and
	// maxOpenFiles the files it has open there: each open file may be
	// a descriptor of the host. One more is answered ENFILE.
	maxFids      = 1 << 16
	maxOpenFiles = 1024

	// DefaultOwner is the uid and gid every file shows: the distribution
	// images' user, so that the guest's default user may write where
	// the permission bits let the owner. Host and guest ids mean
	// different users, so the host's are not shown and the guest's
	// chown is accepted and ignored.
	DefaultOwner = 1000
)

// Message types of 9P2000.L. A reply is the request's type plus one.
const (
	msgRlerror      = 7
	msgTstatfs      = 8
	msgTlopen       = 12
	msgTlcreate     = 14
	msgTsymlink     = 16
	msgTmknod       = 18
	msgTrename      = 20
	msgTreadlink    = 22
	msgTgetattr     = 24
	msgTsetattr     = 26
	msgTxattrwalk   = 30
	msgTxattrcreate = 32
	msgTreaddir     = 40
	msgTfsync       = 50
	msgTlock        = 52
	msgTgetlock     = 54
	msgTlink        = 70
	msgTmkdir       = 72
	msgTrenameat    = 74
	msgTunlinkat    = 76
	msgTversion     = 100
	msgTauth        = 102
	msgTattach      = 104
	msgTflush       = 108
	msgTwalk        = 110
	msgTread        = 116
	msgTwrite       = 118
	msgTclunk       = 120
	msgTremove      = 122
)

const (
	qidDir     = 0x80
	qidSymlink = 0x02
	qidFile    = 0

	modeDir     = 0o040000
	modeRegular = 0o100000
	modeSymlink = 0o120000

	direntDir     = 4
	direntRegular = 8
	direntSymlink = 10

	unlinkRemoveDir = 0x200

	openAccessMask = 3
	openWriteOnly  = 1
	openExclusive  = 0o200
	openTruncate   = 0o1000
	openAppend     = 0o2000

	getattrBasic = 0x7ff
	fsMagic      = 0x01021997

	setattrMode     = 1
	setattrSize     = 8
	setattrATime    = 16
	setattrMTime    = 32
	setattrATimeSet = 128
	setattrMTimeSet = 256

	lockUnlocked = 2
)

// Conn is a guest connection as the server uses it.
type Conn interface {
	io.Reader
	io.Writer
	// Reset ends the connection at once.
	Reset()
}

// Server offers file systems to the guest, each under an attach name
// the server makes up.
type Server struct {
	mu      sync.Mutex
	exports map[string]*Export
	next    int
}

// NewServer makes a server without exports.
func NewServer() *Server {
	return &Server{exports: map[string]*Export{}, next: 1}
}

// Export is one file system the server offers. The first connection
// that attaches to it owns it; any other is refused, so an export is
// one mount.
type Export struct {
	server   *Server
	name     string
	fs       FS
	readOnly bool

	// conn is the connection that attached; it stays set after the
	// connection ended, so the export is never attached again.
	conn Conn
}

// Add offers fsys. A read-only export answers every change with EROFS.
func (s *Server) Add(fsys FS, readOnly bool) *Export {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := &Export{server: s, name: "fs" + strconv.Itoa(s.next), fs: fsys, readOnly: readOnly}
	s.next++
	s.exports[e.name] = e
	return e
}

// Name is the attach name the guest mounts the export by.
func (e *Export) Name() string { return e.name }

// Remove stops offering the export and resets its connection.
func (e *Export) Remove() {
	s := e.server
	s.mu.Lock()
	delete(s.exports, e.name)
	conn := e.conn
	s.mu.Unlock()
	if conn != nil {
		conn.Reset()
	}
}

// attach binds the export named name to conn.
func (s *Server) attach(name string, conn Conn) (*Export, Errno) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.exports[name]
	switch {
	case e == nil:
		return nil, ENOENT
	case e.conn != nil:
		return nil, EBUSY
	}
	e.conn = conn
	return e, 0
}

// Serve answers one guest connection until it ends. Requests are
// answered one at a time, in the order they arrive.
func (s *Server) Serve(conn Conn) {
	c := &session{server: s, conn: conn, msize: maxMessage, fids: map[uint32]*fid{}}
	defer c.closeFiles()
	request := make([]byte, maxMessage)
	reply := &writer{buf: make([]byte, 0, minMessage)}
	for {
		if _, err := io.ReadFull(conn, request[:4]); err != nil {
			return
		}
		size := binary.LittleEndian.Uint32(request)
		if size < headerSize || size > maxMessage {
			conn.Reset()
			return
		}
		if _, err := io.ReadFull(conn, request[4:size]); err != nil {
			return
		}
		typ := request[4]
		tag := binary.LittleEndian.Uint16(request[5:])
		r := &reader{buf: request[:size], at: headerSize}
		reply.reset()
		err := c.handle(typ, r, reply)
		if err == nil {
			err = r.err
		}
		if err != nil {
			reply.reset()
			reply.u32(uint32(errnoOf(err)))
			typ = msgRlerror - 1
		}
		if _, err := conn.Write(reply.finish(typ+1, tag)); err != nil {
			return
		}
	}
}

// --- Encoding ---------------------------------------------------------------

type qid struct {
	typ     uint8
	version uint32
	path    uint64
}

type writer struct{ buf []byte }

func (w *writer) reset()       { w.buf = append(w.buf[:0], 0, 0, 0, 0, 0, 0, 0) }
func (w *writer) u8(v uint8)   { w.buf = append(w.buf, v) }
func (w *writer) u16(v uint16) { w.buf = binary.LittleEndian.AppendUint16(w.buf, v) }
func (w *writer) u32(v uint32) { w.buf = binary.LittleEndian.AppendUint32(w.buf, v) }
func (w *writer) u64(v uint64) { w.buf = binary.LittleEndian.AppendUint64(w.buf, v) }
func (w *writer) str(s string) { w.u16(uint16(len(s))); w.buf = append(w.buf, s...) }
func (w *writer) qid(q qid)    { w.u8(q.typ); w.u32(q.version); w.u64(q.path) }
func (w *writer) time(t time.Time) {
	w.u64(uint64(t.Unix()))
	w.u64(uint64(t.Nanosecond()))
}

// grow adds n bytes and returns them for the caller to fill.
func (w *writer) grow(n int) []byte {
	at := len(w.buf)
	if cap(w.buf)-at < n {
		buf := make([]byte, at, at+n)
		copy(buf, w.buf)
		w.buf = buf
	}
	w.buf = w.buf[:at+n]
	return w.buf[at:]
}

func (w *writer) finish(typ uint8, tag uint16) []byte {
	binary.LittleEndian.PutUint32(w.buf, uint32(len(w.buf)))
	w.buf[4] = typ
	binary.LittleEndian.PutUint16(w.buf[5:], tag)
	return w.buf
}

// reader decodes a request. A field beyond the message sets err, and
// every later field reads as zero.
type reader struct {
	buf []byte
	at  int
	err error
}

func (r *reader) bytes(n int) []byte {
	if r.err != nil || n < 0 || r.at+n > len(r.buf) {
		if r.err == nil {
			r.err = EPROTO
		}
		return nil
	}
	b := r.buf[r.at : r.at+n]
	r.at += n
	return b
}

func (r *reader) u8() uint8 {
	if b := r.bytes(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *reader) u16() uint16 {
	if b := r.bytes(2); b != nil {
		return binary.LittleEndian.Uint16(b)
	}
	return 0
}

func (r *reader) u32() uint32 {
	if b := r.bytes(4); b != nil {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}

func (r *reader) u64() uint64 {
	if b := r.bytes(8); b != nil {
		return binary.LittleEndian.Uint64(b)
	}
	return 0
}

// str reads a string where bytes that are not UTF-8 do no harm (user
// and attach names).
func (r *reader) str() string { return string(r.bytes(int(r.u16()))) }

// text reads a link target: it must be UTF-8.
func (r *reader) text() string {
	s := r.str()
	if r.err == nil && !utf8.ValidString(s) {
		r.err = EILSEQ
	}
	return s
}

// name reads one file name: UTF-8, so that two names cannot alias, and
// a single path element.
func (r *reader) name() string {
	s := r.text()
	if r.err == nil {
		if errno := nameErrno(s); errno != 0 {
			r.err = errno
		}
	}
	return s
}

// nameErrno is why s cannot name an entry of a directory, or 0.
func nameErrno(s string) Errno {
	switch {
	case s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\x00"):
		return EINVAL
	case len(s) > 255:
		return ENAMETOOLONG
	}
	return 0
}

// --- Paths and identities ------------------------------------------------------

func join(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

func parent(path string) string {
	i := strings.LastIndexByte(path, '/')
	if i <= 0 {
		return "/"
	}
	return path[:i]
}

// under reports whether path is prefix or inside it.
func under(path, prefix string) bool {
	return prefix == "/" || path == prefix || (strings.HasPrefix(path, prefix) && path[len(prefix)] == '/')
}

// inode is a file's qid path: the file system's (dev, ino), else a
// hash of the path with the top bit set (FNV-1a).
func inode(path string, ino, dev uint64) uint64 {
	if ino != 0 {
		return dev<<40 ^ ino
	}
	h := uint64(0xcbf29ce484222325)
	for i := 0; i < len(path); i++ {
		h = (h ^ uint64(path[i])) * 0x100000001b3
	}
	return h | 1<<63
}

func qidType(t FileType) uint8 {
	switch t {
	case TypeDir:
		return qidDir
	case TypeSymlink:
		return qidSymlink
	}
	return qidFile
}

// qidOf is a file's qid. Its version changes when the content does
// (the guest drops its cached pages then): it is made of the
// modification time and the size, and never 0, which would mean the
// guest must not cache the file at all.
func qidOf(path string, a Attr) qid {
	version := uint32(a.MTime.UnixMicro()) ^ uint32(a.Size)*0x9e3779b1
	if version == 0 {
		version = 1
	}
	return qid{typ: qidType(a.Type), version: version, path: inode(path, a.Ino, a.Dev)}
}

// --- A session ----------------------------------------------------------------

// fid is the guest's handle on a path.
type fid struct {
	path string
	typ  FileType
	// file is the open file of a fid opened as a regular file.
	file File
	// dir is the listing taken when the directory was read from its
	// start, "." and ".." included.
	dir []DirEntry
}

// session is the state of one connection.
type session struct {
	server *Server
	conn   Conn
	msize  uint32
	export *Export
	fids   map[uint32]*fid
	// open counts the fids with an open file.
	open int
}

// closeFiles closes the session's open files as it ends: no client is
// left to tell a file's failure to close.
func (c *session) closeFiles() {
	for n, f := range c.fids {
		c.closeFile(f) //nolint:errcheck // the session is ending: no client to tell
		delete(c.fids, n)
	}
}

// closeFile closes the open file of f, if it has one, and returns the
// file's close error.
func (c *session) closeFile(f *fid) error {
	if f.file == nil {
		return nil
	}
	err := f.file.Close()
	f.file = nil
	c.open--
	return err
}

// setFile makes file the open file of f, in place of the one it has.
func (c *session) setFile(f *fid, file File) {
	c.closeFile(f) //nolint:errcheck // the fid is reopened: the request is about the new file
	f.file = file
	c.open++
}

// newFid binds n to a path, in place of the fid it names now (whose
// open file is closed).
func (c *session) newFid(n uint32, path string, typ FileType) error {
	if old := c.fids[n]; old != nil {
		c.closeFile(old) //nolint:errcheck // the fid is rebound: the request is about the new path
	} else if len(c.fids) >= maxFids {
		return ENFILE
	}
	c.fids[n] = &fid{path: path, typ: typ}
	return nil
}

func (c *session) fid(n uint32) (*fid, error) {
	f := c.fids[n]
	if f == nil {
		return nil, EBADF
	}
	return f, nil
}

// dirFid is a fid that must be a directory: names are made below it.
func (c *session) dirFid(n uint32) (*fid, error) {
	f, err := c.fid(n)
	if err != nil {
		return nil, err
	}
	if f.typ != TypeDir {
		return nil, ENOTDIR
	}
	return f, nil
}

// changes reports whether a request of this type changes the file
// system. An open is decided by its flags, and Tremove apart.
func changes(typ uint8) bool {
	switch typ {
	case msgTlcreate, msgTsymlink, msgTmknod, msgTrename, msgTsetattr, msgTxattrcreate,
		msgTlink, msgTmkdir, msgTrenameat, msgTunlinkat, msgTwrite:
		return true
	}
	return false
}

func (c *session) handle(typ uint8, r *reader, w *writer) error {
	if typ == msgTflush {
		// Every request before this one was answered already.
		return nil
	}
	if typ == msgTversion {
		// A (new) session on this connection.
		msize := r.u32()
		version := r.str()
		if r.err != nil {
			return r.err
		}
		// The answer's msize is no larger than the client's, as 9P has
		// it; a client's below the server's least it cannot work with.
		if msize < minMessage {
			return EINVAL
		}
		c.msize = min(msize, maxMessage)
		c.closeFiles()
		w.u32(c.msize)
		if strings.HasPrefix(version, versionName) {
			w.str(versionName)
		} else {
			w.str("unknown")
		}
		return nil
	}
	if typ == msgTauth {
		return EOPNOTSUPP
	}
	if typ == msgTattach {
		// The guest attaches once per user it acts as (access=client),
		// each time to the same file system.
		n := r.u32()
		r.u32()
		r.str()
		name := r.str()
		if r.err != nil {
			return r.err
		}
		if c.export == nil {
			e, errno := c.server.attach(name, c.conn)
			if errno != 0 {
				return errno
			}
			c.export = e
		} else if name != c.export.name {
			return ENOENT
		}
		a, err := c.export.fs.Stat("/")
		if err != nil {
			return err
		}
		if a.Type != TypeDir {
			return ENOTDIR
		}
		if err := c.newFid(n, "/", TypeDir); err != nil {
			return err
		}
		w.qid(qidOf("/", a))
		return nil
	}
	if c.export == nil {
		return EBADF
	}
	fsys := c.export.fs

	if c.export.readOnly {
		switch {
		case changes(typ):
			return EROFS
		case typ == msgTlopen:
			if len(r.buf) >= headerSize+8 {
				flags := binary.LittleEndian.Uint32(r.buf[headerSize+4:])
				if flags&openAccessMask != 0 || flags&openTruncate != 0 {
					return EROFS
				}
			}
		case typ == msgTremove:
			// The fid goes away as Tremove's does, and nothing is removed.
			n := r.u32()
			if f := c.fids[n]; f != nil {
				c.closeFile(f) //nolint:errcheck // the reply is EROFS whatever the close gives
				delete(c.fids, n)
			}
			return EROFS
		}
	}

	switch typ {
	case msgTwalk:
		f, err := c.fid(r.u32())
		newfid, count := r.u32(), int(r.u16())
		if err != nil {
			return err
		}
		path, ftype := f.path, f.typ
		qids := make([]qid, 0, count)
		for i := 0; i < count; i++ {
			a, next, err := c.step(path, ftype, r)
			if err != nil {
				if i == 0 {
					return err
				}
				break
			}
			path, ftype = next, a.Type
			qids = append(qids, qidOf(path, a))
		}
		if len(qids) == count {
			// A fid replaced here (newfid in use, or walked in place)
			// closes its open file.
			if err := c.newFid(newfid, path, ftype); err != nil {
				return err
			}
		}
		w.u16(uint16(len(qids)))
		for _, q := range qids {
			w.qid(q)
		}
		return nil

	case msgTclunk, msgTremove:
		n := r.u32()
		f, err := c.fid(n)
		if err != nil {
			return err
		}
		delete(c.fids, n)
		closeErr := c.closeFile(f)
		if typ == msgTremove {
			if f.path == "/" {
				return EBUSY
			}
			// Tremove's answer is the removal's: a file that is gone
			// is not reported as a failure for its close.
			return fsys.Remove(f.path, f.typ == TypeDir)
		}
		return closeErr

	case msgTstatfs:
		if _, err := c.fid(r.u32()); err != nil {
			return err
		}
		s, err := fsys.StatFS()
		if err != nil {
			return err
		}
		if s.BlockSize == 0 {
			s.BlockSize = 4096
		}
		w.u32(fsMagic)
		w.u32(s.BlockSize)
		w.u64(s.Blocks)
		w.u64(s.BlocksFree)
		w.u64(s.BlocksAvailable)
		w.u64(s.Files)
		w.u64(s.FilesFree)
		w.u64(0)   // fsid
		w.u32(255) // longest name
		return nil

	case msgTlopen:
		f, err := c.fid(r.u32())
		flags := r.u32()
		if err != nil {
			return err
		}
		if r.err != nil {
			return r.err
		}
		a, err := fsys.Stat(f.path)
		if err != nil {
			return err
		}
		// A fid is a directory from its walk on, or never: a name that
		// changed between the two was changed on the host.
		if (a.Type == TypeDir) != (f.typ == TypeDir) {
			return ESTALE
		}
		f.typ = a.Type
		if a.Type == TypeFile {
			if c.open >= maxOpenFiles && f.file == nil {
				return ENFILE
			}
			file, err := fsys.Open(f.path, openFlags(flags))
			if err != nil {
				return err
			}
			c.setFile(f, file)
			if flags&openTruncate != 0 {
				if a, err = file.Stat(); err != nil {
					return err
				}
			}
		}
		f.dir = nil
		w.qid(qidOf(f.path, a))
		w.u32(0) // iounit: the message size bounds a read or write
		return nil

	case msgTlcreate:
		f, err := c.dirFid(r.u32())
		name := r.name()
		flags, mode := r.u32(), r.u32()
		if err != nil {
			return err
		}
		if r.err != nil {
			return r.err
		}
		if c.open >= maxOpenFiles {
			return ENFILE
		}
		path := join(f.path, name)
		file, err := fsys.Create(path, mode&0o7777)
		if err != nil {
			// The guest sends Tlcreate for a name it believes missing;
			// if it exists now (the host made it meanwhile), an open
			// that is not exclusive opens it, as on a local file system.
			if flags&openExclusive != 0 || errnoOf(err) != EEXIST {
				return err
			}
			a, err := fsys.Stat(path)
			if err != nil {
				return err
			}
			switch a.Type {
			case TypeDir:
				return EISDIR
			case TypeSymlink:
				return EEXIST
			}
			how := openFlags(flags)
			how.Write = true
			if file, err = fsys.Open(path, how); err != nil {
				return err
			}
		}
		a, err := file.Stat()
		if err != nil {
			return errors.Join(err, file.Close())
		}
		f.path, f.typ, f.dir = path, TypeFile, nil
		c.setFile(f, file)
		w.qid(qidOf(path, a))
		w.u32(0)
		return nil

	case msgTmkdir, msgTsymlink:
		f, err := c.dirFid(r.u32())
		name := r.name()
		if err != nil {
			return err
		}
		path := join(f.path, name)
		if typ == msgTmkdir {
			mode := r.u32()
			if r.err != nil {
				return r.err
			}
			err = fsys.Mkdir(path, mode&0o7777)
		} else {
			target := r.text()
			if r.err != nil {
				return r.err
			}
			err = fsys.Symlink(path, target)
		}
		if err != nil {
			return err
		}
		a, err := fsys.Stat(path)
		if err != nil {
			return err
		}
		w.qid(qidOf(path, a))
		return nil

	case msgTlink:
		// Tlink dfid fid name: a new name in the directory dfid for the
		// file fid. Regular files only: a hard link to a symbolic link
		// is one that some hosts follow.
		d, err := c.dirFid(r.u32())
		if err != nil {
			return err
		}
		f, err := c.fid(r.u32())
		name := r.name()
		if err != nil {
			return err
		}
		if r.err != nil {
			return r.err
		}
		if f.typ != TypeFile {
			return EPERM
		}
		return fsys.Link(f.path, join(d.path, name))

	case msgTunlinkat:
		f, err := c.dirFid(r.u32())
		name := r.name()
		flags := r.u32()
		if err != nil {
			return err
		}
		if r.err != nil {
			return r.err
		}
		return fsys.Remove(join(f.path, name), flags&unlinkRemoveDir != 0)

	case msgTrenameat, msgTrename:
		var from, to string
		if typ == msgTrenameat {
			od, err := c.dirFid(r.u32())
			oldName := r.name()
			if err != nil {
				return err
			}
			nd, err := c.dirFid(r.u32())
			newName := r.name()
			if err != nil {
				return err
			}
			from, to = join(od.path, oldName), join(nd.path, newName)
		} else {
			f, err := c.fid(r.u32())
			if err != nil {
				return err
			}
			d, err := c.dirFid(r.u32())
			name := r.name()
			if err != nil {
				return err
			}
			from, to = f.path, join(d.path, name)
		}
		if r.err != nil {
			return r.err
		}
		switch {
		case from == "/":
			return EBUSY
		case from == to:
			return nil
		case under(to, from):
			return EINVAL
		}
		if err := fsys.Rename(from, to); err != nil {
			return err
		}
		// The fids below the old name follow it.
		for _, f := range c.fids {
			if under(f.path, from) {
				f.path = to + f.path[len(from):]
			}
		}
		return nil

	case msgTreadlink:
		f, err := c.fid(r.u32())
		if err != nil {
			return err
		}
		target, err := fsys.Readlink(f.path)
		if err != nil {
			return err
		}
		w.str(target)
		return nil

	case msgTgetattr:
		f, err := c.fid(r.u32())
		if err != nil {
			return err
		}
		var a Attr
		if f.file != nil {
			a, err = f.file.Stat()
		} else {
			a, err = fsys.Stat(f.path)
		}
		if err != nil {
			return err
		}
		format, nlink := uint32(modeRegular), uint64(1)
		switch a.Type {
		case TypeDir:
			format, nlink = modeDir, 2
		case TypeSymlink:
			format = modeSymlink
		}
		if a.Nlink != 0 {
			nlink = a.Nlink
		}
		atime, ctime := a.ATime, a.CTime
		if atime.IsZero() {
			atime = a.MTime
		}
		if ctime.IsZero() {
			ctime = a.MTime
		}
		w.u64(getattrBasic)
		w.qid(qidOf(f.path, a))
		w.u32(format | a.Mode&0o7777)
		w.u32(DefaultOwner)
		w.u32(DefaultOwner)
		w.u64(nlink)
		w.u64(0) // rdev
		w.u64(a.Size)
		w.u64(4096) // block size
		w.u64((a.Size + 511) / 512)
		w.time(atime)
		w.time(a.MTime)
		w.time(ctime)
		w.u64(0) // creation time
		w.u64(0)
		w.u64(0) // generation
		w.u64(0) // data version
		return nil

	case msgTsetattr:
		f, err := c.fid(r.u32())
		valid, mode := r.u32(), r.u32()
		r.u32() // uid
		r.u32() // gid
		size := r.u64()
		atimeSec, atimeNsec, mtimeSec, mtimeNsec := r.u64(), r.u64(), r.u64(), r.u64()
		if err != nil {
			return err
		}
		if r.err != nil {
			return r.err
		}
		var attr SetAttr
		if valid&setattrMode != 0 {
			mode &= 0o7777
			attr.Mode = &mode
		}
		if valid&setattrSize != 0 {
			attr.Size = &size
		}
		now := time.Now()
		if valid&setattrATime != 0 {
			t := now
			if valid&setattrATimeSet != 0 {
				t = time.Unix(int64(atimeSec), int64(atimeNsec))
			}
			attr.ATime = &t
		}
		if valid&setattrMTime != 0 {
			t := now
			if valid&setattrMTimeSet != 0 {
				t = time.Unix(int64(mtimeSec), int64(mtimeNsec))
			}
			attr.MTime = &t
		}
		if attr == (SetAttr{}) {
			return nil
		}
		if f.file != nil && attr.Size != nil {
			// An open file's size is set through its handle, which
			// works after the name is gone.
			if err := f.file.Truncate(*attr.Size); err != nil {
				return err
			}
			attr.Size = nil
			if attr == (SetAttr{}) {
				return nil
			}
		}
		return fsys.SetAttr(f.path, attr)

	case msgTreaddir:
		f, err := c.fid(r.u32())
		offset, count := r.u64(), r.u32()
		if err != nil {
			return err
		}
		if r.err != nil {
			return r.err
		}
		if f.typ != TypeDir {
			return ENOTDIR
		}
		if offset == 0 || f.dir == nil {
			list, err := fsys.ReadDir(f.path)
			if err != nil {
				return err
			}
			// "." and ".." have the inodes Tgetattr gives their
			// directories.
			dot, err := fsys.Stat(f.path)
			if err != nil {
				return err
			}
			dotdot, err := fsys.Stat(parent(f.path))
			if err != nil {
				return err
			}
			f.dir = append([]DirEntry{
				{Name: ".", Type: TypeDir, Ino: dot.Ino, Dev: dot.Dev},
				{Name: "..", Type: TypeDir, Ino: dotdot.Ino, Dev: dotdot.Dev},
			}, list...)
		}
		limit := int(min(count, c.msize-headerSize-4))
		w.u32(0)
		start := len(w.buf)
		for i := offset; i < uint64(len(f.dir)); i++ {
			e := f.dir[i]
			if len(w.buf)-start+24+len(e.Name) > limit {
				break
			}
			path := f.path
			switch e.Name {
			case ".":
			case "..":
				path = parent(f.path)
			default:
				path = join(f.path, e.Name)
			}
			kind := uint8(direntRegular)
			switch e.Type {
			case TypeDir:
				kind = direntDir
			case TypeSymlink:
				kind = direntSymlink
			}
			w.qid(qid{typ: qidType(e.Type), path: inode(path, e.Ino, e.Dev)})
			w.u64(i + 1)
			w.u8(kind)
			w.str(e.Name)
		}
		binary.LittleEndian.PutUint32(w.buf[headerSize:], uint32(len(w.buf)-start))
		return nil

	case msgTread:
		f, err := c.fid(r.u32())
		offset, count := r.u64(), r.u32()
		if err != nil {
			return err
		}
		if r.err != nil {
			return r.err
		}
		if f.file == nil {
			if f.typ == TypeDir {
				return EISDIR
			}
			return EBADF
		}
		count = min(count, c.msize-headerSize-4)
		w.u32(0)
		n, err := f.file.ReadAt(w.grow(int(count)), int64(offset))
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		w.buf = w.buf[:headerSize+4+n]
		binary.LittleEndian.PutUint32(w.buf[headerSize:], uint32(n))
		return nil

	case msgTwrite:
		f, err := c.fid(r.u32())
		offset, count := r.u64(), r.u32()
		data := r.bytes(int(count))
		if err != nil {
			return err
		}
		if r.err != nil {
			return r.err
		}
		if f.file == nil {
			if f.typ == TypeDir {
				return EISDIR
			}
			return EBADF
		}
		n, err := f.file.WriteAt(data, int64(offset))
		if err != nil {
			return err
		}
		w.u32(uint32(n))
		return nil

	case msgTfsync:
		f, err := c.fid(r.u32())
		if err != nil {
			return err
		}
		if f.file != nil {
			return f.file.Sync()
		}
		return nil

	case msgTlock:
		// Locks are the guest's own: its kernel finds conflicts before
		// it asks.
		if _, err := c.fid(r.u32()); err != nil {
			return err
		}
		w.u8(0)
		return nil

	case msgTgetlock:
		_, err := c.fid(r.u32())
		r.u8()
		start, length, proc := r.u64(), r.u64(), r.u32()
		client := r.str()
		if err != nil {
			return err
		}
		if r.err != nil {
			return r.err
		}
		w.u8(lockUnlocked)
		w.u64(start)
		w.u64(length)
		w.u32(proc)
		w.str(client)
		return nil
	}
	// Device nodes, extended attributes (the guest mounts with noxattr)
	// and anything unknown.
	return EOPNOTSUPP
}

// step walks one name from path, which is of type typ, and returns
// what is there.
func (c *session) step(path string, typ FileType, r *reader) (Attr, string, error) {
	// ".." is the one name that is not a plain path element.
	raw := r.text()
	if r.err != nil {
		return Attr{}, "", r.err
	}
	if typ != TypeDir {
		return Attr{}, "", ENOTDIR
	}
	next := parent(path)
	if raw != ".." {
		if errno := nameErrno(raw); errno != 0 {
			return Attr{}, "", errno
		}
		next = join(path, raw)
	}
	a, err := c.export.fs.Stat(next)
	return a, next, err
}

func openFlags(flags uint32) OpenFlags {
	return OpenFlags{
		Read:     flags&openAccessMask != openWriteOnly,
		Write:    flags&openAccessMask != 0,
		Truncate: flags&openTruncate != 0,
		Append:   flags&openAppend != 0,
	}
}
