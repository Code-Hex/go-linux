package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-linux/internal/ocitest"
)

// asCommand is the variable that makes the test binary golinux itself:
// a process of it with the variable set runs main with its arguments.
const asCommand = "GOLINUX_TEST_RUN_AS_COMMAND"

// TestMain runs the command itself in a process that command started,
// and the tests in every other.
func TestMain(m *testing.M) {
	if os.Getenv(asCommand) != "" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// command runs golinux with args in a process of its own, as a user
// runs it, with stdin as its standard input: the way to test what ends
// the process (main, usage, the console). It returns the exit code and
// what the command wrote.
func command(t *testing.T, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), asCommand+"=1")
	cmd.Stdin = strings.NewReader(stdin)
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		code = exit.ExitCode()
	default:
		t.Fatalf("golinux %q: %v", args, err)
	}
	return code, out.String(), errs.String()
}

// standardFiles are this process's standard input, output and error.
type standardFiles struct{ stdin, stdout, stderr *os.File }

// swapStandardFiles makes files this process's standard input, output
// and error, and returns what puts the old ones back.
func swapStandardFiles(files standardFiles) (restore func()) {
	saved := standardFiles{os.Stdin, os.Stdout, os.Stderr}
	os.Stdin, os.Stdout, os.Stderr = files.stdin, files.stdout, files.stderr
	return func() { os.Stdin, os.Stdout, os.Stderr = saved.stdin, saved.stdout, saved.stderr }
}

// call calls a subcommand's function as main does, with stdin as this
// process's standard input and its standard output and error going to
// files of the test, and returns the exit code and what was written.
func call(t *testing.T, stdin string, subcommand func() int) (code int, stdout, stderr string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "stdin"), []byte(stdin), 0o644); err != nil {
		t.Fatal(err)
	}
	var files standardFiles
	for name, file := range map[string]**os.File{"stdin": &files.stdin, "stdout": &files.stdout, "stderr": &files.stderr} {
		var err error
		if *file, err = os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	restore := swapStandardFiles(files)
	// A command that does not end is interrupted, as a user would, and
	// is a failure, not a wait for the test's timeout.
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer restore()
		code = subcommand()
	}()
	select {
	case <-done:
	case <-time.After(testDeadline):
		t.Errorf("the command did not end in %v", testDeadline)
		interruptUntil(t, done)
		select {
		case <-done:
		default:
			// It still runs with this test's files as its own.
			t.FailNow()
		}
	}
	for _, file := range []*os.File{files.stdin, files.stdout, files.stderr} {
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return code, readFile(t, filepath.Join(dir, "stdout")), readFile(t, filepath.Join(dir, "stderr"))
}

// readFile is the content of a file.
func readFile(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

// useTestCache points the user's cache directory, where the command
// keeps its images, at a directory of the test's.
func useTestCache(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
}

// testImage is the test image as an OCI image layout, a path the
// command takes for an image.
func testImage(t *testing.T) string {
	t.Helper()
	return ocitest.Layout(t, map[string]*ocitest.Image{"linux/arm64": ocitest.TestImage(t)})
}
