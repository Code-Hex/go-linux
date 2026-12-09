package main

import (
	"bytes"
	"os"
	"syscall"
	"testing"
	"unsafe"
)

// openPseudoTerminal opens a pseudo-terminal: the controller's end,
// which plays the user's terminal, and the terminal a program has.
func openPseudoTerminal(t *testing.T) (controller, terminal *os.File) {
	t.Helper()
	controller, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []uintptr{syscall.TIOCPTYGRANT, syscall.TIOCPTYUNLK} {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, controller.Fd(), request, 0); errno != 0 {
			t.Fatal(errno)
		}
	}
	var name [128]byte
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, controller.Fd(), syscall.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name))); errno != 0 {
		t.Fatal(errno)
	}
	path, _, _ := bytes.Cut(name[:], []byte{0})
	terminal, err = os.OpenFile(string(path), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	return controller, terminal
}
