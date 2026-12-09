package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	linux "github.com/goccy/go-linux"
)

// execution is one program run in a container beside its own (docker
// exec).
type execution struct {
	id        string
	container *container
	request   struct {
		Cmd         []string `json:"Cmd"`
		Env         []string `json:"Env"`
		User        string   `json:"User"`
		WorkingDir  string   `json:"WorkingDir"`
		Tty         bool     `json:"Tty"`
		AttachStdin bool     `json:"AttachStdin"`
	}

	mu       sync.Mutex
	program  *linux.Cmd
	running  bool
	done     bool
	exitCode int
}

func (s *Server) execCreate(w http.ResponseWriter, r *http.Request) error {
	// As docker's: the request is read before the container is looked
	// for.
	e := &execution{id: newID()}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&e.request); err != nil {
		return badRequest("the request: %v", err)
	}
	if len(e.request.Cmd) == 0 {
		return badRequest("No exec command specified")
	}
	c, err := s.find(r.PathValue("id"))
	if err != nil {
		return err
	}
	e.container = c
	if !c.running() {
		return conflict("container %s is not running", c.id)
	}
	s.mu.Lock()
	s.execs[e.id] = e
	s.mu.Unlock()
	return reply(w, http.StatusCreated, map[string]string{"Id": e.id})
}

func (s *Server) execution(id string) (*execution, error) {
	s.mu.Lock()
	e, ok := s.execs[id]
	s.mu.Unlock()
	if !ok {
		return nil, notFound("No such exec instance: %s", id)
	}
	// As docker's: the execs of a container that was removed are gone
	// with it.
	select {
	case <-e.container.removed:
		return nil, notFound("No such exec instance: %s", id)
	default:
	}
	return e, nil
}

func (s *Server) execStart(w http.ResponseWriter, r *http.Request) error {
	e, err := s.execution(r.PathValue("id"))
	if err != nil {
		return err
	}
	var start struct {
		Detach bool `json:"Detach"`
	}
	// A client may send no body: an exec that is not detached.
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&start); err != nil && !errors.Is(err, io.EOF) {
		return badRequest("the exec's start: %v", err)
	}
	out, stdin, err := e.start(start.Detach)
	if err != nil {
		return err
	}
	if start.Detach {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	conn, rw, err := hijack(w, r, streamType(e.request.Tty))
	if err != nil {
		return err
	}
	defer conn.Close() //nolint:errcheck // the stream ends with either side: its failures end it, and the response has begun
	if stdin != nil {
		go func() {
			io.Copy(stdin, rw) //nolint:errcheck // the stream ends with either side: its failures end it, and the response has begun
			stdin.Close()      //nolint:errcheck // an io.PipeWriter's Close returns nil
		}()
	}
	out.copyTo(rw, 0, true, e.request.Tty, true, true, nil)
	return nil
}

// start starts an exec's program, and gives its output and, for a
// client that attaches its input, the input's writer.
func (e *execution) start(detach bool) (*output, io.WriteCloser, error) {
	c := e.container
	// The program starts under the container's lock, as the end of a
	// run ends the container's programs: it starts before that end, and
	// is ended with the others, or after it, and finds the container
	// not running.
	c.mu.Lock()
	defer c.mu.Unlock()
	// As docker's: a program is run beside the container's own only.
	if c.state != "running" {
		return nil, nil, conflict("Container %s is not running", c.id)
	}
	program := c.vm.Command(e.request.Cmd[0], e.request.Cmd[1:]...)
	program.Env, program.User, program.Dir = e.request.Env, e.request.User, e.request.WorkingDir
	out := newOutput()
	if e.request.Tty {
		program.Terminal = &linux.Terminal{}
		program.Stdout = out.writer(streamStdout)
	} else {
		program.Stdout, program.Stderr = out.writer(streamStdout), out.writer(streamStderr)
	}
	var stdin io.WriteCloser
	if e.request.AttachStdin && !detach {
		input, w := io.Pipe()
		program.Stdin, stdin = input, w
	}
	// As docker's: an exec runs once. It starts under the exec's lock:
	// a resize waits for the start, as docker's does.
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.running:
		return nil, nil, conflict("Exec command %s is already running", e.id)
	case e.done:
		return nil, nil, conflict("Exec command %s has already run", e.id)
	}
	if err := program.Start(context.Background()); err != nil {
		// A program that cannot be started is an exec that ended, with
		// the reason as its output and the exit code of a shell.
		out.writer(streamStderr).Write([]byte(err.Error() + "\n")) //nolint:errcheck // an output keeps what it is given: its writer does not fail
		e.done, e.exitCode = true, 126
		out.end()
		return out, stdin, nil
	}
	e.program, e.running = program, true
	go func() {
		err := program.Wait()
		e.mu.Lock()
		e.running, e.done, e.exitCode = false, true, exitCode(err)
		e.mu.Unlock()
		out.end()
	}()
	return out, stdin, nil
}

func (s *Server) execInspect(w http.ResponseWriter, r *http.Request) error {
	e, err := s.execution(r.PathValue("id"))
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return reply(w, http.StatusOK, map[string]any{
		"ID": e.id, "ContainerID": e.container.id, "Running": e.running, "ExitCode": e.exitCode, "Pid": 0,
		"ProcessConfig": map[string]any{"entrypoint": e.request.Cmd[0], "arguments": e.request.Cmd[1:], "tty": e.request.Tty, "user": e.request.User},
	})
}

func (s *Server) execResize(w http.ResponseWriter, r *http.Request) error {
	e, err := s.execution(r.PathValue("id"))
	if err != nil {
		return err
	}
	rows, cols, err := terminalSize(r)
	if err != nil {
		return err
	}
	e.mu.Lock()
	program, running := e.program, e.running
	e.mu.Unlock()
	// Only a running exec has a terminal to resize.
	notRunning := conflict("Exec %s is not running", e.id)
	if !running {
		return notRunning
	}
	if e.request.Tty && rows > 0 && cols > 0 {
		if err := program.Resize(rows, cols); err != nil {
			e.mu.Lock()
			running = e.running
			e.mu.Unlock()
			if !running {
				return notRunning
			}
			return err
		}
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

// machine is a container's machine, which a container has from its
// first start.
func (s *Server) machine(id string) (*linux.Machine, error) {
	c, err := s.find(id)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// Files are copied to a container before its start as well, as
	// clients do (testcontainers copies them between create and start):
	// its machine boots for them, and its start runs its program there.
	// A container that was removed has none.
	select {
	case <-c.removed:
		return nil, notFound("No such container: %s", c.id)
	default:
	}
	if c.vm == nil {
		if err := c.boot(); err != nil {
			return nil, err
		}
	}
	return c.vm, nil
}

// archivePut unpacks the request's tar archive into a directory of the
// container (docker cp to a container).
func (s *Server) archivePut(w http.ResponseWriter, r *http.Request) error {
	vm, err := s.machine(r.PathValue("id"))
	if err != nil {
		return err
	}
	// As docker's: a request without a path is the client's mistake, as
	// is a path that is no directory; a path that is not there is not
	// found (it is not made); and an archive that cannot be put there is
	// the server's failure (docker's own for a body that is no archive).
	name := r.URL.Query().Get("path")
	if name == "" {
		return badRequest("path is required")
	}
	// A path that runs through a file is the server's failure, as
	// docker's resolution of it fails; one that is a file the client's.
	info, err := extractionPoint(r.Context(), vm, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return notFound("Could not find the file %s in container %s", name, r.PathValue("id"))
	case err != nil:
		return err
	case !info.IsDir() && strings.HasSuffix(name, "/"):
		// The "/" asks for a directory on the way, as a path through a
		// file does.
		return &fs.PathError{Op: "extract", Path: name, Err: syscall.ENOTDIR}
	case !info.IsDir():
		return badRequest("extraction point is not a directory")
	}
	if err := vm.CopyTo(r.Context(), name, r.Body); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

// archiveGet writes a file or a tree of the container as a tar archive
// (docker cp from a container). The API tells the file's name in a
// header before the archive, which a client reads first.
func (s *Server) archiveGet(w http.ResponseWriter, r *http.Request) error {
	vm, err := s.machine(r.PathValue("id"))
	if err != nil {
		return err
	}
	name := r.URL.Query().Get("path")
	// As docker's: the path's own description, which a client reads
	// to tell a directory from a file (docker cp into a directory), and
	// "not found" for a path that is not there.
	stat, err := pathStat(r.Context(), vm, name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return notFound("Could not find the file %s in container %s", name, r.PathValue("id"))
		}
		return err
	}
	w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(stat))
	w.Header().Set("Content-Type", "application/x-tar")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	// The archive is made before the answer begins: a path that is not
	// there is the API's "not found", not a broken archive.
	archive := &spool{}
	if err := vm.CopyFrom(r.Context(), name, archive); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return notFound("Could not find the file %s in container %s", name, r.PathValue("id"))
		}
		return err
	}
	w.WriteHeader(http.StatusOK)
	w.Write(archive.data) //nolint:errcheck // the response has begun: a write that fails has no client left to tell
	return nil
}

// extractionPoint is what a path of a container an archive is to be put
// into is, its links followed.
func extractionPoint(ctx context.Context, vm *linux.Machine, name string) (fs.FileInfo, error) {
	fsys, err := vm.FS(ctx)
	if err != nil {
		return nil, err
	}
	info, err := fsys.Stat(relativePath(name))
	return info, errors.Join(err, fsys.Close())
}

// relativePath is a container's absolute path as an FS names it.
func relativePath(name string) string {
	relative := strings.TrimPrefix(path.Clean("/"+name), "/")
	if relative == "" {
		return "."
	}
	return relative
}

// pathStat is the description of a path of a container as the API's
// X-Docker-Container-Path-Stat has it: its name, size, mode (an
// os.FileMode's bits), modification time and a link's target.
func pathStat(ctx context.Context, vm *linux.Machine, name string) ([]byte, error) {
	fsys, err := vm.FS(ctx)
	if err != nil {
		return nil, err
	}
	stat, err := describe(fsys, name)
	return stat, errors.Join(err, fsys.Close())
}

func describe(fsys *linux.FS, name string) ([]byte, error) {
	asked := "/" + name
	clean := path.Clean(asked)
	relative := relativePath(name)
	// As docker's (and as the archive is): a path that ends in "/" or
	// "/." is the directory it leads to, a link at its end followed, and
	// one that ends in "/." is named ".".
	base := path.Base(clean)
	if strings.HasSuffix(asked, "/.") {
		base = "."
	}
	directory := strings.HasSuffix(asked, "/") || strings.HasSuffix(asked, "/.")
	lstat := fsys.Lstat
	if directory {
		lstat = fsys.Stat
	}
	info, err := lstat(relative)
	if err != nil {
		return nil, err
	}
	if directory && !info.IsDir() {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: syscall.ENOTDIR}
	}
	// As docker's: a link's target is the path it resolves to, every
	// link on the way followed (a client follows one level, and trusts
	// what that is).
	target := ""
	if info.Mode()&fs.ModeSymlink != 0 {
		if target, err = resolvedPath(fsys, clean); err != nil {
			return nil, err
		}
	}
	return json.Marshal(map[string]any{
		"name": base, "size": info.Size(), "mode": uint32(info.Mode()),
		"mtime": info.ModTime().UTC().Format(time.RFC3339Nano), "linkTarget": target,
	})
}

// maxLinks is how many links a path's resolution follows, as Linux's.
const maxLinks = 40

// resolvedPath is the absolute path of the container that name (an
// absolute path) leads to, each link on the way followed. What is not
// there is taken as it is said.
func resolvedPath(fsys *linux.FS, name string) (string, error) {
	resolved, rest, links := "/", strings.Split(name, "/"), 0
	for len(rest) > 0 {
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			resolved = path.Dir(resolved)
			continue
		}
		next := path.Join(resolved, part)
		info, err := fsys.Lstat(strings.TrimPrefix(next, "/"))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			resolved = next
			continue
		case err != nil:
			return "", err
		case info.Mode()&fs.ModeSymlink == 0:
			resolved = next
			continue
		}
		if links++; links > maxLinks {
			return "", &fs.PathError{Op: "resolve", Path: name, Err: syscall.ELOOP}
		}
		target, err := fsys.ReadLink(strings.TrimPrefix(next, "/"))
		if err != nil {
			return "", err
		}
		if path.IsAbs(target) {
			resolved = "/"
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	return resolved, nil
}

// spool collects an archive in memory.
type spool struct{ data []byte }

func (s *spool) Write(p []byte) (int, error) {
	s.data = append(s.data, p...)
	return len(p), nil
}
