//go:build darwin || linux

package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"unsafe"
)

// rawTerminal puts the terminal of a descriptor into the mode in which
// every key goes to the reader as it is typed, unechoed and without
// meaning to this side (a guest's terminal gives the keys their
// meaning), and returns what puts it back. It fails for a descriptor
// that is no terminal.
func rawTerminal(fd int) (restore func(), err error) {
	var saved syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), getTermios, uintptr(unsafe.Pointer(&saved))); errno != 0 {
		return nil, errno
	}
	raw := saved
	raw.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	raw.Oflag &^= syscall.OPOST
	raw.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Cflag &^= syscall.CSIZE | syscall.PARENB
	raw.Cflag |= syscall.CS8
	raw.Cc[syscall.VMIN], raw.Cc[syscall.VTIME] = 1, 0
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), setTermios, uintptr(unsafe.Pointer(&raw))); errno != 0 {
		return nil, errno
	}
	return func() {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), setTermios, uintptr(unsafe.Pointer(&saved))); errno != 0 {
			fmt.Fprintln(os.Stderr, "golinux: restoring the terminal:", errno)
		}
	}, nil
}

// terminalSize is the size of a terminal's window in characters.
func terminalSize(fd int) (rows, cols int, ok bool) {
	// struct winsize: rows, columns, and the size in pixels.
	var size [4]uint16
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&size))); errno != 0 {
		return 0, 0, false
	}
	return int(size[0]), int(size[1]), size[0] > 0 && size[1] > 0
}

// onResize calls changed whenever the terminal's window changes its
// size.
func onResize(changed func()) {
	resized := make(chan os.Signal, 1)
	signal.Notify(resized, syscall.SIGWINCH)
	go func() {
		for range resized {
			changed()
		}
	}()
}
