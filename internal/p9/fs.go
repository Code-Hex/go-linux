// Package p9 is a 9P2000.L file server: it answers the guest kernel's
// 9p client from a file system the host defines. A mount in the guest
// is one connection to the server, attached to one export.
//
// The message layout and the guest's mount options follow the unkernel
// project's host (MIT, Copyright (C) 2026 Pooya Parsa): the guest's
// mount helper connects to vsock port 564 and mounts with trans=fd,
// cache=readahead, access=client and an msize of 128 KiB.
package p9

import "time"

// FileType is what a path names. Devices, sockets and pipes of a host
// file system are not served.
type FileType uint8

const (
	TypeFile FileType = iota
	TypeDir
	TypeSymlink
)

// Attr describes a file.
type Attr struct {
	Type FileType
	// Mode holds the permission bits.
	Mode  uint32
	Size  uint64
	Nlink uint64
	// MTime is the time of the last change of the content. ATime and
	// CTime default to it when zero.
	ATime, MTime, CTime time.Time
	// Ino and Dev identify the file. A zero Ino has the server derive
	// one from the path.
	Ino, Dev uint64
}

// DirEntry is one name in a directory.
type DirEntry struct {
	Name     string
	Type     FileType
	Ino, Dev uint64
}

// SetAttr is a change of a file's attributes: only the fields that are
// not nil change.
type SetAttr struct {
	Mode         *uint32
	Size         *uint64
	ATime, MTime *time.Time
}

// OpenFlags is how the guest opens a regular file.
type OpenFlags struct {
	Read, Write bool
	// Truncate cuts the file to no bytes first.
	Truncate bool
	Append   bool
}

// StatFS describes a file system's space. Zero fields are unknown.
type StatFS struct {
	BlockSize          uint32
	Blocks, BlocksFree uint64
	BlocksAvailable    uint64
	Files, FilesFree   uint64
}

// FS is a file system the server offers. Every path is absolute and
// clean: "/" is the root, no "." or ".." parts. A method never follows
// a symbolic link at the end of its path: the guest resolves links
// itself, inside its own tree.
//
// Errors are answered to the guest as the Linux error number they map
// to: an Errno as it is, the errors of io/fs and the host's system
// call errors by their meaning, anything else as EIO. A file system
// that cannot change answers EROFS from the changing methods.
type FS interface {
	Stat(path string) (Attr, error)
	ReadDir(path string) ([]DirEntry, error)
	// Open opens a regular file.
	Open(path string, flags OpenFlags) (File, error)
	// Create makes a regular file, EEXIST if the name exists, and
	// returns it open for reading and writing.
	Create(path string, perm uint32) (File, error)
	Mkdir(path string, perm uint32) error
	Symlink(path, target string) error
	Readlink(path string) (string, error)
	// Remove removes a directory (dir, ENOTEMPTY unless empty) or
	// anything else.
	Remove(path string, dir bool) error
	// Rename replaces to if it exists.
	Rename(from, to string) error
	// Link makes path another name of the regular file at target.
	Link(target, path string) error
	// SetAttr changes the attributes of a path. The size of a file the
	// guest has open is set through File.Truncate instead.
	SetAttr(path string, attr SetAttr) error
	StatFS() (StatFS, error)
}

// File is an open regular file. It keeps working after its path was
// renamed or removed.
type File interface {
	// ReadAt reads up to len(p) bytes at off. Fewer bytes without an
	// error, or io.EOF, mean the end of the file.
	ReadAt(p []byte, off int64) (int, error)
	WriteAt(p []byte, off int64) (int, error)
	Stat() (Attr, error)
	// Truncate sets the file's size.
	Truncate(size uint64) error
	Sync() error
	Close() error
}
