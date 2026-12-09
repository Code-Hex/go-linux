package oci_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/internal/ocitest"
	"github.com/goccy/go-linux/oci"
)

type built = ocitest.Image

// options keeps a test's converted images in a directory of its own.
func options(t *testing.T) oci.Options { return oci.Options{CacheDir: t.TempDir()} }

// boot boots a machine on an image.
func boot(t *testing.T, image *oci.Image, config linux.Config) *linux.Machine {
	t.Helper()
	config.Image = image
	if config.Limits.MemoryBytes == 0 {
		config.Limits.MemoryBytes = 128 << 20
	}
	vm, err := linux.New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := vm.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return vm
}

// load loads the image of an archive or layout, closed with the test.
func load(t *testing.T, path string, opts oci.Options) *oci.Image {
	t.Helper()
	image, err := oci.Load(path, opts)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, image)
	return image
}

// closeNow closes c, failing the test if Close fails.
func closeNow(t testing.TB, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
}

// closeAtEnd closes c when the test ends, failing the test if Close
// fails.
func closeAtEnd(t testing.TB, c io.Closer) {
	t.Helper()
	t.Cleanup(func() { closeNow(t, c) })
}

// errorKind tells a failure by its structure: a sentinel errors.Is
// finds, or an error type errors.As finds. The zero errorKind is any
// error, for a failure the package gives no structure to tell it by.
type errorKind func(error) bool

// is is the failure of a sentinel error.
func is(target error) errorKind { return func(err error) bool { return errors.Is(err, target) } }

// as is the failure of an error type.
func as[T error]() errorKind {
	return func(err error) bool {
		var target T
		return errors.As(err, &target)
	}
}

// padded is a JSON object of a document with a member that makes it
// larger than an image's documents may be (8 MiB): a document that
// would be read well but for its size.
func padded(t *testing.T, doc []byte) []byte {
	t.Helper()
	end := bytes.LastIndexByte(doc, '}')
	if end < 0 {
		t.Fatalf("not a JSON object: %s", doc)
	}
	return slices.Concat(doc[:end], []byte(`,"padding":"`), bytes.Repeat([]byte("a"), 8<<20), []byte(`"}`))
}

// matches reports whether err is a failure of the kind.
func (k errorKind) matches(err error) bool { return err != nil && (k == nil || k(err)) }

// drain reads r to its end in a goroutine of its own, and then sends
// the error of the reading, nil at the end of r.
func drain(r io.Reader) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, r)
		done <- err
	}()
	return done
}

// sh runs a script in the machine and returns its standard output,
// failing the test unless it exits with code 0.
func sh(t *testing.T, vm *linux.Machine, script string) string {
	t.Helper()
	res, err := vm.Exec(context.Background(), "sh", "-c", script)
	if err != nil {
		t.Fatalf("%s: %v", script, err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("%s: exit code %d, stderr %q", script, res.ExitCode, res.Stderr)
	}
	return res.Stdout
}
