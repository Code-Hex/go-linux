package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// console boots the kernel with this process's standard input and
// output for the guest's console, the -image file as its disk, and
// ends with the kernel's end.
func TestConsoleBootsTheKernelOnTheTerminal(t *testing.T) {
	disk := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(disk, make([]byte, 8<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := command(t, "echo \"sectors of the disk: $(cat /sys/class/block/wda/size)\"; echo sum=$((6*7)); poweroff -f\n",
		"console", "-mem", "128", "-timeout", "10m", "-image", disk)
	// It tells of the kernel's end on its standard error.
	if code != 0 || stderr == "" {
		t.Errorf("console: exit code %d, stderr %q", code, stderr)
	}
	for _, shown := range []string{"sectors of the disk: 16\r\n", "sum=42\r\n"} {
		if !strings.Contains(stdout, shown) {
			t.Errorf("the console lacks %q:\n%s", shown, stdout)
		}
	}
}

// A kernel that panics, which its console shows, ends console with 1.
func TestConsoleEndsWithAKernelPanic(t *testing.T) {
	code, stdout, stderr := command(t, "", "console", "-mem", "128", "-append", "console=hvc0 rdinit=/does-not-exist panic=-1")
	if code != 1 || !strings.Contains(stdout, "Kernel panic - not syncing") || stderr == "" {
		t.Errorf("console of a kernel that panics: exit code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// What console cannot boot it says, and ends with 1: too little
// memory, an image that is not there or is no disk.
func TestConsoleRefusesWhatItCannotBoot(t *testing.T) {
	notADisk := filepath.Join(t.TempDir(), "not-a-disk")
	if err := os.WriteFile(notADisk, []byte("not a multiple of a sector\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-mem", "1"},
		{"-image", filepath.Join(t.TempDir(), "missing.img")},
		{"-image", notADisk},
	} {
		code, stdout, stderr := command(t, "", append([]string{"console"}, args...)...)
		if code != 1 || stdout != "" || stderr == "" {
			t.Errorf("console %q: exit code %d, stdout %q, stderr %q", args, code, stdout, stderr)
		}
	}
}
