package linux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/goccy/go-linux/internal/session"
)

// Cmd is a program to run in the machine, in the shape of os/exec.Cmd.
// A Cmd runs once.
type Cmd struct {
	vm *Machine

	// Args is the program and its arguments; the program is looked up
	// in the guest's PATH.
	Args []string
	// Env, Dir and User override the Config's ProcessConfig when set.
	Env  []string
	Dir  string
	User string

	// Terminal, when set, runs the program on a terminal of the guest,
	// as docker run -t does: an interactive shell has its prompt, its
	// line editing and its job control there. The program's output and
	// its errors then both come to Stdout, and its input does not end
	// when Stdin does.
	Terminal *Terminal

	// Stdin is the program's standard input. Nil is an empty input. A
	// read of it that fails ends the input, and is Wait's error when it
	// fails while the program runs.
	Stdin io.Reader
	// Stdout and Stderr receive the program's output. Nil discards it.
	Stdout io.Writer
	Stderr io.Writer

	process *session.Process
	copies  sync.WaitGroup
	copyErr error
	copyMu  sync.Mutex
	started bool
	// The pipes of StdinPipe, StdoutPipe and StderrPipe: this Cmd's own
	// ends, which it closes when the program's input or its stream has
	// ended (a writer the caller gave stays open, as with os/exec).
	stdinPipe              *io.PipeReader
	stdoutPipe, stderrPipe *io.PipeWriter
}

// Terminal is the terminal a Cmd's program runs on.
type Terminal struct {
	// Rows and Cols are the size of the terminal's window in
	// characters; zero is 24 rows of 80.
	Rows, Cols int
	// Term is the kind of terminal, the program's TERM variable; empty
	// is xterm-256color.
	Term string
}

// Resize tells the running program's terminal the new size of its
// window, of which the program is told in turn (SIGWINCH).
func (c *Cmd) Resize(rows, cols int) error {
	if c.process == nil {
		return errors.New("linux: Cmd not started")
	}
	if c.Terminal == nil {
		return errors.New("linux: the Cmd's program runs on no terminal")
	}
	return c.process.Resize(uint16(rows), uint16(cols))
}

// Command returns a Cmd that runs the named program with args.
func (vm *Machine) Command(name string, args ...string) *Cmd {
	return &Cmd{vm: vm, Args: append([]string{name}, args...)}
}

// ExitError reports a program that did not exit with code 0, as
// os/exec's does.
type ExitError struct {
	// Stderr is the program's standard error when Output collected it
	// (the Cmd's Stderr was nil): its first 32 KiB.
	Stderr []byte
	code   int
	signal Signal
}

// ExitCode is the program's exit code, or -1 when a signal ended it.
func (e *ExitError) ExitCode() int { return e.code }

// Signal is the signal that ended the program, or 0.
func (e *ExitError) Signal() Signal { return e.signal }

func (e *ExitError) Error() string {
	if e.signal != 0 {
		return "signal: " + e.signal.String()
	}
	return fmt.Sprintf("exit status %d", e.code)
}

// Run starts the program and waits for it. It returns nil when the
// program exits with code 0, an *ExitError when it exits otherwise, and
// another error when it could not run or ctx (or Limits.ExecTimeout) ended
// first; the program is then hung up.
func (c *Cmd) Run(ctx context.Context) error {
	if timeout := c.vm.config.Limits.ExecTimeout; timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if err := c.Start(ctx); err != nil {
		return err
	}
	return c.wait(ctx)
}

// Output runs the program and returns its standard output, as os/exec's
// Output does. When the Cmd's Stderr is nil, an *ExitError it returns
// has the start of the program's standard error.
func (c *Cmd) Output(ctx context.Context) ([]byte, error) {
	if c.Stdout != nil {
		return nil, errors.New("linux: Stdout already set")
	}
	var stdout bytes.Buffer
	c.Stdout = &stdout
	var stderr *firstBytes
	if c.Stderr == nil {
		stderr = &firstBytes{max: 32 << 10}
		c.Stderr = stderr
	}
	err := c.Run(ctx)
	var exit *ExitError
	if stderr != nil && errors.As(err, &exit) {
		exit.Stderr = stderr.buf.Bytes()
	}
	return stdout.Bytes(), err
}

// CombinedOutput runs the program and returns its standard output and
// error together, as os/exec's CombinedOutput does.
func (c *Cmd) CombinedOutput(ctx context.Context) ([]byte, error) {
	if c.Stdout != nil {
		return nil, errors.New("linux: Stdout already set")
	}
	if c.Stderr != nil {
		return nil, errors.New("linux: Stderr already set")
	}
	var both lockedBuffer
	c.Stdout, c.Stderr = &both, &both
	err := c.Run(ctx)
	return both.buf.Bytes(), err
}

// StdinPipe returns a pipe to the program's standard input, as os/exec's
// does: closing it ends the input. Call it before Start.
func (c *Cmd) StdinPipe() (io.WriteCloser, error) {
	if c.Stdin != nil {
		return nil, errors.New("linux: Stdin already set")
	}
	if c.started {
		return nil, errors.New("linux: StdinPipe after the Cmd started")
	}
	r, w := io.Pipe()
	c.Stdin, c.stdinPipe = r, r
	return w, nil
}

// StdoutPipe returns a pipe of the program's standard output, which
// ends when the output does. As with os/exec, read it to its end before
// Wait, which waits for the output to be taken. Call it before Start.
func (c *Cmd) StdoutPipe() (io.ReadCloser, error) {
	if c.Stdout != nil {
		return nil, errors.New("linux: Stdout already set")
	}
	if c.started {
		return nil, errors.New("linux: StdoutPipe after the Cmd started")
	}
	r, w := io.Pipe()
	c.Stdout, c.stdoutPipe = w, w
	return r, nil
}

// StderrPipe is StdoutPipe for the program's standard error.
func (c *Cmd) StderrPipe() (io.ReadCloser, error) {
	if c.Stderr != nil {
		return nil, errors.New("linux: Stderr already set")
	}
	if c.started {
		return nil, errors.New("linux: StderrPipe after the Cmd started")
	}
	r, w := io.Pipe()
	c.Stderr, c.stderrPipe = w, w
	return r, nil
}

// String is the program and its arguments, for messages.
func (c *Cmd) String() string { return strings.Join(c.Args, " ") }

// firstBytes keeps the first max bytes written to it, and takes all.
type firstBytes struct {
	max int
	buf bytes.Buffer
}

func (w *firstBytes) Write(p []byte) (int, error) {
	if room := w.max - w.buf.Len(); room > 0 {
		w.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// lockedBuffer is a buffer that two streams write to at once.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *lockedBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// Start starts the program. Wait must be called to release it.
func (c *Cmd) Start(ctx context.Context) error {
	if c.started {
		return errors.New("linux: Cmd already started")
	}
	process := c.vm.config.Process
	env := append(append([]string(nil), process.Env...), c.Env...)
	dir, user := process.WorkDir, process.User
	if c.Dir != "" {
		dir = c.Dir
	}
	if c.User != "" {
		user = c.User
	}
	if len(c.Args) == 0 {
		return errors.New("linux: no program to run")
	}
	command := c.vm.command(c.Args, env, dir, user, c.Terminal)
	if t := c.Terminal; t != nil {
		command.Terminal = &session.Terminal{Rows: 24, Cols: 80, Term: t.Term}
		if t.Rows > 0 && t.Cols > 0 {
			command.Terminal.Rows, command.Terminal.Cols = uint16(t.Rows), uint16(t.Cols)
		}
	}
	if err := c.start(ctx, command); err != nil {
		return err
	}
	if c.vm.root() != "" {
		c.vm.addImageProgram(c.process)
	}
	return nil
}

// start runs command in the guest as this Cmd's program.
func (c *Cmd) start(ctx context.Context, command session.Command) error {
	c.started = true
	conn, err := c.vm.dialSession(ctx)
	if err != nil {
		return err
	}
	// A connection attempt that ctx ends leaves the session unopened;
	// the read below would otherwise wait for the guest alone.
	stop := context.AfterFunc(ctx, func() {
		conn.Close() //nolint:errcheck // abandons the attempt: ctx's error is the one reported
	})
	p, err := session.Start(conn, command)
	if !stop() && err != nil {
		return ctx.Err()
	}
	if err != nil {
		var refused *session.ProtocolError
		if errors.As(err, &refused) {
			return fmt.Errorf("linux: cannot run %q: %s", c.Args[0], refused.Message)
		}
		// Arguments, environment and directory that do not fit the
		// session's frame are E2BIG, as a host program's Start has it.
		if errors.Is(err, session.ErrTooLong) {
			return fmt.Errorf("linux: cannot run %q: %w", c.Args[0], E2BIG)
		}
		select {
		case <-c.vm.kernel.Done():
			return c.vm.stopped()
		default:
		}
		return err
	}
	c.process = p

	c.copy(c.Stdout, p.Stdout(), c.stdoutPipe)
	c.copy(c.Stderr, p.Stderr(), c.stderrPipe)
	stdin := c.Stdin
	go func() {
		if stdin != nil {
			// The program may exit without reading its input: a write
			// that fails ends the copy and is not the caller's error. A
			// read of the input that fails while the program runs is,
			// as with os/exec: it is kept before the program is told
			// its input has ended. One after the program's end (the
			// Cmd's own StdinPipe is closed then) is nobody's concern.
			input := &inputReader{r: stdin}
			io.Copy(p, input) //nolint:errcheck // see above
			if input.err != nil {
				select {
				case <-p.Done():
				default:
					c.copyFailed(input.err)
				}
			}
		}
		p.CloseStdin()
	}()
	return nil
}

// inputReader is a program's input, which keeps the error a read of it
// failed with (io.EOF is its end, no failure).
type inputReader struct {
	r   io.Reader
	err error
}

func (r *inputReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}
	return n, err
}

// copyFailed keeps the first failure of a copy of the program's input
// or output, which Wait reports.
func (c *Cmd) copyFailed(err error) {
	c.copyMu.Lock()
	if c.copyErr == nil {
		c.copyErr = err
	}
	c.copyMu.Unlock()
}

// copy moves one output stream to its writer until the stream ends, and
// then closes pipe, the Cmd's own end of a pipe the stream goes to. A
// writer that fails hangs the program up: its output has nowhere to go.
// A stream that breaks is the session's failure, which Wait reports.
func (c *Cmd) copy(dst io.Writer, src io.Reader, pipe *io.PipeWriter) {
	if dst == nil {
		dst = io.Discard
	}
	c.copies.Add(1)
	go func() {
		defer c.copies.Done()
		if pipe != nil {
			defer pipe.Close() //nolint:errcheck // an io.PipeWriter's Close returns nil
		}
		buf := make([]byte, 32<<10)
		for {
			n, readErr := src.Read(buf)
			if n > 0 {
				if _, err := dst.Write(buf[:n]); err != nil {
					c.copyFailed(err)
					go c.process.Close() //nolint:errcheck // hangs the program up; copyErr is the error
					return
				}
			}
			if readErr != nil {
				return
			}
		}
	}()
}

// Wait waits for a started program, as Run does after Start.
func (c *Cmd) Wait() error {
	if c.process == nil {
		return errors.New("linux: Cmd not started")
	}
	return c.wait(context.Background())
}

func (c *Cmd) wait(ctx context.Context) error {
	p := c.process
	if c.stdinPipe != nil {
		// What is written to StdinPipe after the program's end fails.
		defer c.stdinPipe.Close() //nolint:errcheck // an io.PipeReader's Close returns nil
	}
	select {
	case <-p.Done():
	case <-ctx.Done():
		// The program is abandoned: ctx's error is the one reported.
		// Its connection may be closed already (the program's end
		// closes it), which a second Close reports.
		p.Close() //nolint:errcheck // see above
		c.copies.Wait()
		return ctx.Err()
	}
	status, err := p.Wait()
	c.copies.Wait()
	c.copyMu.Lock()
	copyErr := c.copyErr
	c.copyMu.Unlock()
	switch {
	case copyErr != nil:
		return copyErr
	case err != nil:
		select {
		case <-c.vm.kernel.Done():
			return c.vm.stopped()
		default:
		}
		return err
	case status.Signaled:
		return &ExitError{code: -1, signal: Signal(status.Code)}
	case status.Code != 0:
		return &ExitError{code: status.Code}
	}
	return nil
}

// Signal sends the running program a signal, one with a name (not a
// real-time signal).
func (c *Cmd) Signal(sig Signal) error {
	if c.process == nil {
		return errors.New("linux: Cmd not started")
	}
	return c.signal(sig)
}

// signal sends the program a signal through the guest's session
// service, which takes it by name.
func (c *Cmd) signal(sig Signal) error {
	name, ok := signalNames[sig]
	if !ok {
		return fmt.Errorf("linux: %v cannot be sent to a program", sig)
	}
	return c.process.Signal(name)
}

// Stop asks the running program to end and waits for its end, as
// docker stop does: with the stop signal of the machine's container
// image, or SIGTERM. A program that still runs when ctx ends is killed.
// The result is the program's end, as Wait gives it.
//
// The signal has to be one of those a machine passes on to a program
// (HUP, INT, QUIT, TERM, USR1, USR2, ALRM, CONT, WINCH); with another
// stop signal the program gets none and runs until ctx ends.
func (c *Cmd) Stop(ctx context.Context) error {
	if c.process == nil {
		return errors.New("linux: Cmd not started")
	}
	stop := SIGTERM
	if image, ok := c.vm.config.Image.(OCIImage); ok && image.Config().StopSignal != 0 {
		stop = image.Config().StopSignal
	}
	if err := c.signal(stop); err != nil {
		return err
	}
	select {
	case <-c.process.Done():
	case <-ctx.Done():
		// The signal that cannot be ignored.
		if err := c.signal(SIGKILL); err != nil {
			return err
		}
	}
	return c.wait(context.Background())
}

// outputBudget is the byte budget the output streams of one Exec share.
type outputBudget struct {
	mu      sync.Mutex
	limited bool
	left    int64
	over    bool
}

// errOverBudget stops the copy of a stream whose budget is spent.
var errOverBudget = errors.New("output budget spent")

func (b *outputBudget) take(n int) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.limited {
		return n, nil
	}
	if int64(n) > b.left {
		n = int(b.left)
		b.over = true
	}
	b.left -= int64(n)
	if b.over {
		return n, errOverBudget
	}
	return n, nil
}

func (b *outputBudget) exceeded() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.over
}

// limitedBuffer collects one output stream within a shared budget.
type limitedBuffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	budget *outputBudget
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	n, err := l.budget.take(len(p))
	l.mu.Lock()
	l.buf.Write(p[:n])
	l.mu.Unlock()
	return n, err
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}
