package linux_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	linux "github.com/goccy/go-linux"
)

// errorOf is the error of a call that returns a value and an error.
func errorOf[T any](_ T, err error) error { return err }

// A Cmd refuses what os/exec's refuses: a stream set twice, a pipe
// asked for after the start, a second start, and what needs a running
// program before the start.
func TestCmdRefusesMisuse(t *testing.T) {
	vm := boot(t, linux.Config{})
	ctx := context.Background()
	command := func(stdin io.Reader, stdout, stderr io.Writer) *linux.Cmd {
		cmd := vm.Command("true")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
		return cmd
	}
	for name, err := range map[string]error{
		"Output with Stdout set":         errorOf(command(nil, io.Discard, nil).Output(ctx)),
		"CombinedOutput with Stdout set": errorOf(command(nil, io.Discard, nil).CombinedOutput(ctx)),
		"CombinedOutput with Stderr set": errorOf(command(nil, nil, io.Discard).CombinedOutput(ctx)),
		"StdinPipe with Stdin set":       errorOf(command(strings.NewReader(""), nil, nil).StdinPipe()),
		"StdoutPipe with Stdout set":     errorOf(command(nil, io.Discard, nil).StdoutPipe()),
		"StderrPipe with Stderr set":     errorOf(command(nil, nil, io.Discard).StderrPipe()),
	} {
		if err == nil {
			t.Errorf("%s succeeded", name)
		}
	}

	unstarted := vm.Command("true")
	for name, err := range map[string]error{
		"Wait":   unstarted.Wait(),
		"Signal": unstarted.Signal(linux.SIGTERM),
		"Stop":   unstarted.Stop(ctx),
		"Resize": unstarted.Resize(24, 80),
	} {
		if err == nil {
			t.Errorf("%s before Start succeeded", name)
		}
	}

	started := vm.Command("true")
	if err := started.Start(ctx); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"Start":                     started.Start(ctx),
		"StdinPipe":                 errorOf(started.StdinPipe()),
		"StdoutPipe":                errorOf(started.StdoutPipe()),
		"StderrPipe":                errorOf(started.StderrPipe()),
		"Resize without a terminal": started.Resize(24, 80),
		"a signal without a name":   started.Signal(linux.Signal(40)),
	} {
		if err == nil {
			t.Errorf("%s of a started Cmd succeeded", name)
		}
	}
	if err := started.Wait(); err != nil {
		t.Errorf("the started program: %v", err)
	}
}

// StderrPipe carries the program's standard error, and ends with it.
func TestCmdStderrPipe(t *testing.T) {
	vm := boot(t, linux.Config{})
	cmd := vm.Command("sh", "-c", "echo to stdout; echo to stderr >&2")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(stderr)
	if err != nil || string(got) != "to stderr\n" {
		t.Errorf("the standard error: %q, %v", got, err)
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("the program: %v", err)
	}
}

// A program a signal ended is an ExitError of the signal, whose text
// (the subject here, not a way to tell errors apart) names the signal
// as os/exec's does.
func TestExitErrorNamesTheSignal(t *testing.T) {
	vm := boot(t, linux.Config{})
	err := vm.Command("sh", "-c", "kill -KILL $$").Run(context.Background())
	var exit *linux.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != -1 || exit.Signal() != linux.SIGKILL || err.Error() != "signal: SIGKILL" {
		t.Errorf("a killed program: %v (%#v)", err, exit)
	}
}

// The close of a Cmd's own StdinPipe, at the program's end, is no
// failure of its input: a second Wait, and a Wait beside a Stop, tell
// the program's end.
func TestStdinPipeClosedAtTheEndIsNoFailure(t *testing.T) {
	vm := boot(t, linux.Config{})
	ctx := context.Background()
	exited := vm.Command("sh", "-c", "exit 3")
	if _, err := exited.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := exited.Start(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		var exit *linux.ExitError
		if err := exited.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 3 {
			t.Errorf("a Wait of a program that exited with 3: %v", err)
		}
	}

	stopped := vm.Command("sleep", "30")
	if _, err := stopped.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := stopped.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- stopped.Wait() }()
	for name, err := range map[string]error{"Stop": stopped.Stop(ctx), "Wait": <-waited} {
		var exit *linux.ExitError
		if !errors.As(err, &exit) || exit.Signal() != linux.SIGTERM {
			t.Errorf("%s of a stopped program: %v, want its end by SIGTERM", name, err)
		}
	}
}

// A command whose arguments do not fit the session's frame is refused
// with E2BIG, as a host program's Start is.
func TestCommandTooLongIsE2BIG(t *testing.T) {
	vm := boot(t, linux.Config{})
	if err := vm.Command("echo", strings.Repeat("a", 70000)).Run(context.Background()); !errors.Is(err, linux.E2BIG) {
		t.Errorf("a command of 70000 bytes: %v, want E2BIG", err)
	}
}
