//go:build !unix

package hostfs

import "io/fs"

const openGuard = 0

func identity(fs.FileInfo) (ino, dev, nlink uint64) { return 0, 0, 0 }
