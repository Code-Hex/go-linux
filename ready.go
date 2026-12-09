package linux

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// readyRetry is how long the waits for a machine's programs pause
// between two looks.
const readyRetry = 50 * time.Millisecond

// WaitFor waits until a server of the guest takes connections at an
// address: it returns nil once a connection as Dial makes it succeeds,
// and ctx's error if ctx ends first. For datagrams ("udp") there is
// nothing to wait for: a datagram socket connects to any address.
func (vm *Machine) WaitFor(ctx context.Context, network, address string) error {
	for {
		conn, err := vm.Dial(ctx, network, address)
		if err == nil {
			return conn.Close()
		}
		// A machine that has ended will take none.
		if errors.Is(err, ErrStopped) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("linux: no server at %s of the guest yet (%w): %w", address, err, ctx.Err())
		case <-time.After(readyRetry):
		}
	}
}

// ErrNoHealthcheck reports a machine whose image names no health check.
var ErrNoHealthcheck = errors.New("linux: the machine's image has no health check")

// ErrHealthcheckForm reports an image's health check of a form that is
// neither CMD and its program nor CMD-SHELL and its command.
var ErrHealthcheckForm = errors.New("linux: the image's health check is of no known form")

// WaitHealthy waits until the health check of the machine's container
// image succeeds: it runs the check, as a program of the image, again
// and again until it exits with code 0, and returns ctx's error if ctx
// ends first. The times an image names for docker's own checking are
// not kept to: the wait is for the first success.
func (vm *Machine) WaitHealthy(ctx context.Context) error {
	image, ok := vm.config.Image.(OCIImage)
	if !ok || image.Config().Healthcheck == nil {
		return ErrNoHealthcheck
	}
	test := image.Config().Healthcheck.Test
	var args []string
	switch {
	case len(test) == 0 || test[0] == "NONE":
		// As docker's: a check of NONE, or of no test, is none.
		return ErrNoHealthcheck
	case len(test) >= 2 && test[0] == "CMD":
		args = test[1:]
	case len(test) == 2 && test[0] == "CMD-SHELL":
		args = []string{"/bin/sh", "-c", test[1]}
	default:
		return fmt.Errorf("%w: %q", ErrHealthcheckForm, test)
	}
	for {
		err := vm.Command(args[0], args[1:]...).Run(ctx)
		var failed *ExitError
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return fmt.Errorf("linux: the image's health check has not succeeded yet: %w", ctx.Err())
		case !errors.As(err, &failed):
			// The check could not run at all.
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("linux: the image's health check has not succeeded yet (%w): %w", err, ctx.Err())
		case <-time.After(readyRetry):
		}
	}
}
