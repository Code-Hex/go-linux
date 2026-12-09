package linux

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/goccy/go-linux/internal/hostprog"
)

// FS is a machine's file system as its programs see it (on a machine of
// an OCI image, the image's root and the machine's changes), as
// an io/fs.FS. It also has the changes a Mount takes from a file system
// (WriteFile, Mkdir, Remove, Rename, Symlink, Link, Chmod, Chtimes), so
// that a machine's FS can be another machine's Mount. Its files are
// read and written in place, in the guest, as root: no archive and no
// copy through a directory of the host.
//
// Names are io/fs names: slash-separated, without a leading slash,
// from the root ("." is the root). Its methods may be called from
// several goroutines at once.
type FS struct {
	p *Process
	// done ends the guest process; exited is closed when it has.
	done   chan struct{}
	exited chan struct{}
	once   sync.Once
}

// fsSession is the guest process an FS waits for, from the moment its
// file is in the guest until the process starts.
type fsSession struct {
	started chan *Process
	done    chan struct{}
}

// serve hands the process to its FS and keeps it until the FS is closed
// or the process ends.
func (s *fsSession) serve(session *hostprog.Session) {
	session.Serve()
	s.started <- newProcess(session)
	select {
	case <-s.done:
	case <-session.Done():
	}
	session.Exit(0, "") //nolint:errcheck // the FS is closing: its operations reported their own failures
}

// FS opens the machine's file system. It starts a guest process, which
// takes about as long as an Exec, and which the FS keeps until Close.
func (vm *Machine) FS(ctx context.Context) (*FS, error) {
	if err := vm.installGuestEnd(ctx); err != nil {
		return nil, err
	}
	if err := vm.serveHostPrograms(); err != nil {
		return nil, err
	}
	// The process runs a host program's file made for this FS alone:
	// the host serves the first process that runs it, and the file is
	// gone once that one has started.
	var token [16]byte
	rand.Read(token[:])
	name := "/.go-linux-fs-" + hex.EncodeToString(token[:])
	file := string(programFile(name))
	session := &fsSession{started: make(chan *Process, 1), done: make(chan struct{})}
	vm.guest.Lock()
	if vm.sessions == nil {
		vm.sessions = map[string]*fsSession{}
	}
	vm.sessions[file] = session
	vm.guest.Unlock()
	where := vm.root() + name
	remove := func() error {
		vm.guest.Lock()
		delete(vm.sessions, file)
		vm.guest.Unlock()
		return vm.runSystem(context.Background(), "rm", "-f", where)
	}
	const install = `rm -f "$1" && cat > "$1" && chmod 700 "$1"`
	if err := vm.runSystemInput(ctx, strings.NewReader(file), "sh", "-c", install, "sh", where); err != nil {
		return nil, fmt.Errorf("linux: FS: %w", errors.Join(err, remove()))
	}
	var stderr bytes.Buffer
	cmd := &Cmd{vm: vm, Args: []string{name}, Stderr: &stderr}
	// Not ctx: the process lives as long as the FS.
	if err := cmd.start(context.Background(), vm.rootedCommand([]string{name})); err != nil {
		return nil, fmt.Errorf("linux: FS: %w", errors.Join(err, remove()))
	}
	exited := make(chan struct{})
	go func() {
		// The process's exit is told by exited; how it exited is no
		// operation's result.
		cmd.Wait() //nolint:errcheck // see above
		close(exited)
	}()
	var p *Process
	select {
	case p = <-session.started:
	case <-exited:
		return nil, errors.Join(fmt.Errorf("linux: FS: the guest process ended: %s", strings.TrimSpace(stderr.String())), remove())
	case <-ctx.Done():
		err := remove()
		close(session.done)
		return nil, errors.Join(ctx.Err(), err)
	}
	// The program's file is a leftover once the process runs: the
	// session that started it is gone, and the FS works without it.
	remove() //nolint:errcheck // see above
	return &FS{p: p, done: session.done, exited: exited}, nil
}

// Close ends the FS's guest process. Files the FS opened stop working.
func (f *FS) Close() error {
	f.once.Do(func() { close(f.done) })
	<-f.exited
	return nil
}

// guestName is the guest's path of an io/fs name.
func guestName(op, name string) (string, error) {
	if !fs.ValidPath(name) {
		return "", &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	// "." is the root; any other name is a path under it, a name that
	// starts with a dot (".profile") included.
	if name == "." {
		return "/", nil
	}
	return "/" + name, nil
}

// asNamed gives an error of the guest the io/fs name it was asked by.
func asNamed(err error, name string) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return &fs.PathError{Op: pe.Op, Path: name, Err: pe.Err}
	}
	return err
}

// Open opens a file or directory for reading. The *File it returns is
// an fs.ReadDirFile.
func (f *FS) Open(name string) (fs.File, error) {
	p, err := guestName("open", name)
	if err != nil {
		return nil, err
	}
	file, err := f.p.Open(p)
	if err != nil {
		return nil, asNamed(err, name)
	}
	return file, nil
}

// Stat describes a file, following a symbolic link.
func (f *FS) Stat(name string) (fs.FileInfo, error) {
	p, err := guestName("stat", name)
	if err != nil {
		return nil, err
	}
	info, err := f.p.Stat(p)
	return info, asNamed(err, name)
}

// Lstat describes a file, a symbolic link as itself.
func (f *FS) Lstat(name string) (fs.FileInfo, error) {
	p, err := guestName("lstat", name)
	if err != nil {
		return nil, err
	}
	info, err := f.p.Lstat(p)
	return info, asNamed(err, name)
}

// ReadLink is where a symbolic link points.
func (f *FS) ReadLink(name string) (string, error) {
	p, err := guestName("readlink", name)
	if err != nil {
		return "", err
	}
	target, err := f.p.Readlink(p)
	return target, asNamed(err, name)
}

// ReadDir lists a directory, sorted by name.
func (f *FS) ReadDir(name string) ([]fs.DirEntry, error) {
	p, err := guestName("readdir", name)
	if err != nil {
		return nil, err
	}
	dir, err := f.p.Open(p)
	if err != nil {
		return nil, asNamed(err, name)
	}
	// The first failure is the one told, as asNamed names one.
	entries, err := dir.ReadDir(-1)
	if closeErr := dir.Close(); err == nil {
		err = closeErr
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, asNamed(err, name)
}

// ReadFile reads a whole file.
func (f *FS) ReadFile(name string) ([]byte, error) {
	p, err := guestName("open", name)
	if err != nil {
		return nil, err
	}
	file, err := f.p.Open(p)
	if err != nil {
		return nil, asNamed(err, name)
	}
	data, err := io.ReadAll(file)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return data, asNamed(err, name)
}

// WriteFile writes a whole file, made with perm (before the umask) if
// it does not exist.
func (f *FS) WriteFile(name string, data []byte, perm fs.FileMode) error {
	p, err := guestName("open", name)
	if err != nil {
		return err
	}
	file, err := f.p.OpenFile(p, O_WRONLY|O_CREATE|O_TRUNC, perm)
	if err != nil {
		return asNamed(err, name)
	}
	_, err = file.Write(data)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return asNamed(err, name)
}

// Mkdir makes a directory.
func (f *FS) Mkdir(name string, perm fs.FileMode) error {
	p, err := guestName("mkdir", name)
	if err != nil {
		return err
	}
	return asNamed(f.p.Mkdir(p, perm), name)
}

// Remove removes a file or an empty directory.
func (f *FS) Remove(name string) error {
	p, err := guestName("remove", name)
	if err != nil {
		return err
	}
	return asNamed(f.p.Remove(p), name)
}

// Rename renames a file or directory.
func (f *FS) Rename(oldname, newname string) error {
	from, err := guestName("rename", oldname)
	if err != nil {
		return err
	}
	to, err := guestName("rename", newname)
	if err != nil {
		return err
	}
	return asNamed(f.p.Rename(from, to), oldname)
}

// Symlink makes newname a symbolic link to oldname, which is stored as
// given (the guest resolves it, from the link's directory or the root).
func (f *FS) Symlink(oldname, newname string) error {
	p, err := guestName("symlink", newname)
	if err != nil {
		return err
	}
	return asNamed(f.p.Symlink(oldname, p), newname)
}

// Link makes newname a hard link to oldname.
func (f *FS) Link(oldname, newname string) error {
	from, err := guestName("link", oldname)
	if err != nil {
		return err
	}
	to, err := guestName("link", newname)
	if err != nil {
		return err
	}
	return asNamed(f.p.Link(from, to), newname)
}

// Chmod changes a file's mode.
func (f *FS) Chmod(name string, mode fs.FileMode) error {
	p, err := guestName("chmod", name)
	if err != nil {
		return err
	}
	return asNamed(f.p.Chmod(p, mode), name)
}

// Chtimes changes a file's access and modification times.
func (f *FS) Chtimes(name string, atime, mtime time.Time) error {
	p, err := guestName("chtimes", name)
	if err != nil {
		return err
	}
	return asNamed(f.p.Chtimes(p, atime, mtime), name)
}
