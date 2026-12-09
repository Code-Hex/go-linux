//go:build !linux && !darwin

package hostfs

import "github.com/goccy/go-linux/internal/p9"

// statFS reports no sizes where the host's are not known.
func statFS(string) (p9.StatFS, error) { return p9.StatFS{}, nil }
