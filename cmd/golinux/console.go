package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/goccy/go-linux/internal/kernel"
)

// console boots the kernel on the terminal: the guest's console is this
// process's standard input and output.
func console(args []string) {
	flags := flag.NewFlagSet("golinux console", flag.ExitOnError)
	memMiB := flags.Uint64("mem", 256, "guest memory in MiB")
	cmdline := flags.String("append", "", "kernel command line (default: the bundle's)")
	timeout := flags.Duration("timeout", 0, "stop the guest after this long (0: never)")
	image := flags.String("image", "", "distro image file (erofs or ext4 labelled kwroot), attached read-only as /dev/wda")
	flags.Parse(args) //nolint:errcheck // flag.ExitOnError: Parse exits on an error

	var disks []kernel.Disk
	if *image != "" {
		f, err := os.Open(*image)
		if err != nil {
			fmt.Fprintln(os.Stderr, "golinux:", err)
			os.Exit(1)
		}
		defer closing(f)
		st, err := f.Stat()
		if err != nil {
			fmt.Fprintln(os.Stderr, "golinux:", err)
			os.Exit(1)
		}
		disks = append(disks, kernel.Disk{Reader: f, Size: st.Size()})
	}

	k, err := kernel.New(kernel.Config{
		MemoryBytes: *memMiB << 20,
		Cmdline:     *cmdline,
		Disks:       disks,
		Console:     os.Stdout,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "golinux:", err)
		os.Exit(1)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if *timeout > 0 {
		var cancelTimeout context.CancelFunc
		ctx, cancelTimeout = context.WithTimeout(ctx, *timeout)
		defer cancelTimeout()
	}

	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				k.Input(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	start := time.Now()
	res, err := k.Run(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "\ngolinux:", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "\ngolinux: kernel ended after %s: kind=%d code=%d %s\n", time.Since(start).Round(time.Millisecond), res.Kind, res.Code, res.Message)
	if res.Kind == kernel.ExitPanic {
		os.Exit(1)
	}
}
