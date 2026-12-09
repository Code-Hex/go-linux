package linux_test

import (
	"context"
	"errors"
	"testing"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/internal/ocitest"
)

// bootWithHealthcheck boots a machine of an image whose health check
// is test.
func bootWithHealthcheck(t *testing.T, test ...string) *linux.Machine {
	t.Helper()
	config := ocitest.ARM64
	config.Config.Healthcheck = &ocitest.Healthcheck{Test: test}
	return boot(t, linux.Config{Image: loadImage(t, ocitest.Small(t, config, "checked\n"))})
}

// WaitHealthy runs a check of the form "CMD", a program with its
// arguments, until it succeeds or ctx has ended; a machine that has
// stopped cannot run it, which is its error.
func TestWaitHealthyRunsAProgramOfTheImage(t *testing.T) {
	vm := bootWithHealthcheck(t, "CMD", "/bin/sh", "-c", "test -e /tmp/ready")
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := vm.WaitHealthy(ended); !errors.Is(err, context.Canceled) {
		t.Errorf("a check that fails, with a context that has ended: %v", err)
	}
	sh(t, vm, "touch /tmp/ready")
	if err := vm.WaitHealthy(context.Background()); err != nil {
		t.Errorf("a check that succeeds: %v", err)
	}
	if err := vm.Close(); err != nil {
		t.Fatal(err)
	}
	if err := vm.WaitHealthy(context.Background()); !errors.Is(err, linux.ErrStopped) {
		t.Errorf("the check of a closed machine: %v, want ErrStopped", err)
	}
}

// A check of a form that is neither "CMD" nor "CMD-SHELL" with its
// command is refused.
func TestWaitHealthyRefusesACheckOfNoKnownForm(t *testing.T) {
	vm := bootWithHealthcheck(t, "CMD-SHELL")
	if err := vm.WaitHealthy(context.Background()); !errors.Is(err, linux.ErrHealthcheckForm) {
		t.Errorf("a check without its command: %v", err)
	}
}

// A check of NONE is docker's way of having none.
func TestWaitHealthyOfACheckOfNone(t *testing.T) {
	vm := bootWithHealthcheck(t, "NONE")
	if err := vm.WaitHealthy(context.Background()); !errors.Is(err, linux.ErrNoHealthcheck) {
		t.Errorf("a check of NONE: %v, want ErrNoHealthcheck", err)
	}
}
