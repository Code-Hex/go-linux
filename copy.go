package linux

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"

	"github.com/goccy/go-linux/internal/hostprog/wire"
	"github.com/goccy/go-linux/internal/session"
)

// CopyTo unpacks a tar archive into a directory of the machine, as
// docker cp does into a container: the archive's files are put below
// dir, which is made if it is missing, with the modes, owners and times
// the archive has for them. The paths are those the machine's programs
// see (an image's root on an OCIImage), and the files are written by
// root, whatever user the programs run as.
func (vm *Machine) CopyTo(ctx context.Context, dir string, archive io.Reader) error {
	return vm.copy(ctx, "in", dir, archive, nil)
}

// CopyFrom writes a file of the machine, or a directory with all that
// is in it, as a tar archive, as docker cp does from a container. The
// archive has the file under its own name, without the directories
// that lead to it.
func (vm *Machine) CopyFrom(ctx context.Context, name string, archive io.Writer) error {
	return vm.copy(ctx, "out", name, nil, archive)
}

// copy runs the guest's end in its role of carrying files.
func (vm *Machine) copy(ctx context.Context, way, name string, in io.Reader, out io.Writer) error {
	// What cannot be a path is refused before the guest is asked, as
	// the guest's kernel would refuse it.
	if err := pathError(name); err != nil {
		return &CopyError{Path: name, Said: err.Error(), Err: err}
	}
	if err := vm.installGuestEnd(ctx); err != nil {
		return err
	}
	var stderr bytes.Buffer
	args := []string{guestCopy, vm.root(), way, name}
	cmd := &Cmd{vm: vm, Args: args, Stdin: in, Stdout: out, Stderr: &stderr}
	if err := cmd.start(ctx, session.Command{Args: args, Dir: "/", User: "root"}); err != nil {
		return err
	}
	err := cmd.wait(ctx)
	var exit *ExitError
	if errors.As(err, &exit) {
		failed := &CopyError{Path: name, Said: strings.TrimSpace(stderr.String()), Err: exit}
		// The guest's end tells the error number it failed with by its
		// exit code, a process's one number (wire.CopyErrnoBase): any
		// other code, as a Go runtime's crash gives, or a signal, is a
		// failure without one, told by the exit itself.
		if code := exit.ExitCode(); code > wire.CopyErrnoBase && code < wire.CopyWithoutErrno {
			failed.Err = Errno(code - wire.CopyErrnoBase)
		}
		return failed
	}
	return err
}

// CopyError is a copy the machine's end failed: CopyTo or CopyFrom.
type CopyError struct {
	// Path is the path of the machine the copy was of.
	Path string
	// Said is what the machine's end said of the failure.
	Said string
	// Err is the Linux error number the copy failed with, an Errno, or,
	// for a failure without one (an archive that is not one, a signal),
	// how the machine's end ended, an *ExitError.
	Err error
}

func (e *CopyError) Error() string {
	// The machine's end that said nothing (one a signal ended) is told
	// of by how it ended.
	if e.Said == "" && e.Err != nil {
		return "linux: copy " + e.Path + ": " + e.Err.Error()
	}
	return "linux: copy " + e.Path + ": " + e.Said
}

func (e *CopyError) Unwrap() error { return e.Err }
