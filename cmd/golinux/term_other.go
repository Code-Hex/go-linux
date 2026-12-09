//go:build !darwin && !linux

package main

import "errors"

// rawTerminal is not available on this system: run -t gives the
// program a terminal of the default size, with this side's keys as
// this side's terminal passes them on.
func rawTerminal(int) (func(), error) {
	return nil, errors.New("terminals are not handled on this system")
}

func terminalSize(int) (rows, cols int, ok bool) { return 0, 0, false }

func onResize(func()) {}
