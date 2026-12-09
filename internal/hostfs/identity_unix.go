//go:build unix

package hostfs

import (
	"io/fs"
	"syscall"
)

// openGuard is added to every open of a host file: never through a
// symbolic link at the end of the path, and never blocking on a FIFO.
const openGuard = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// identity is the inode number, device and link count of a host file,
// or zeros for a file that is not the host's.
func identity(fi fs.FileInfo) (ino, dev, nlink uint64) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Ino), uint64(st.Dev), uint64(st.Nlink)
	}
	return 0, 0, 0
}
