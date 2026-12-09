//go:build darwin || linux

package main

import (
	"io"
	"os"
	"syscall"
	"testing"
	"unsafe"
)

// setWindowSize sets the size of a pseudo-terminal's window, as the
// user's terminal does when its window changes.
func setWindowSize(t *testing.T, controller *os.File, rows, cols uint16) {
	t.Helper()
	// struct winsize: rows, columns, and the size in pixels.
	size := [4]uint16{rows, cols, 0, 0}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, controller.Fd(), syscall.TIOCSWINSZ, uintptr(unsafe.Pointer(&size))); errno != 0 {
		t.Fatal(errno)
	}
}

// terminalSettings are a terminal's settings.
func terminalSettings(t *testing.T, terminal *os.File) syscall.Termios {
	t.Helper()
	var settings syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, terminal.Fd(), getTermios, uintptr(unsafe.Pointer(&settings))); errno != 0 {
		t.Fatal(errno)
	}
	return settings
}

// With a terminal on this side, run -t passes every key on as it is:
// the terminal is raw while the program runs, and as it was after it.
// The program's terminal has the size of this side's window.
func TestRunOnATerminalOfThisSide(t *testing.T) {
	useTestCache(t)
	image := testImage(t)
	controller, terminal := openPseudoTerminal(t)
	t.Cleanup(func() {
		// The controller first: the program's input, which reads the
		// terminal, ends with it.
		for _, file := range []*os.File{controller, terminal} {
			if err := file.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	setWindowSize(t, controller, 33, 101)
	before := terminalSettings(t, terminal)
	ran := startRunWithInput(t, terminal, "-t", image, `stty size; echo ready; read line; echo "read: $line"`)
	if first, second := ran.line(), ran.line(); first != "33 101\r\n" || second != "ready\r\n" {
		t.Fatalf("the program's first lines: %q, %q", first, second)
	}
	if raw := terminalSettings(t, terminal); raw.Lflag&(syscall.ECHO|syscall.ICANON|syscall.ISIG) != 0 || raw.Oflag&syscall.OPOST != 0 || raw.Iflag&syscall.ICRNL != 0 {
		t.Errorf("this side's terminal while the program runs: %+v", raw)
	}
	// The user types a line, ended by the key Enter, which the
	// machine's terminal shows and gives the program.
	if _, err := io.WriteString(controller, "typed\r"); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := ran.end(); code != 0 || stdout != "typed\r\nread: typed\r\n" || stderr != "" {
		t.Errorf("run -t after a line was typed: exit code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if after := terminalSettings(t, terminal); after != before {
		t.Errorf("this side's terminal after run: %+v; before: %+v", after, before)
	}
}

// The program's window follows this side's: a change of this side's
// window, which the process learns of by SIGWINCH, resizes the
// program's terminal, whose program learns of it by its own SIGWINCH.
func TestRunFollowsTheWindowOfThisSide(t *testing.T) {
	useTestCache(t)
	image := testImage(t)
	controller, terminal := openPseudoTerminal(t)
	t.Cleanup(func() {
		for _, file := range []*os.File{controller, terminal} {
			if err := file.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	setWindowSize(t, controller, 33, 101)
	ran := startRunWithInput(t, terminal, "-t", image, `trap 'stty size; exit 0' WINCH; stty size; echo ready; while :; do sleep 1; done`)
	if first, second := ran.line(), ran.line(); first != "33 101\r\n" || second != "ready\r\n" {
		t.Fatalf("the program's first lines: %q, %q", first, second)
	}
	setWindowSize(t, controller, 40, 120)
	if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := ran.end(); code != 0 || stdout != "40 120\r\n" || stderr != "" {
		t.Errorf("run -t after the window changed: exit code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}
