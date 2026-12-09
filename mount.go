package linux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/goccy/go-linux/internal/hostfs"
	"github.com/goccy/go-linux/internal/p9"
	"github.com/goccy/go-linux/internal/session"
	"github.com/goccy/go-linux/internal/vsock"
)

// Mount is a host file system the guest sees at Path.
//
// The guest sees every file as owned by its default user (uid and gid
// 1000), and its chown is accepted without effect: host and guest ids
// mean different users. The guest reuses names and attributes it has
// looked up for up to a second, so a change made on the host shows in
// the guest within a second; each write of the guest reaches the host
// before it returns.
type Mount struct {
	// Path is the absolute guest path of the mount point. It is made
	// if it does not exist.
	Path string
	// FS is the file system: a HostDir (OpenHostDir) for a directory of
	// the host, or any io/fs.FS.
	//
	// An io/fs.FS is read through io/fs alone. The guest can change it
	// where it has the method for the change, found by its signature
	// (only standard types, so the file system imports nothing of this
	// module):
	//
	//	WriteFile(name string, data []byte, perm fs.FileMode) error
	//	Mkdir(name string, perm fs.FileMode) error
	//	Remove(name string) error
	//	Rename(oldname, newname string) error
	//	Symlink(oldname, newname string) error
	//	Link(oldname, newname string) error
	//	Chmod(name string, mode fs.FileMode) error
	//	Chtimes(name string, atime, mtime time.Time) error
	//
	// A change without its method fails in the guest with a read-only
	// file system error, except that a change of mode or times is
	// accepted without effect. Chtimes is called as os.Chtimes is: a
	// zero time.Time leaves that time as it is. WriteFile replaces a whole file, so a
	// file the guest has open for writing is held in the host's memory
	// (256 MiB for all open files of a mount) and written out whole at
	// each write: HostDir has neither cost.
	FS fs.FS
	// ReadOnly refuses every change, whatever FS can do.
	ReadOnly bool
}

// HostDir is a directory of the host for a Mount. Whatever the guest
// does in the mount stays inside the directory: no path leads out of
// it, not through ".." and not through a symbolic link, whoever made
// the link. A link the guest reads is resolved by the guest, inside
// its own tree.
type HostDir struct {
	dir *hostfs.Dir
}

// OpenHostDir opens a directory of the host for a Mount. Close it after
// the machines that mount it.
func OpenHostDir(path string) (*HostDir, error) {
	dir, err := hostfs.OpenDir(path)
	if err != nil {
		return nil, err
	}
	return &HostDir{dir: dir}, nil
}

// Open opens a file of the directory for reading: a HostDir is an
// io/fs.FS.
func (d *HostDir) Open(name string) (fs.File, error) { return d.dir.IOFS().Open(name) }

// Close releases the directory.
func (d *HostDir) Close() error { return d.dir.Close() }

// resolvedMount is a Mount checked and ready to be served.
type resolvedMount struct {
	path     string
	fs       p9.FS
	readOnly bool
}

// resolveMounts validates the Config's mounts before anything boots.
func resolveMounts(mounts []Mount) ([]resolvedMount, error) {
	out := make([]resolvedMount, 0, len(mounts))
	for _, m := range mounts {
		clean, err := guestMountPath(m.Path)
		if err != nil {
			return nil, err
		}
		for _, other := range out {
			if other.path == clean {
				return nil, fmt.Errorf("linux: mount path %q: mounted twice", clean)
			}
		}
		r := resolvedMount{path: clean, readOnly: m.ReadOnly}
		switch fsys := m.FS.(type) {
		case nil:
			return nil, fmt.Errorf("linux: mount %q: no file system", clean)
		case *HostDir:
			r.fs = fsys.dir
		default:
			r.fs = hostfs.FromIOFS(fsys)
		}
		out = append(out, r)
	}
	return out, nil
}

// guestMountPath is the clean form of a mount's guest path, or why it
// cannot be one.
func guestMountPath(p string) (string, error) {
	// The guest's mount helper takes the path as an argument and
	// passes names on in a comma-separated option string.
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, ",\x00") {
		return "", fmt.Errorf("linux: mount path %q: not an absolute guest path", p)
	}
	clean := path.Clean(p)
	if clean == "/" {
		return "", errors.New("linux: a mount cannot replace the guest's root")
	}
	return clean, nil
}

const (
	// prepareTimeout is how long the guest gets to boot, mount the
	// Config's file systems, take its programs' files and configure
	// its network.
	prepareTimeout = 2 * time.Minute
	// networkHelper is the guest's network setup: `net wait` returns
	// once the interface has its address from the host, or fails with
	// the reason it has none.
	networkHelper = "/usr/lib/kw/net"
	// mountHelper is the guest's tool box: `kwbox 9p NAME PATH [ro]`
	// connects to the host's file server and mounts the export NAME.
	mountHelper = "/usr/bin/kwbox"
)

// mount mounts the Config's host file systems in the booting guest.
// stale are the mount points of the machine a restored guest was saved
// from.
func (vm *Machine) mount(ctx context.Context, stale []string, mounts []resolvedMount) error {
	// The saved machine's mounts lost their file server with it: they
	// are detached, the last mounted first, before the Config's are
	// mounted, maybe at the same paths.
	for i := len(stale) - 1; i >= 0; i-- {
		err := vm.runSystem(ctx, "umount", "-l", vm.root()+stale[i])
		var failed *ExitError
		if errors.As(err, &failed) {
			// The guest's own doing: it had unmounted the path, or
			// keeps it busy in a way a detach cannot undo. What is
			// left there is a mount without a server, whose files
			// give errors; the Config's mounts go on top of it.
			continue
		}
		if err != nil {
			return fmt.Errorf("linux: detach the saved mount %s: %w", stale[i], err)
		}
	}
	if len(mounts) == 0 {
		return nil
	}
	server := p9.NewServer()
	if err := vm.kernel.ListenVsock(p9.Port, func(c *vsock.Conn) { server.Serve(c) }); err != nil {
		return fmt.Errorf("linux: %w", err)
	}
	for _, m := range mounts {
		export := server.Add(m.fs, m.readOnly)
		args := []string{mountHelper, "9p", export.Name(), vm.root() + m.path}
		if m.readOnly {
			args = append(args, "ro")
		}
		if err := vm.runSystem(ctx, args...); err != nil {
			return fmt.Errorf("linux: mount %s: %w", m.path, err)
		}
	}
	return nil
}

// toolError is the failure of one of the guest's own tools: what it
// wrote to its standard error, over how it exited.
type toolError struct {
	text string
	exit *ExitError
}

func (e *toolError) Error() string { return e.text }
func (e *toolError) Unwrap() error { return e.exit }

// runSystem runs one of the guest's own tools as root, outside the
// Config's process environment and limits. A tool that fails is an
// *ExitError, under what the tool wrote to its standard error if it
// wrote something.
func (vm *Machine) runSystem(ctx context.Context, args ...string) error {
	return vm.runSystemInput(ctx, nil, args...)
}

// runSystemInput is runSystem for a tool that reads stdin.
func (vm *Machine) runSystemInput(ctx context.Context, stdin io.Reader, args ...string) error {
	var stderr bytes.Buffer
	cmd := &Cmd{vm: vm, Args: args, Stdin: stdin, Stderr: &stderr}
	if err := cmd.start(ctx, session.Command{Args: args, Dir: "/", User: "root"}); err != nil {
		return err
	}
	err := cmd.wait(ctx)
	var exit *ExitError
	if errors.As(err, &exit) {
		if text := strings.TrimSpace(stderr.String()); text != "" {
			return &toolError{text: text, exit: exit}
		}
	}
	return err
}
