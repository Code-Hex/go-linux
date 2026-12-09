//go:build linux || darwin

package hostfs

import (
	"syscall"

	"github.com/goccy/go-linux/internal/p9"
)

func statFS(path string) (p9.StatFS, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(path, &s); err != nil {
		return p9.StatFS{}, err
	}
	return p9.StatFS{
		BlockSize:       uint32(s.Bsize),
		Blocks:          uint64(s.Blocks),
		BlocksFree:      uint64(s.Bfree),
		BlocksAvailable: uint64(s.Bavail),
		Files:           uint64(s.Files),
		FilesFree:       uint64(s.Ffree),
	}, nil
}
