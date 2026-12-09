// Command golinux runs container images and the kernel itself from the
// command line.
//
//	golinux run [flags] IMAGE [ARG...]   run an image's program, as docker run does
//	golinux run -t alpine:3.22           a shell of the image on this terminal
//	golinux pull IMAGE...                fetch images into the cache
//	golinux save -o FILE IMAGE           write an image, converted, to one file for oci.Read
//	golinux images                       list the images of the cache
//	golinux rmi IMAGE...                 remove images from the cache
//	golinux dockerd [-H ADDRESS]         serve the Docker Engine API
//	golinux console [flags]              boot the kernel on the terminal
//
// IMAGE is a reference as docker pull takes one ("alpine:3.22"), or the
// path of an archive of docker save or of an OCI image layout.
//
// run gives the program this process's standard input, output and
// error, and ends with its exit code. An interrupt (Ctrl-C) or a
// termination signal stops the program as docker stop does. The machine
// has what the flags give it and nothing else: no network unless
// --allow names what it may reach.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	stdnet "net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/engine"
	"github.com/goccy/go-linux/net"
	"github.com/goccy/go-linux/oci"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "run":
		os.Exit(run(os.Args[2:]))
	case "pull":
		os.Exit(pull(os.Args[2:]))
	case "save":
		os.Exit(save(os.Args[2:]))
	case "images":
		os.Exit(images())
	case "rmi":
		os.Exit(remove(os.Args[2:]))
	case "dockerd":
		os.Exit(dockerd(os.Args[2:]))
	case "console":
		console(os.Args[2:])
	case "version":
		os.Exit(printVersion())
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  golinux run [flags] IMAGE [ARG...]   run an image's program (golinux run -h for the flags)
  golinux pull IMAGE...                fetch images into the cache
  golinux save -o FILE IMAGE           write an image, converted, to one file that oci.Read reads (to embed in a program)
  golinux images                       list the images of the cache
  golinux rmi IMAGE...                 remove images from the cache, by reference or ID
  golinux dockerd [-H ADDRESS]         serve the Docker Engine API, for the docker command and its libraries
  golinux console [flags]              boot the kernel on the terminal
  golinux version                      print golinux's version`)
	os.Exit(2)
}

// list is a flag that may be given several times.
type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

// load is the image of a reference or of a path.
func load(ctx context.Context, image string, opts oci.Options) (*oci.Image, error) {
	if _, err := os.Stat(image); err == nil {
		return oci.Load(image, opts)
	}
	return oci.Pull(ctx, image, opts)
}

func pull(images []string) int {
	if len(images) == 0 {
		usage()
	}
	for _, name := range images {
		image, err := load(context.Background(), name, oci.Options{})
		if err != nil {
			fmt.Fprintln(os.Stderr, "golinux:", err)
			return 1
		}
		fmt.Printf("%s: %d MiB\n", name, image.Size()>>20)
		if err := image.Close(); err != nil {
			fmt.Fprintln(os.Stderr, "golinux:", err)
			return 1
		}
	}
	return 0
}

// closing closes c as a command ends, and tells a failure on standard
// error.
func closing(c io.Closer) {
	if err := c.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "golinux:", err)
	}
}

// save writes an image, converted, to one file (oci.Image.WriteTo), which
// oci.Read makes the image of again: a program that embeds the file
// carries the container it runs in its own binary.
func save(args []string) int {
	flags := flag.NewFlagSet("golinux save", flag.ExitOnError)
	output := flags.String("o", "", "the file to write")
	flags.Parse(args) //nolint:errcheck // flag.ExitOnError: Parse exits on an error
	if flags.NArg() != 1 || *output == "" {
		fmt.Fprintln(os.Stderr, "usage: golinux save -o FILE IMAGE")
		return 2
	}
	image, err := load(context.Background(), flags.Arg(0), oci.Options{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "golinux:", err)
		return 1
	}
	defer closing(image)
	file, err := os.Create(*output)
	if err != nil {
		fmt.Fprintln(os.Stderr, "golinux:", err)
		return 1
	}
	if _, err := image.WriteTo(file); err != nil {
		fmt.Fprintln(os.Stderr, "golinux:", errors.Join(err, file.Close(), os.Remove(*output)))
		return 1
	}
	if err := file.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "golinux:", errors.Join(err, os.Remove(*output)))
		return 1
	}
	return 0
}

func images() int {
	cached, err := oci.List(oci.Options{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "golinux:", err)
		return 1
	}
	fmt.Printf("%-12s  %8s  %-16s  %s\n", "ID", "SIZE", "CONVERTED", "REFERENCES")
	for _, image := range cached {
		fmt.Printf("%-12s  %5d MiB  %-16s  %s\n", image.ID[:12], image.Size>>20, image.Converted.Format("2006-01-02 15:04"), strings.Join(image.References, " "))
	}
	return 0
}

func remove(names []string) int {
	if len(names) == 0 {
		usage()
	}
	status := 0
	for _, name := range names {
		if err := oci.Remove(name, oci.Options{}); err != nil {
			fmt.Fprintln(os.Stderr, "golinux:", err)
			status = 1
		}
	}
	return status
}

// dockerd serves the Docker Engine API (package engine) until it is
// interrupted: with DOCKER_HOST set to its address, the docker command
// runs its containers as machines of this process.
func dockerd(args []string) int {
	flags := flag.NewFlagSet("golinux dockerd", flag.ExitOnError)
	address := flags.String("H", "tcp://127.0.0.1:2375", "where to listen: tcp://HOST:PORT or unix://PATH")
	flags.Parse(args) //nolint:errcheck // flag.ExitOnError: Parse exits on an error
	// As dockerd's: an address without its scheme is tcp's.
	network, where, ok := strings.Cut(*address, "://")
	if !ok {
		network, where = "tcp", *address
	}
	if network != "tcp" && network != "unix" {
		fmt.Fprintln(os.Stderr, "golinux: -H wants tcp://HOST:PORT or unix://PATH")
		return 2
	}
	listener, err := stdnet.Listen(network, where)
	if err != nil {
		fmt.Fprintln(os.Stderr, "golinux:", err)
		return 1
	}
	server := engine.New(engine.Options{})
	defer closing(server)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		closing(listener)
	}()
	fmt.Fprintf(os.Stderr, "golinux: serving the Docker Engine API; use it with DOCKER_HOST=%s://%s\n", network, where)
	if err := http.Serve(listener, server); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "golinux:", err)
		return 1
	}
	return 0
}

// stopGrace is how long a program gets to end after it was asked to.
const stopGrace = 10 * time.Second

func run(args []string) int {
	flags := flag.NewFlagSet("golinux run", flag.ExitOnError)
	var publish, volumes, env, allow list
	flags.Var(&publish, "p", "publish a port: [HOST:]HOSTPORT:PORT[/udp], on 127.0.0.1 unless HOST is given (repeatable)")
	flags.Var(&volumes, "v", "mount a host directory: HOSTDIR:PATH[:ro] (repeatable)")
	flags.Var(&env, "e", "set an environment variable: KEY=VALUE (repeatable)")
	flags.Var(&allow, "allow", "let the machine reach a host: NAME[:PORT], or * for every host (repeatable; default: no network)")
	workdir := flags.String("w", "", "working directory (default: the image's)")
	user := flags.String("u", "", "user (default: the image's)")
	memory := flags.Uint64("m", 512, "memory of the machine in MiB")
	entrypoint := flags.String("entrypoint", "", "run this program instead of the image's entrypoint")
	terminal := flags.Bool("t", false, "run the program on a terminal, for a shell or another program that is used by hand")
	flags.Bool("i", false, "accepted for docker's sake: the program always has this process's standard input")
	flags.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: golinux run [flags] IMAGE [ARG...]")
		flags.PrintDefaults()
	}
	flags.Parse(args) //nolint:errcheck // flag.ExitOnError: Parse exits on an error
	if flags.NArg() == 0 {
		flags.Usage()
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "golinux:", err)
		return 125
	}

	config := linux.Config{
		Process: linux.ProcessConfig{Env: env, WorkDir: *workdir, User: *user},
		Limits:  linux.Limits{MemoryBytes: *memory << 20},
	}
	for _, spec := range allow {
		rule, err := allowRule(spec)
		if err != nil {
			return fail(err)
		}
		config.Network.Allow = append(config.Network.Allow, rule)
	}
	for _, spec := range volumes {
		v, err := parseVolume(spec)
		if err != nil {
			return fail(err)
		}
		// As docker run's: a host directory that is not there is made.
		if err := os.MkdirAll(v.host, 0o755); err != nil {
			return fail(err)
		}
		dir, err := linux.OpenHostDir(v.host)
		if err != nil {
			return fail(err)
		}
		defer closing(dir)
		config.Mounts = append(config.Mounts, linux.Mount{Path: v.guest, FS: dir, ReadOnly: v.readOnly})
	}
	var ports []port
	for _, spec := range publish {
		p, err := parsePort(spec)
		if err != nil {
			return fail(err)
		}
		ports = append(ports, p)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	image, err := load(ctx, flags.Arg(0), oci.Options{})
	if err != nil {
		return fail(err)
	}
	defer closing(image)
	config.Image = image
	vm, err := linux.New(config)
	if err != nil {
		return fail(err)
	}
	defer closing(vm)
	var publishing []*linux.PublishedPort
	for _, p := range ports {
		published, err := vm.Publish(p.network, p.host, p.guest)
		if err != nil {
			return fail(err)
		}
		publishing = append(publishing, published)
		address := published.Addr()
		fmt.Fprintf(os.Stderr, "golinux: %s %s -> %s\n", p.network, address, p.guest)
	}

	program := vm.Entrypoint(flags.Args()[1:]...)
	if *entrypoint != "" {
		program = vm.Command(*entrypoint, flags.Args()[1:]...)
	}
	program.Stdin, program.Stdout, program.Stderr = os.Stdin, os.Stdout, os.Stderr
	followsWindow := false
	if *terminal {
		program.Terminal = &linux.Terminal{Term: os.Getenv("TERM")}
		stdin := int(os.Stdin.Fd())
		if rows, cols, ok := terminalSize(stdin); ok {
			program.Terminal.Rows, program.Terminal.Cols = rows, cols
		}
		// This side's terminal passes every key on as it is: the
		// guest's terminal is the one that gives the keys their
		// meaning. (Without a terminal on this side, the program has
		// its own all the same.)
		if restore, err := rawTerminal(stdin); err == nil {
			defer restore()
			followsWindow = true
		}
	}
	if err := program.Start(context.Background()); err != nil {
		return fail(err)
	}
	if followsWindow {
		// The program's window follows this side's from its start on:
		// Resize is a started program's. The size is given once more
		// after the handler is in place, for a change during the start.
		stdin := int(os.Stdin.Fd())
		resize := func() {
			if rows, cols, ok := terminalSize(stdin); ok {
				// A program that has ended has no size to take: its
				// end is Wait's to tell.
				program.Resize(rows, cols) //nolint:errcheck // see above
			}
		}
		onResize(resize)
		resize()
	}
	ended := make(chan error, 1)
	go func() { ended <- program.Wait() }()
	select {
	case err = <-ended:
	case <-ctx.Done():
		// Asked to end: the program is, and killed if it takes too
		// long. A second signal ends this process at once.
		stop()
		grace, cancel := context.WithTimeout(context.Background(), stopGrace)
		// Stop's result is the program's end, which ended gives.
		go program.Stop(grace) //nolint:errcheck // see above
		err = <-ended
		cancel()
	}
	// As docker's: the end of the program ends the image's others, and
	// what they sent through a published port reaches its client
	// before the machine closes. An interrupt now ends this process at
	// once, as a second one does while the program ends.
	stop()
	var exit *linux.ExitError
	if err == nil || errors.As(err, &exit) {
		finish, cancel := context.WithTimeout(context.Background(), stopGrace)
		var ending error
		if err := vm.KillImagePrograms(finish); err != nil {
			ending = err
		}
		for _, published := range publishing {
			if err := published.Shutdown(finish); err != nil {
				ending = errors.Join(ending, fmt.Errorf("the published port %s: %w", published.Addr(), err))
			}
		}
		cancel()
		if ending != nil {
			// The program's end is still run's to tell: this is told
			// beside it.
			fmt.Fprintf(os.Stderr, "golinux: %v\n", ending)
		}
	}
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit) && exit.Signal() != 0:
		return 128 + int(exit.Signal())
	case errors.As(err, &exit):
		return exit.ExitCode()
	}
	return fail(err)
}

// port is a port to publish.
type port struct {
	network, host, guest string
}

// parsePort reads [HOST:]HOSTPORT:PORT[/udp].
func parsePort(spec string) (port, error) {
	bad := fmt.Errorf("-p %s: want [HOST:]HOSTPORT:PORT[/udp]", spec)
	p := port{network: "tcp"}
	rest, network, hasNetwork := strings.Cut(spec, "/")
	if hasNetwork {
		if network != "tcp" && network != "udp" {
			return p, bad
		}
		p.network = network
	}
	// The guest's port is the last part, the host's port the one
	// before; what is before that is the host's address, which may
	// have colons of its own in brackets.
	last := strings.LastIndexByte(rest, ':')
	if last < 0 {
		return p, bad
	}
	guestPort, hostPart := rest[last+1:], rest[:last]
	host, hostPort := "127.0.0.1", hostPart
	if i := strings.LastIndexByte(hostPart, ':'); i >= 0 {
		host, hostPort = strings.Trim(hostPart[:i], "[]"), hostPart[i+1:]
	}
	for _, number := range []string{guestPort, hostPort} {
		if n, err := strconv.Atoi(number); err != nil || n < 0 || n > 65535 {
			return p, bad
		}
	}
	if host == "" || guestPort == "0" {
		return p, bad
	}
	p.host = netJoin(host, hostPort)
	p.guest = netJoin("127.0.0.1", guestPort)
	return p, nil
}

// netJoin is an address of a host and a port.
func netJoin(host, port string) string {
	if strings.Contains(host, ":") {
		return "[" + host + "]:" + port
	}
	return host + ":" + port
}

// volume is a host directory to mount.
type volume struct {
	host, guest string
	readOnly    bool
}

// parseVolume reads HOSTDIR:PATH[:ro].
func parseVolume(spec string) (volume, error) {
	parts := strings.Split(spec, ":")
	bad := fmt.Errorf("-v %s: want HOSTDIR:PATH[:ro]", spec)
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || !strings.HasPrefix(parts[1], "/") {
		return volume{}, bad
	}
	// As docker's: a source that is a relative path (./ or ../) is made
	// absolute; any other that is no absolute path names a volume, which
	// golinux has none of.
	host := parts[0]
	if host == "." || host == ".." || strings.HasPrefix(host, "./") || strings.HasPrefix(host, "../") {
		absolute, err := filepath.Abs(host)
		if err != nil {
			return volume{}, err
		}
		host = absolute
	}
	if !filepath.IsAbs(host) {
		return volume{}, fmt.Errorf("-v %s: named volumes are not served; HOSTDIR is a host directory's path", spec)
	}
	v := volume{host: host, guest: parts[1]}
	if len(parts) == 3 {
		switch parts[2] {
		case "ro":
			v.readOnly = true
		case "rw":
		default:
			return volume{}, bad
		}
	}
	return v, nil
}

// allowRule reads NAME[:PORT] or *.
func allowRule(spec string) (*net.AllowPolicy, error) {
	if spec == "*" {
		return net.AllowAll(), nil
	}
	host, port, hasPort := strings.Cut(spec, ":")
	if host == "" {
		return nil, fmt.Errorf("--allow %s: want NAME[:PORT] or *", spec)
	}
	rule := net.Allow(host)
	if hasPort {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("--allow %s: want NAME[:PORT] or *", spec)
		}
		rule = rule.Port(n)
	}
	return rule, nil
}
