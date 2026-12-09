package hostfs

import (
	"errors"
	"io/fs"
	"os"
	"time"
	"unicode/utf8"

	"github.com/goccy/go-linux/internal/p9"
)

// Dir is a host directory as a file system for the guest. Every access
// goes through an os.Root, so no path leads outside the directory: not
// through "..", and not through a symbolic link, whoever made it.
//
// Symbolic links are listed and read as links and never followed here:
// the guest resolves them itself, inside its own tree. Permission
// bits, sizes, times, link counts and inode numbers are the host's.
type Dir struct {
	root *os.Root
}

// OpenDir opens the host directory at path.
func OpenDir(path string) (*Dir, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	return &Dir{root: root}, nil
}

// Close releases the directory. Mounts of it fail afterwards.
func (d *Dir) Close() error { return d.root.Close() }

// IOFS is the directory as a read-only io/fs.FS.
func (d *Dir) IOFS() fs.FS { return d.root.FS() }

func (d *Dir) Stat(path string) (p9.Attr, error) {
	fi, err := d.root.Lstat(rel(path))
	if err != nil {
		return p9.Attr{}, err
	}
	return attrOf(fi), nil
}

func (d *Dir) ReadDir(path string) ([]p9.DirEntry, error) {
	f, err := d.root.Open(rel(path))
	if err != nil {
		return nil, err
	}
	list, err := f.ReadDir(-1)
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	return entriesOf(list), nil
}

// entriesOf lists directory entries for the guest. A name that is not
// UTF-8 is left out (the guest could not name it), as is an entry that
// went away while the directory was read.
func entriesOf(list []fs.DirEntry) []p9.DirEntry {
	out := make([]p9.DirEntry, 0, len(list))
	for _, e := range list {
		if !utf8.ValidString(e.Name()) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		a := attrOf(fi)
		out = append(out, p9.DirEntry{Name: e.Name(), Type: a.Type, Ino: a.Ino, Dev: a.Dev})
	}
	return out
}

// open opens a regular file; anything else refuses.
func (d *Dir) open(path string, flag int, perm fs.FileMode) (p9.File, error) {
	f, err := d.root.OpenFile(rel(path), flag|openGuard, perm)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = p9.EPERM
		if fi.IsDir() {
			err = p9.EISDIR
		}
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return dirFile{f}, nil
}

// Open opens a regular file. Append is the guest's business: its
// kernel places each write at the end.
func (d *Dir) Open(path string, flags p9.OpenFlags) (p9.File, error) {
	flag := os.O_RDONLY
	switch {
	case flags.Write && flags.Read:
		flag = os.O_RDWR
	case flags.Write:
		flag = os.O_WRONLY
	}
	if flags.Truncate {
		flag |= os.O_TRUNC
	}
	return d.open(path, flag, 0)
}

func (d *Dir) Create(path string, perm uint32) (p9.File, error) {
	return d.open(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, fs.FileMode(perm).Perm())
}

func (d *Dir) Mkdir(path string, perm uint32) error {
	return d.root.Mkdir(rel(path), fs.FileMode(perm).Perm())
}

func (d *Dir) Symlink(path, target string) error { return d.root.Symlink(target, rel(path)) }

func (d *Dir) Readlink(path string) (string, error) {
	target, err := d.root.Readlink(rel(path))
	if err == nil && !utf8.ValidString(target) {
		return "", p9.EILSEQ
	}
	return target, err
}

func (d *Dir) Remove(path string, dir bool) error {
	fi, err := d.root.Lstat(rel(path))
	if err != nil {
		return err
	}
	if err := removalErrno(fi.IsDir(), dir); err != nil {
		return err
	}
	return d.root.Remove(rel(path))
}

// removalErrno is why a removal that asks for a directory (or for
// anything else) cannot remove what is there, or nil.
func removalErrno(isDir, wantDir bool) error {
	switch {
	case wantDir && !isDir:
		return p9.ENOTDIR
	case !wantDir && isDir:
		return p9.EISDIR
	}
	return nil
}

func (d *Dir) Rename(from, to string) error { return d.root.Rename(rel(from), rel(to)) }

func (d *Dir) Link(target, path string) error { return d.root.Link(rel(target), rel(path)) }

func (d *Dir) SetAttr(path string, attr p9.SetAttr) error {
	name := rel(path)
	fi, err := d.root.Lstat(name)
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		// A link has no mode of its own on Linux, and its target is
		// not this request's to change.
		if attr.Size != nil {
			return p9.EINVAL
		}
		return nil
	}
	if attr.Size != nil {
		f, err := d.open(path, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		if err := errors.Join(f.Truncate(*attr.Size), f.Close()); err != nil {
			return err
		}
	}
	if attr.Mode != nil {
		if err := d.root.Chmod(name, fs.FileMode(*attr.Mode).Perm()); err != nil {
			return err
		}
	}
	if attr.ATime != nil || attr.MTime != nil {
		atime, mtime := timesOf(attr)
		return d.root.Chtimes(name, atime, mtime)
	}
	return nil
}

// timesOf is the access and modification time a change sets, for
// Chtimes: a time it does not name is the zero time, which Chtimes
// leaves as it is.
func timesOf(attr p9.SetAttr) (atime, mtime time.Time) {
	if attr.ATime != nil {
		atime = *attr.ATime
	}
	if attr.MTime != nil {
		mtime = *attr.MTime
	}
	return atime, mtime
}

func (d *Dir) StatFS() (p9.StatFS, error) { return statFS(d.root.Name()) }

// dirFile is an open host file: positional reads and writes on one
// descriptor, which survives a rename or removal of the name.
type dirFile struct{ f *os.File }

func (f dirFile) ReadAt(p []byte, off int64) (int, error)  { return f.f.ReadAt(p, off) }
func (f dirFile) WriteAt(p []byte, off int64) (int, error) { return f.f.WriteAt(p, off) }
func (f dirFile) Truncate(size uint64) error               { return f.f.Truncate(int64(size)) }
func (f dirFile) Sync() error                              { return f.f.Sync() }
func (f dirFile) Close() error                             { return f.f.Close() }

func (f dirFile) Stat() (p9.Attr, error) {
	fi, err := f.f.Stat()
	if err != nil {
		return p9.Attr{}, err
	}
	return attrOf(fi), nil
}
