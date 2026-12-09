package hostfs

import (
	"errors"
	"io"
	"io/fs"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/goccy/go-linux/internal/p9"
)

// The methods that make an io/fs.FS writable for the guest. Each is
// optional and found by its signature, which uses only standard types,
// so a file system needs no import of this module to offer them.
type (
	writeFileFS interface {
		WriteFile(name string, data []byte, perm fs.FileMode) error
	}
	mkdirFS interface {
		Mkdir(name string, perm fs.FileMode) error
	}
	removeFS interface {
		Remove(name string) error
	}
	renameFS interface {
		Rename(oldname, newname string) error
	}
	symlinkFS interface {
		Symlink(oldname, newname string) error
	}
	linkFS interface {
		Link(oldname, newname string) error
	}
	chmodFS interface {
		Chmod(name string, mode fs.FileMode) error
	}
	chtimesFS interface {
		Chtimes(name string, atime, mtime time.Time) error
	}
)

// MaxBufferedBytes bounds the content of the files the guest has open
// for writing in one FromIOFS file system, together: each is held in
// the host's memory while it is open. A write beyond it fails with
// EFBIG.
const MaxBufferedBytes = 256 << 20

// FromIOFS makes a file system for the guest out of an io/fs.FS.
//
// Reading needs nothing more than io/fs.FS; a file system that
// implements the read side's extension interfaces (fs.ReadDirFS,
// fs.ReadLinkFS, io.ReaderAt or io.Seeker on its files) is used through
// them.
//
// The guest can change what the file system has a method for:
//
//	WriteFile(name string, data []byte, perm fs.FileMode) error  // create and write files
//	Mkdir(name string, perm fs.FileMode) error
//	Remove(name string) error
//	Rename(oldname, newname string) error
//	Symlink(oldname, newname string) error
//	Link(oldname, newname string) error
//	Chmod(name string, mode fs.FileMode) error
//	Chtimes(name string, atime, mtime time.Time) error
//
// A change without its method fails with EROFS (a symbolic link with
// EOPNOTSUPP, a hard link with EPERM), except that a change of mode or
// times is accepted and has no effect, as on file systems that store
// neither.
//
// WriteFile replaces a whole file, so a file open for writing is held
// in memory and written out whole at each of the guest's writes: every
// write reaches the file system before the guest's write returns, at
// the cost of the file's size each time.
func FromIOFS(fsys fs.FS) p9.FS {
	return &ioFS{fsys: fsys, buffers: map[string]*buffer{}}
}

type ioFS struct {
	fsys fs.FS

	// mu guards the buffers and their content.
	mu       sync.Mutex
	buffers  map[string]*buffer
	buffered int64
}

// buffer is the content of a file open for writing, shared by every
// open of that name.
type buffer struct {
	// name is the file's path, or "" once the name was removed or
	// replaced: the content then lives only while it is open.
	name string
	data []byte
	perm fs.FileMode
	refs int
}

func (s *ioFS) Stat(path string) (p9.Attr, error) {
	fi, err := fs.Lstat(s.fsys, rel(path))
	if err != nil {
		return p9.Attr{}, err
	}
	return attrOf(fi), nil
}

func (s *ioFS) ReadDir(path string) ([]p9.DirEntry, error) {
	list, err := fs.ReadDir(s.fsys, rel(path))
	if err != nil {
		return nil, err
	}
	return entriesOf(list), nil
}

func (s *ioFS) Open(path string, flags p9.OpenFlags) (p9.File, error) {
	name := rel(path)
	if !flags.Write {
		f, err := s.fsys.Open(name)
		if err != nil {
			return nil, err
		}
		return &readFile{fsys: s.fsys, name: name, f: f}, nil
	}
	w, ok := s.fsys.(writeFileFS)
	if !ok {
		return nil, p9.EROFS
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.buffers[name]
	if b == nil {
		fi, err := fs.Stat(s.fsys, name)
		if err != nil {
			return nil, err
		}
		if !fi.Mode().IsRegular() {
			return nil, p9.EPERM
		}
		b = &buffer{name: name, perm: fi.Mode().Perm()}
		if !flags.Truncate {
			if err := s.reserve(fi.Size()); err != nil {
				return nil, err
			}
			if b.data, err = fs.ReadFile(s.fsys, name); err != nil {
				s.buffered -= fi.Size()
				return nil, err
			}
			s.buffered += int64(len(b.data)) - fi.Size()
		}
		s.buffers[name] = b
	}
	if flags.Truncate {
		s.buffered -= int64(len(b.data))
		b.data = nil
		if err := w.WriteFile(name, nil, b.perm); err != nil {
			s.release(b)
			return nil, err
		}
	}
	b.refs++
	return &bufferedFile{fs: s, buf: b}, nil
}

// reserve takes n bytes of the buffered content's bound. s.mu is held.
func (s *ioFS) reserve(n int64) error {
	if n > MaxBufferedBytes-s.buffered {
		return p9.EFBIG
	}
	s.buffered += n
	return nil
}

// release forgets a buffer nothing has open. s.mu is held.
func (s *ioFS) release(b *buffer) {
	if b.refs > 0 {
		return
	}
	s.buffered -= int64(len(b.data))
	b.data = nil
	if b.name != "" && s.buffers[b.name] == b {
		delete(s.buffers, b.name)
	}
}

// detach cuts the buffer of a name that was removed or replaced from
// that name. s.mu is held.
func (s *ioFS) detach(name string) {
	if b := s.buffers[name]; b != nil {
		delete(s.buffers, name)
		b.name = ""
	}
}

func (s *ioFS) Create(path string, perm uint32) (p9.File, error) {
	w, ok := s.fsys.(writeFileFS)
	if !ok {
		return nil, p9.EROFS
	}
	name := rel(path)
	if _, err := fs.Lstat(s.fsys, name); err == nil {
		return nil, p9.EEXIST
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	mode := fs.FileMode(perm).Perm()
	if err := w.WriteFile(name, nil, mode); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := &buffer{name: name, perm: mode, refs: 1}
	s.buffers[name] = b
	return &bufferedFile{fs: s, buf: b}, nil
}

func (s *ioFS) Mkdir(path string, perm uint32) error {
	m, ok := s.fsys.(mkdirFS)
	if !ok {
		return p9.EROFS
	}
	return m.Mkdir(rel(path), fs.FileMode(perm).Perm())
}

func (s *ioFS) Symlink(path, target string) error {
	l, ok := s.fsys.(symlinkFS)
	if !ok {
		return p9.EOPNOTSUPP
	}
	return l.Symlink(target, rel(path))
}

func (s *ioFS) Readlink(path string) (string, error) {
	target, err := fs.ReadLink(s.fsys, rel(path))
	if err == nil && !utf8.ValidString(target) {
		return "", p9.EILSEQ
	}
	return target, err
}

func (s *ioFS) Remove(path string, dir bool) error {
	r, ok := s.fsys.(removeFS)
	if !ok {
		return p9.EROFS
	}
	name := rel(path)
	fi, err := fs.Lstat(s.fsys, name)
	if err != nil {
		return err
	}
	if err := removalErrno(fi.IsDir(), dir); err != nil {
		return err
	}
	if err := r.Remove(name); err != nil {
		return err
	}
	s.mu.Lock()
	s.detach(name)
	s.mu.Unlock()
	return nil
}

func (s *ioFS) Rename(from, to string) error {
	r, ok := s.fsys.(renameFS)
	if !ok {
		return p9.EROFS
	}
	oldName, newName := rel(from), rel(to)
	if err := r.Rename(oldName, newName); err != nil {
		return err
	}
	// The open files below the old name follow it; one at the new name
	// was replaced.
	s.mu.Lock()
	defer s.mu.Unlock()
	s.detach(newName)
	for name, b := range s.buffers {
		if name == oldName || strings.HasPrefix(name, oldName+"/") {
			delete(s.buffers, name)
			b.name = newName + name[len(oldName):]
			s.buffers[b.name] = b
		}
	}
	return nil
}

func (s *ioFS) Link(target, path string) error {
	l, ok := s.fsys.(linkFS)
	if !ok {
		return p9.EPERM
	}
	return l.Link(rel(target), rel(path))
}

func (s *ioFS) SetAttr(path string, attr p9.SetAttr) error {
	name := rel(path)
	fi, err := fs.Lstat(s.fsys, name)
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		if attr.Size != nil {
			return p9.EINVAL
		}
		return nil
	}
	if attr.Size != nil {
		f, err := s.Open(path, p9.OpenFlags{Write: true})
		if err != nil {
			return err
		}
		if err := errors.Join(f.Truncate(*attr.Size), f.Close()); err != nil {
			return err
		}
	}
	if c, ok := s.fsys.(chmodFS); ok && attr.Mode != nil {
		if err := c.Chmod(name, fs.FileMode(*attr.Mode).Perm()); err != nil {
			return err
		}
	}
	if c, ok := s.fsys.(chtimesFS); ok && (attr.ATime != nil || attr.MTime != nil) {
		atime, mtime := timesOf(attr)
		return c.Chtimes(name, atime, mtime)
	}
	return nil
}

func (s *ioFS) StatFS() (p9.StatFS, error) { return p9.StatFS{}, nil }

// bufferedFile is one open of a file open for writing.
type bufferedFile struct {
	fs  *ioFS
	buf *buffer
}

// store writes the buffer out to its name. s.mu is held.
func (s *ioFS) store(b *buffer) error {
	if b.name == "" {
		return nil
	}
	// Open found the method.
	return s.fsys.(writeFileFS).WriteFile(b.name, b.data, b.perm)
}

// resize makes the buffer size bytes long, zero-filled where it grows.
// s.mu is held.
func (s *ioFS) resize(b *buffer, size int64) error {
	if size < 0 {
		return p9.EINVAL
	}
	if err := s.reserve(size - int64(len(b.data))); err != nil {
		return err
	}
	if size <= int64(cap(b.data)) {
		grown := b.data[len(b.data):max(int(size), len(b.data))]
		clear(grown)
		b.data = b.data[:size]
		return nil
	}
	data := make([]byte, size, size+size/4)
	copy(data, b.data)
	b.data = data
	return nil
}

func (f *bufferedFile) ReadAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if off < 0 || off >= int64(len(f.buf.data)) {
		return 0, io.EOF
	}
	return copy(p, f.buf.data[off:]), nil
}

func (f *bufferedFile) WriteAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if off < 0 {
		return 0, p9.EINVAL
	}
	if end := off + int64(len(p)); end > int64(len(f.buf.data)) {
		if err := f.fs.resize(f.buf, end); err != nil {
			return 0, err
		}
	}
	copy(f.buf.data[off:], p)
	if err := f.fs.store(f.buf); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (f *bufferedFile) Truncate(size uint64) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if size > MaxBufferedBytes {
		return p9.EFBIG
	}
	if err := f.fs.resize(f.buf, int64(size)); err != nil {
		return err
	}
	return f.fs.store(f.buf)
}

func (f *bufferedFile) Stat() (p9.Attr, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	a := p9.Attr{Type: p9.TypeFile, Mode: uint32(f.buf.perm), MTime: time.Now()}
	if f.buf.name != "" {
		fi, err := fs.Stat(f.fs.fsys, f.buf.name)
		if err != nil {
			return p9.Attr{}, err
		}
		a = attrOf(fi)
	}
	a.Size = uint64(len(f.buf.data))
	return a, nil
}

func (f *bufferedFile) Sync() error { return nil }

func (f *bufferedFile) Close() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	f.buf.refs--
	f.fs.release(f.buf)
	return nil
}

// readFile is a file open for reading only. Reads at an offset use the
// best the file has: io.ReaderAt, else io.Seeker, else reading forward
// (and opening the file again to go back).
type readFile struct {
	fsys fs.FS
	name string

	mu  sync.Mutex
	f   fs.File
	pos int64 // where f reads next, for a file that only reads forward
}

func (r *readFile) ReadAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if at, ok := r.f.(io.ReaderAt); ok {
		return at.ReadAt(p, off)
	}
	if seeker, ok := r.f.(io.Seeker); ok {
		if _, err := seeker.Seek(off, io.SeekStart); err != nil {
			// A Seeker need not take an offset past the end, as
			// fstest.MapFS's does not: a read there is at the end.
			if info, statErr := r.f.Stat(); statErr == nil && off >= info.Size() {
				return 0, io.EOF
			}
			return 0, err
		}
		return readFull(r.f, p)
	}
	if off < r.pos {
		f, err := r.fsys.Open(r.name)
		if err != nil {
			return 0, err
		}
		// The old handle of a file only read is done with: the read
		// goes on through the new one, whatever its close says.
		old := r.f
		r.f, r.pos = f, 0
		old.Close() //nolint:errcheck // see above
	}
	skipped, err := io.CopyN(io.Discard, r.f, off-r.pos)
	r.pos += skipped
	if err != nil {
		return 0, err
	}
	n, err := readFull(r.f, p)
	r.pos += int64(n)
	return n, err
}

// readFull reads until p is full or the file ends.
func readFull(f io.Reader, p []byte) (int, error) {
	n, err := io.ReadFull(f, p)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	return n, err
}

func (r *readFile) WriteAt([]byte, int64) (int, error) { return 0, p9.EBADF }
func (r *readFile) Truncate(uint64) error              { return p9.EBADF }
func (r *readFile) Sync() error                        { return nil }

func (r *readFile) Stat() (p9.Attr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fi, err := r.f.Stat()
	if err != nil {
		return p9.Attr{}, err
	}
	return attrOf(fi), nil
}

func (r *readFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.f.Close()
}
