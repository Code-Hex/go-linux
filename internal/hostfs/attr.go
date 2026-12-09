// Package hostfs makes the file systems the 9p server offers out of
// what the host has: a directory (Dir), or any io/fs.FS (FromIOFS).
package hostfs

import (
	"io/fs"
	"strings"

	"github.com/goccy/go-linux/internal/p9"
)

// rel is a server path ("/", "/a/b") as a path of io/fs and os.Root
// (".", "a/b").
func rel(path string) string {
	if p := strings.TrimPrefix(path, "/"); p != "" {
		return p
	}
	return "."
}

func typeOf(mode fs.FileMode) p9.FileType {
	switch {
	case mode.IsDir():
		return p9.TypeDir
	case mode&fs.ModeSymlink != 0:
		return p9.TypeSymlink
	}
	return p9.TypeFile
}

// attrOf is a file's attributes as the guest sees them. The set-id and
// sticky bits of a host file are not passed on.
func attrOf(fi fs.FileInfo) p9.Attr {
	a := p9.Attr{
		Type:  typeOf(fi.Mode()),
		Mode:  uint32(fi.Mode().Perm()),
		MTime: fi.ModTime(),
	}
	if a.Type != p9.TypeDir {
		a.Size = uint64(max(fi.Size(), 0))
	}
	a.Ino, a.Dev, a.Nlink = identity(fi)
	return a
}
