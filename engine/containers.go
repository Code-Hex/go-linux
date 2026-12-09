package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdnet "net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/oci"
)

// portBinding is where a port is published on the host.
type portBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// containerPort is a port of a container: its number and protocol.
type containerPort struct {
	number   uint16
	protocol string // "tcp" or "udp"
}

// parseContainerPort reads a port as the API names one: NUMBER or
// NUMBER/PROTOCOL, tcp when it names none.
func parseContainerPort(name string) (containerPort, error) {
	number, protocol, _ := strings.Cut(name, "/")
	if protocol == "" {
		protocol = "tcp"
	}
	n, err := strconv.ParseUint(number, 10, 16)
	if err != nil || n == 0 || (protocol != "tcp" && protocol != "udp") {
		return containerPort{}, badRequest("the port %q is not NUMBER, NUMBER/tcp or NUMBER/udp", name)
	}
	return containerPort{uint16(n), protocol}, nil
}

// name is the port as the API names it: "80/tcp".
func (p containerPort) name() string { return strconv.Itoa(int(p.number)) + "/" + p.protocol }

// publishedPort is a port of a container published at an address of
// the host.
type publishedPort struct {
	containerPort
	hostIP   string
	hostPort uint16
}

// createRequest is what a client says of a container it creates: the
// members of the API's request this package takes.
type createRequest struct {
	Hostname     string              `json:"Hostname"`
	User         string              `json:"User"`
	AttachStdin  bool                `json:"AttachStdin"`
	Tty          bool                `json:"Tty"`
	OpenStdin    bool                `json:"OpenStdin"`
	StdinOnce    bool                `json:"StdinOnce"`
	Env          []string            `json:"Env"`
	Cmd          []string            `json:"Cmd"`
	Image        string              `json:"Image"`
	WorkingDir   string              `json:"WorkingDir"`
	Entrypoint   []string            `json:"Entrypoint"`
	Labels       map[string]string   `json:"Labels"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts"`
	StopSignal   string              `json:"StopSignal"`
	HostConfig   struct {
		Binds           []string                 `json:"Binds"`
		NetworkMode     string                   `json:"NetworkMode"`
		PortBindings    map[string][]portBinding `json:"PortBindings"`
		PublishAllPorts bool                     `json:"PublishAllPorts"`
		AutoRemove      bool                     `json:"AutoRemove"`
		Memory          int64                    `json:"Memory"`
		Mounts          []mountRequest           `json:"Mounts"`
	} `json:"HostConfig"`
	NetworkingConfig struct {
		EndpointsConfig map[string]endpointRequest `json:"EndpointsConfig"`
	} `json:"NetworkingConfig"`
}

// endpointRequest is what a container is on a network of its
// NetworkingConfig: the other names it has there (docker run
// --network-alias; compose's service names).
type endpointRequest struct {
	Aliases []string `json:"Aliases"`
}

// aliasesOn are the aliases a container has on a network, by the name
// or the ID its request knows the network by.
func (c *container) aliasesOn(on *network) []string {
	var aliases []string
	for name, endpoint := range c.request.NetworkingConfig.EndpointsConfig {
		if name == on.name || name == on.id {
			aliases = append(aliases, endpoint.Aliases...)
		}
	}
	return aliases
}

// mountRequest is a mount of the API's HostConfig.Mounts (docker run
// --mount): of its types, bind is served.
type mountRequest struct {
	Type     string `json:"Type"`
	Source   string `json:"Source"`
	Target   string `json:"Target"`
	ReadOnly bool   `json:"ReadOnly"`
}

// container is one container: a machine on its image, once started,
// and the image's program in it.
type container struct {
	id, name string
	request  createRequest
	image    *oci.Image
	imageID  string
	created  time.Time
	server   *Server

	mu sync.Mutex
	// vm is the container's machine, from its first start to its
	// removal: a container that has exited keeps its files.
	vm *linux.Machine
	// program is the image's program of the last start and out what it
	// wrote. A container with an input has a pipe for it from before
	// its start, since a client may attach and write first: stdin is
	// where the input is written, and input where the program of the
	// next start reads it.
	program *linux.Cmd
	out     *output
	stdin   *io.PipeWriter
	input   *io.PipeReader
	// state is "created", "running", "exited", or "removing" for one
	// removed when it ended, until its removal.
	state    string
	exitCode int
	started  time.Time
	finished time.Time
	// ended is closed when the program of the last start has ended,
	// next when the next start has started (and is replaced then), and
	// removed when the container is no more.
	ended   chan struct{}
	next    chan struct{}
	removed chan struct{}
	// ports are the addresses the container's ports are published at.
	ports []publishedPort
	// dirs are the host's directories its machine mounts: they are
	// closed after the machine, and nothing else holds them.
	dirs []*linux.HostDir
	// restarting says that a restart stops the program: the container
	// is kept though it is removed when it ends, as docker's.
	restarting bool
	// network is the network its machine joined, nil for none: the
	// machine stays on it, and a network made again under its name is
	// another, which the name does not tell.
	network *network
}

func (c *container) running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state == "running"
}

// release ends the container's machine and lets go of its image and
// directories.
func (c *container) release() error {
	c.mu.Lock()
	vm, dirs := c.vm, c.dirs
	program, running, ended := c.program, c.state == "running", c.ended
	c.vm, c.dirs = nil, nil
	// The removal is known before anything is let go: a start or a copy
	// that comes for the container now finds it removed.
	select {
	case <-c.removed:
	default:
		close(c.removed)
	}
	c.mu.Unlock()
	if running {
		// As docker's: a running container that is removed is killed,
		// and ends as one killed does (137), before its machine goes.
		// A program that ends before the kill takes none.
		program.Signal(linux.SIGKILL) //nolint:errcheck // see above
		select {
		case <-ended:
		case <-time.After(killWait):
		}
	}
	var err error
	if vm != nil {
		err = vm.Close()
	}
	for _, dir := range dirs {
		err = errors.Join(err, dir.Close())
	}
	return errors.Join(err, c.image.Close())
}

// find is the container of an ID, of the start of one that only one
// container has, or of a name.
func (s *Server) find(name string) (*container, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var matched []*container
	for id, c := range s.containers {
		if id == name || c.name == strings.TrimPrefix(name, "/") {
			return c, nil
		}
		if name != "" && strings.HasPrefix(id, name) {
			matched = append(matched, c)
		}
	}
	if len(matched) == 1 {
		return matched[0], nil
	}
	return nil, notFound("No such container: %s", name)
}

func (s *Server) containerCreate(w http.ResponseWriter, r *http.Request) error {
	var request createRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&request); err != nil {
		return badRequest("the request: %v", err)
	}
	image, cached, err := s.cachedImage(request.Image)
	if err != nil {
		return err
	}
	c := &container{
		id: newID(), name: r.URL.Query().Get("name"), request: request, image: image, imageID: cached.ID,
		created: time.Now(), server: s, state: "created", out: newOutput(), next: make(chan struct{}), removed: make(chan struct{}),
	}
	if c.name == "" {
		c.name = "machine-" + c.id[:12]
	}
	// As docker's: a container without a program, and what cannot be a
	// bind, a published port or a stop signal, are refused when the
	// container is made.
	if len(c.command()) == 0 {
		return errors.Join(badRequest("no command specified"), image.Close())
	}
	if err := request.valid(); err != nil {
		return errors.Join(err, image.Close())
	}
	if _, err := s.networkOf(&request); err != nil {
		return errors.Join(err, image.Close())
	}
	if request.OpenStdin {
		c.input, c.stdin = io.Pipe()
	}
	s.mu.Lock()
	for _, other := range s.containers {
		if other.name == c.name {
			s.mu.Unlock()
			return errors.Join(conflict("Conflict. The container name %q is already in use by container %q.", "/"+c.name, other.id), image.Close())
		}
	}
	s.containers[c.id] = c
	s.mu.Unlock()
	return reply(w, http.StatusCreated, map[string]any{"Id": c.id, "Warnings": []string{}})
}

// valid says what of the request cannot be, if anything.
func (request *createRequest) valid() error {
	for _, text := range request.HostConfig.Binds {
		if _, err := parseBind(text); err != nil {
			return err
		}
	}
	for name, list := range request.HostConfig.PortBindings {
		if _, err := parseContainerPort(name); err != nil {
			return err
		}
		for _, binding := range list {
			if binding.HostPort == "" {
				continue
			}
			if _, err := strconv.ParseUint(binding.HostPort, 10, 16); err != nil {
				return badRequest("the host port %q of %s is not a port", binding.HostPort, name)
			}
		}
	}
	if text := request.StopSignal; text != "" {
		if _, err := linux.ParseSignal(text); err != nil {
			return badRequest("%v", err)
		}
	}
	// As docker's: a bind mount's source is a directory that is there;
	// volumes and tmpfs, which this engine has none of, are refused.
	for _, m := range request.HostConfig.Mounts {
		if m.Type != "bind" {
			return badRequest("mounts of type %q are not served; bind mounts are", m.Type)
		}
		if !filepath.IsAbs(m.Source) || !path.IsAbs(m.Target) {
			return badRequest("the bind mount of %q at %q: both are absolute paths", m.Source, m.Target)
		}
		if info, err := os.Stat(m.Source); err != nil || !info.IsDir() {
			return badRequest("invalid mount config for type \"bind\": bind source path is no directory: %s", m.Source)
		}
	}
	return nil
}

// networkOf is the network of this package the container is to be on,
// or nil for docker's own (none of this package's).
func (s *Server) networkOf(request *createRequest) (*network, error) {
	names := []string{request.HostConfig.NetworkMode}
	for name := range request.NetworkingConfig.EndpointsConfig {
		names = append(names, name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, name := range names {
		switch name {
		case "", "default", "bridge", "host", "none":
			continue
		}
		for _, n := range s.networks {
			if n.name == name || n.id == name {
				// docker's own networks, named by their IDs, are the
				// default one here.
				if predefined[n.name] != "" {
					return nil, nil
				}
				return n, nil
			}
		}
		return nil, notFound("network %s not found", name)
	}
	return nil, nil
}

// program is the program a container runs and its arguments: the
// image's entrypoint and arguments, each of which the container's own
// replaces. A container with an entrypoint of its own has none of the
// image's arguments.
func (c *container) command() []string {
	said := c.image.Config()
	entrypoint, args := said.Entrypoint, said.Cmd
	if c.request.Entrypoint != nil {
		entrypoint, args = c.request.Entrypoint, nil
	}
	if len(c.request.Cmd) > 0 {
		args = c.request.Cmd
	}
	return append(slices.Clone(entrypoint), args...)
}

// boot starts the container's machine. c.mu is held.
func (c *container) boot() error {
	s, request := c.server, &c.request
	config := linux.Config{
		Image:   c.image,
		Network: s.outside(),
		Process: linux.ProcessConfig{Env: request.Env, WorkDir: request.WorkingDir, User: request.User},
		Limits:  linux.Limits{MemoryBytes: s.opts.MemoryBytes},
	}
	if request.HostConfig.Memory > 0 {
		config.Limits.MemoryBytes = uint64(request.HostConfig.Memory)
	}
	on, err := s.networkOf(request)
	if err != nil {
		return err
	}
	// As docker's: a container on the network none reaches nothing.
	if request.HostConfig.NetworkMode == "none" {
		config.Network = linux.NetworkConfig{}
	}
	if on != nil {
		// As docker's: a container is found on its network while it
		// runs, not when it was only made (and booted for a copy, even
		// while it boots) or has stopped.
		config.Network.Join, config.Network.Name, config.Network.Aliases = &on.network, c.name, c.aliasesOn(on)
		config.Network.Disconnected = true
	}
	var dirs []*linux.HostDir
	closeDirs := func() error {
		var err error
		for _, dir := range dirs {
			err = errors.Join(err, dir.Close())
		}
		return err
	}
	for _, text := range request.HostConfig.Binds {
		b, err := parseBind(text)
		if err != nil {
			return errors.Join(err, closeDirs())
		}
		// As docker's: a host directory that is not there is made. A
		// bind of a file is not served: a machine mounts directories.
		if err := os.MkdirAll(b.host, 0o755); err != nil {
			return errors.Join(badRequest("the bind %q: binds are of directories: %v", text, err), closeDirs())
		}
		dir, err := linux.OpenHostDir(b.host)
		if err != nil {
			return errors.Join(badRequest("the bind %q: %v", text, err), closeDirs())
		}
		dirs = append(dirs, dir)
		config.Mounts = append(config.Mounts, linux.Mount{Path: b.guest, FS: dir, ReadOnly: b.readOnly})
	}
	for _, m := range request.HostConfig.Mounts {
		dir, err := linux.OpenHostDir(m.Source)
		if err != nil {
			return errors.Join(badRequest("the bind mount of %q: %v", m.Source, err), closeDirs())
		}
		dirs = append(dirs, dir)
		config.Mounts = append(config.Mounts, linux.Mount{Path: m.Target, FS: dir, ReadOnly: m.ReadOnly})
	}
	vm, err := linux.New(config)
	if err != nil {
		return errors.Join(err, closeDirs())
	}
	c.vm, c.dirs, c.network = vm, dirs, on
	return nil
}

// publish publishes the container's ports on its machine for a run, as
// docker's: those the client binds, and with -P every port the image or
// the client exposes, at a free port of the host. The run's end gives
// them back.
func (c *container) publish() ([]*linux.PublishedPort, []publishedPort, error) {
	request := &c.request
	bindings := map[containerPort][]portBinding{}
	for name, list := range request.HostConfig.PortBindings {
		port, err := parseContainerPort(name)
		if err != nil {
			return nil, nil, err
		}
		bindings[port] = list
	}
	if request.HostConfig.PublishAllPorts {
		for _, name := range append(slices.Collect(mapKeys(request.ExposedPorts)), c.image.Config().ExposedPorts...) {
			port, err := parseContainerPort(name)
			if err != nil {
				return nil, nil, err
			}
			if _, bound := bindings[port]; !bound {
				bindings[port] = []portBinding{{}}
			}
		}
	}
	var listening []*linux.PublishedPort
	var ports []publishedPort
	for port, list := range bindings {
		for _, binding := range list {
			host := binding.HostIP
			if host == "" {
				host = c.server.opts.PublishAddress
			}
			published, err := c.vm.Publish(port.protocol, stdnet.JoinHostPort(host, binding.HostPort), stdnet.JoinHostPort("127.0.0.1", strconv.Itoa(int(port.number))))
			if err != nil {
				err = errors.Join(err, unpublish(listening))
				return nil, nil, &apiError{http.StatusInternalServerError, fmt.Sprintf("publish port %s: %v", port.name(), err)}
			}
			listening = append(listening, published)
			ports = append(ports, publishedPort{containerPort: port, hostIP: host, hostPort: hostPortOf(published.Addr())})
		}
	}
	return listening, ports, nil
}

// unpublish gives the host ports of a run back.
func unpublish(listening []*linux.PublishedPort) error {
	var err error
	for _, published := range listening {
		err = errors.Join(err, published.Close())
	}
	return err
}

// bind is a directory of the host bound to a path of the container.
type bind struct {
	host, guest string
	readOnly    bool
}

// parseBind reads a bind as the API writes one: HOSTDIR:PATH[:ro|rw].
func parseBind(text string) (bind, error) {
	parts := strings.Split(text, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return bind{}, badRequest("the bind %q is not HOSTDIR:PATH[:OPTIONS]", text)
	}
	readOnly := false
	if len(parts) == 3 {
		// As docker's: a comma list of options, of which ro is the one
		// that matters here; the labels of SELinux, the consistency of
		// a desktop's file sharing, the propagation and nocopy have
		// nothing to change on a machine.
		for _, option := range strings.Split(parts[2], ",") {
			switch option {
			case "ro":
				readOnly = true
			case "rw", "z", "Z", "cached", "delegated", "consistent", "nocopy",
				"shared", "rshared", "slave", "rslave", "private", "rprivate":
			default:
				return bind{}, badRequest("the bind %q: the option %q is not one of docker's", text, option)
			}
		}
	}
	// A source that is no absolute path is a named volume's, which this
	// engine has none of.
	if !filepath.IsAbs(parts[0]) {
		return bind{}, badRequest("the bind %q: named volumes are not served; a bind's source is a host directory's absolute path", text)
	}
	if !path.IsAbs(parts[1]) {
		return bind{}, badRequest("the bind %q: the path of the container %q is not absolute", text, parts[1])
	}
	return bind{host: parts[0], guest: parts[1], readOnly: readOnly}, nil
}

// hostPortOf is the port of a published port's address: Publish
// listens with a TCP listener or a UDP socket.
func hostPortOf(addr stdnet.Addr) uint16 {
	switch addr := addr.(type) {
	case *stdnet.TCPAddr:
		return uint16(addr.Port)
	case *stdnet.UDPAddr:
		return uint16(addr.Port)
	}
	panic(fmt.Sprintf("engine: a published port at an address of %T", addr))
}

func mapKeys(m map[string]struct{}) func(yield func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func (s *Server) containerStart(w http.ResponseWriter, r *http.Request) error {
	c, err := s.find(r.PathValue("id"))
	if err != nil {
		return err
	}
	started, err := c.start()
	if err != nil {
		// As docker's: a container removed when it ends is removed when
		// it cannot start too.
		if c.request.HostConfig.AutoRemove {
			return errors.Join(err, s.remove(c))
		}
		return err
	}
	if !started {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// start starts the container's program, and says false for one that
// runs already.
func (c *container) start() (started bool, err error) {
	s := c.server
	c.mu.Lock()
	defer c.mu.Unlock()
	// A start that fails wakes those who wait for a start (an attach
	// before it): there is none to wait for.
	defer func() {
		if err != nil {
			close(c.next)
			c.next = make(chan struct{})
		}
	}()
	switch c.state {
	case "running":
		return false, nil
	case "removing":
		return false, conflict("container is marked for removal and cannot be started")
	}
	// A container that was removed has no machine to start.
	select {
	case <-c.removed:
		return false, notFound("No such container: %s", c.id)
	default:
	}
	args := c.command()
	if len(args) == 0 {
		return false, badRequest("no command specified")
	}
	if c.vm == nil {
		if err := c.boot(); err != nil {
			return false, err
		}
	} else if on := c.network; on != nil {
		// A restart is on the network the machine is on, which may have
		// been removed since: as docker's, the container does not start.
		s.mu.Lock()
		_, listed := s.networks[on.id]
		s.mu.Unlock()
		if !listed {
			return false, notFound("network %s not found", on.name)
		}
	}
	listening, ports, err := c.publish()
	if err != nil {
		return false, err
	}
	on := c.network
	if on != nil {
		if err := on.network.Connect(c.vm); err != nil {
			return false, errors.Join(err, unpublish(listening))
		}
	}
	program := c.vm.Command(args[0], args[1:]...)
	// What a restarted container wrote before stays in its output.
	if c.request.Tty {
		program.Terminal = &linux.Terminal{}
		program.Stdout = c.out.writer(streamStdout)
	} else {
		program.Stdout, program.Stderr = c.out.writer(streamStdout), c.out.writer(streamStderr)
	}
	var input *io.PipeReader
	if c.request.OpenStdin {
		if c.input == nil {
			c.input, c.stdin = io.Pipe()
		}
		input, c.input = c.input, nil
		program.Stdin = input
	}
	// Those who follow the output of a restarted container follow the
	// new run.
	c.out.resume()
	if err := program.Start(context.Background()); err != nil {
		c.out.end()
		c.input = input
		err = errors.Join(&apiError{http.StatusInternalServerError, err.Error()}, unpublish(listening))
		if on != nil {
			err = errors.Join(err, on.network.Disconnect(c.vm))
		}
		return false, err
	}
	c.program, c.state, c.started, c.ports = program, "running", time.Now(), ports
	vm := c.vm
	close(c.next)
	c.next = make(chan struct{})
	ended := make(chan struct{})
	c.ended = ended
	go func() {
		code := exitCode(program.Wait())
		// The run ends under the container's lock: an exec starts
		// under it too, before this end, which ends it, or after, when
		// the container does not run.
		c.mu.Lock()
		// As docker's: the end of a container's first process ends its
		// other processes, those it left behind and those of execs. A
		// machine that was closed has none left.
		ctx, cancel := context.WithTimeout(context.Background(), killWait)
		// A machine that was closed (the container's removal) has no
		// programs left; any other failure is told.
		if err := vm.KillImagePrograms(ctx); err != nil && !errors.Is(err, linux.ErrStopped) {
			s.logf("engine: the end of container %s's run: %v", c.id, err)
		}
		cancel()
		if on != nil {
			// Off the network till the next start. A machine that was
			// closed has left it.
			on.network.Disconnect(vm) //nolint:errcheck // see above
		}
		// A container that does not run holds no port of the host. A
		// machine that was closed closed them first.
		unpublish(listening) //nolint:errcheck // see above
		c.state, c.exitCode, c.finished, c.ports = "exited", code, time.Now(), nil
		// The output ends with the state, under the lock a restart
		// takes: a restart's output goes on after this end.
		c.out.end()
		if input != nil {
			// The run's input is done with: a client that still writes
			// to it is told so. The next run has an input of its own,
			// which a client may attach to before it starts (docker
			// start -ai).
			input.Close() //nolint:errcheck // an io.PipeReader's Close returns nil
			c.input, c.stdin = io.Pipe()
		}
		autoRemove := c.request.HostConfig.AutoRemove && !c.restarting
		if autoRemove {
			// As docker's: a container that is to be removed does not
			// start again in the while before its removal.
			c.state = "removing"
		}
		c.mu.Unlock()
		close(ended)
		if autoRemove {
			// No client waits for an automatic removal: its failure is
			// told.
			if err := s.remove(c); err != nil {
				s.logf("engine: the removal of container %s: %v", c.id, err)
			}
		}
	}()
	return true, nil
}

// exitCode is a program's end as the API tells it: its exit code, or
// 128 and the signal that ended it.
func exitCode(err error) int {
	var exit *linux.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit) && exit.Signal() != 0:
		return 128 + int(exit.Signal())
	case errors.As(err, &exit):
		return exit.ExitCode()
	}
	return 255
}

// remove takes a container off the list and ends its machine.
//
// A container is released once: by the removal that takes it off the
// list, or by the server's Close, which takes every one off.
func (s *Server) remove(c *container) error {
	s.mu.Lock()
	_, listed := s.containers[c.id]
	delete(s.containers, c.id)
	// Its execs go with it, and the output they kept.
	for id, e := range s.execs {
		if e.container == c {
			delete(s.execs, id)
		}
	}
	s.mu.Unlock()
	if !listed {
		return nil
	}
	return c.release()
}

// terminalSize reads a resize request's rows (h) and columns (w).
func terminalSize(r *http.Request) (rows, cols int, err error) {
	query := r.URL.Query()
	rows, err = strconv.Atoi(query.Get("h"))
	if err != nil {
		return 0, 0, badRequest("the height %q is not a number", query.Get("h"))
	}
	cols, err = strconv.Atoi(query.Get("w"))
	if err != nil {
		return 0, 0, badRequest("the width %q is not a number", query.Get("w"))
	}
	return rows, cols, nil
}

// flag reads a query's member as the API's clients write a true one.
func flag(r *http.Request, name string) bool {
	switch r.URL.Query().Get(name) {
	case "1", "true", "True":
		return true
	}
	return false
}

func (s *Server) containerAttach(w http.ResponseWriter, r *http.Request) error {
	c, err := s.find(r.PathValue("id"))
	if err != nil {
		return err
	}
	c.mu.Lock()
	raw, out, stdin, running, started := c.request.Tty, c.out, c.stdin, c.state == "running", c.started
	from := out.position()
	c.mu.Unlock()
	logs, stream, stdout, stderr := flag(r, "logs"), flag(r, "stream"), flag(r, "stdout"), flag(r, "stderr")
	conn, rw, err := hijack(w, r, streamType(raw))
	if err != nil {
		return err
	}
	defer conn.Close() //nolint:errcheck // the stream ends with either side: its failures end it, and the response has begun
	if flag(r, "stdin") {
		go func() {
			if stdin == nil {
				return
			}
			io.Copy(stdin, rw) //nolint:errcheck // the stream ends with either side: its failures end it, and the response has begun
			// The client's input has ended: so has the program's, for
			// a container that is run with one client's input.
			if c.request.StdinOnce {
				stdin.Close() //nolint:errcheck // an io.PipeWriter's Close returns nil
			}
		}()
	}
	switch {
	case running && stream:
		// What the program wrote before, if asked, and then what it
		// writes, in one copy.
		if logs {
			from = 0
		}
		out.copyTo(rw, from, true, raw, stdout, stderr, nil)
	case logs:
		// What the program wrote: a container that does not run
		// writes no more until its next start.
		out.copyTo(rw, 0, false, raw, stdout, stderr, nil)
	}
	if running || !stream {
		return nil
	}
	// A client attaches to a container that does not run before it
	// starts it (docker start -a): the stream is the next run's. The
	// request's context is no sign of the client here: net/http ends it
	// when the taken-over connection's reading ends, as when the client
	// has ended its input (CloseWrite) and waits for the output.
	if !c.waitStart(started) {
		return nil
	}
	out.copyTo(rw, from, true, raw, stdout, stderr, nil)
	return nil
}

// waitStart waits for a start of the container after the one at since
// (the start of the last run, zero for none): true once one started,
// false when the container was removed without one.
func (c *container) waitStart(since time.Time) bool {
	for {
		c.mu.Lock()
		started, next := c.started, c.next
		c.mu.Unlock()
		if !started.Equal(since) {
			return true
		}
		select {
		case <-next:
			// A start that failed wakes it too: there is no run.
			c.mu.Lock()
			started := c.started
			c.mu.Unlock()
			return !started.Equal(since)
		case <-c.removed:
			// It may have started, and ended, before its removal.
			c.mu.Lock()
			defer c.mu.Unlock()
			return !c.started.Equal(since)
		}
	}
}

func (s *Server) containerWait(w http.ResponseWriter, r *http.Request) error {
	c, err := s.find(r.PathValue("id"))
	if err != nil {
		return err
	}
	switch r.URL.Query().Get("condition") {
	case "", "not-running", "next-exit", "removed":
	default:
		return badRequest("invalid condition: %q", r.URL.Query().Get("condition"))
	}
	// As docker's conditions: not-running (the default) is the end of
	// the run in progress, or the container's state of not running;
	// next-exit the end of the run in progress, or of the next run of
	// one that does not run; removed the container's removal.
	condition := r.URL.Query().Get("condition")
	// The run waited for is the one of the request's arrival: the state
	// is read before the answer begins, which a client takes for the
	// wait being in place (and may then start the container).
	c.mu.Lock()
	since := c.started
	if c.state == "running" {
		since = time.Time{}
	}
	c.mu.Unlock()
	// The answer begins at once: a client waits for its start before
	// it starts the container.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	answer := func(code int) error {
		json.NewEncoder(w).Encode(map[string]any{"StatusCode": code}) //nolint:errcheck // the response has begun: a write that fails has no client left to tell
		return nil
	}
	for {
		c.mu.Lock()
		state, ended, next, started, code := c.state, c.ended, c.next, c.started, c.exitCode
		c.mu.Unlock()
		var wait <-chan struct{}
		switch {
		case condition == "removed":
		case condition == "next-exit" && state != "running" && started.Equal(since):
			wait = next
		case state == "running":
			wait = ended
		default:
			return answer(code)
		}
		select {
		case <-wait:
			// The end of the run waited for is the answer, whatever
			// starts after it (a restart's start): its code is
			// recorded before its end, and stays until the next end.
			if wait == ended {
				c.mu.Lock()
				code := c.exitCode
				c.mu.Unlock()
				return answer(code)
			}
		case <-c.removed:
			return answer(c.exitAfterRemoval())
		case <-r.Context().Done():
			return nil
		}
	}
}

// exitAfterRemoval is the code a removed container ended with: a
// running one's program ends with its machine, and its code is recorded
// with that end.
func (c *container) exitAfterRemoval() int {
	c.mu.Lock()
	state, ended := c.state, c.ended
	c.mu.Unlock()
	if state == "running" {
		<-ended
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.exitCode
}

func (s *Server) containerLogs(w http.ResponseWriter, r *http.Request) error {
	c, err := s.find(r.PathValue("id"))
	if err != nil {
		return err
	}
	raw := c.request.Tty
	// As docker's: the logs of a container that never started are not
	// followed; there is no run to follow.
	follow := flag(r, "follow")
	c.mu.Lock()
	if c.state == "created" {
		follow = false
	}
	c.mu.Unlock()
	w.Header().Set("Content-Type", streamType(raw))
	w.WriteHeader(http.StatusOK)
	c.out.copyTo(w, 0, follow, raw, flag(r, "stdout"), flag(r, "stderr"), r.Context().Done())
	return nil
}

func (s *Server) containerStop(w http.ResponseWriter, r *http.Request) error {
	c, err := s.find(r.PathValue("id"))
	if err != nil {
		return err
	}
	stopped, err := c.stop(r)
	if err != nil {
		return err
	}
	if !stopped {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// containerRestart stops a container that runs, as stop does, and
// starts it again.
func (s *Server) containerRestart(w http.ResponseWriter, r *http.Request) error {
	c, err := s.find(r.PathValue("id"))
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.restarting = true
	c.mu.Unlock()
	_, err = c.stop(r)
	// The flag covers the stop's end only: the next run's is as any.
	c.mu.Lock()
	c.restarting = false
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if _, err := c.start(); err != nil {
		if c.request.HostConfig.AutoRemove {
			return errors.Join(err, s.remove(c))
		}
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// stop stops the container's program as a stop request says (its t and
// signal), and says false for a container that does not run.
func (c *container) stop(r *http.Request) (bool, error) {
	c.mu.Lock()
	program, state, ended := c.program, c.state, c.ended
	c.mu.Unlock()
	if state != "running" {
		return false, nil
	}
	// As docker's: t seconds to end before the kill, 10 when the
	// request names none, and no end of waiting for a negative t.
	grace := 10 * time.Second
	if t, err := strconv.Atoi(r.URL.Query().Get("t")); err == nil {
		grace = time.Duration(t) * time.Second
	}
	// The signal the request names (docker stop -s), else the
	// container's own stop signal, else the image's, else SIGTERM.
	stop := linux.SIGTERM
	if image := c.image.Config().StopSignal; image != 0 {
		stop = image
	}
	for _, text := range []string{c.request.StopSignal, r.URL.Query().Get("signal")} {
		if text == "" {
			continue
		}
		var err error
		if stop, err = linux.ParseSignal(text); err != nil {
			return false, badRequest("%v", err)
		}
	}
	// As docker's: a stop signal that cannot be sent is for a program
	// that has just ended, or else for one that is killed if it has
	// not ended within two seconds.
	if err := program.Signal(stop); err != nil {
		grace = 2 * time.Second
	}
	var timeout <-chan time.Time
	if grace >= 0 {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case <-ended:
	case <-timeout:
		// The signal that cannot be ignored.
		if err := signal(program, linux.SIGKILL, ended); err != nil {
			return false, err
		}
		<-ended
	}
	return true, nil
}

// signal sends a container's program a signal. A program that ends
// before the signal reaches it takes none, and that is no failure: a
// signal that fails waits for the program's end, killWait at most.
func signal(program *linux.Cmd, sig linux.Signal, ended <-chan struct{}) error {
	err := program.Signal(sig)
	if err == nil {
		return nil
	}
	select {
	case <-ended:
		return nil
	case <-time.After(killWait):
		return err
	}
}

// killWait is how long a program whose kill could not be sent has to
// end before the stop reports the failure.
const killWait = 10 * time.Second

func (s *Server) containerKill(w http.ResponseWriter, r *http.Request) error {
	c, err := s.find(r.PathValue("id"))
	if err != nil {
		return err
	}
	c.mu.Lock()
	program, state := c.program, c.state
	c.mu.Unlock()
	if state != "running" {
		return conflict("Container %s is not running", c.id)
	}
	signal := linux.SIGKILL
	if text := r.URL.Query().Get("signal"); text != "" {
		var err error
		if signal, err = linux.ParseSignal(text); err != nil {
			return badRequest("%v", err)
		}
	}
	if err := program.Signal(signal); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) containerResize(w http.ResponseWriter, r *http.Request) error {
	c, err := s.find(r.PathValue("id"))
	if err != nil {
		return err
	}
	rows, cols, err := terminalSize(r)
	if err != nil {
		return err
	}
	c.mu.Lock()
	program, running := c.program, c.state == "running"
	c.mu.Unlock()
	// As docker's: only a running container has a terminal to resize.
	notRunning := conflict("Container %s is not running", c.id)
	if !running {
		return notRunning
	}
	if c.request.Tty && rows > 0 && cols > 0 {
		if err := program.Resize(rows, cols); err != nil {
			if !c.running() {
				return notRunning
			}
			return err
		}
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) containerRemove(w http.ResponseWriter, r *http.Request) error {
	c, err := s.find(r.PathValue("id"))
	if err != nil {
		return err
	}
	c.mu.Lock()
	state := c.state
	c.mu.Unlock()
	switch {
	case state == "removing":
		// As docker's: the removal after the end of an auto-removed
		// container's run is on its way.
		return conflict("removal of container %s is already in progress", c.id)
	case state == "running" && !flag(r, "force"):
		return conflict("cannot remove container %q: container is running: stop the container before removing or force remove", "/"+c.name)
	}
	if err := s.remove(c); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// stamp is a time as the API writes one.
func stamp(t time.Time) string {
	if t.IsZero() {
		return "0001-01-01T00:00:00Z"
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// status is a container's state in words, as docker ps shows it.
func (c *container) status() string {
	switch c.state {
	case "running":
		return "Up " + time.Since(c.started).Round(time.Second).String()
	case "exited":
		return fmt.Sprintf("Exited (%d) %s ago", c.exitCode, time.Since(c.finished).Round(time.Second))
	case "removing":
		return "Removal In Progress"
	}
	return "Created"
}

// networksOf are the networks a container is on, as the API lists
// them.
func (s *Server) networksOf(c *container) map[string]any {
	// A container's machine is on the network it joined; one not
	// started yet is on the one it names, if that is there.
	c.mu.Lock()
	booted, on := c.vm != nil, c.network
	c.mu.Unlock()
	if !booted {
		var err error
		if on, err = s.networkOf(&c.request); err != nil {
			// The network it names is not there: the container is
			// shown on the default one, as one on none.
			on = nil
		}
	}
	name, id := "bridge", ""
	if mode := c.request.HostConfig.NetworkMode; predefined[mode] != "" {
		name = mode
	}
	aliases := []string{}
	if on == nil {
		if own, err := s.networkNamed(name); err == nil {
			id = own.id
		}
	} else {
		name, id, aliases = on.name, on.id, append(aliases, c.aliasesOn(on)...)
	}
	// As docker's: Aliases are the container's own, DNSNames every name
	// the container resolves by there, once each.
	dnsNames := []string{c.name}
	for _, alias := range aliases {
		if !slices.Contains(dnsNames, alias) {
			dnsNames = append(dnsNames, alias)
		}
	}
	return map[string]any{name: map[string]any{
		"NetworkID": id, "Aliases": aliases, "DNSNames": dnsNames,
		"IPAddress": "", "Gateway": "",
	}}
}

func (s *Server) containerInspect(w http.ResponseWriter, r *http.Request) error {
	c, err := s.find(r.PathValue("id"))
	if err != nil {
		return err
	}
	networks := s.networksOf(c)
	c.mu.Lock()
	defer c.mu.Unlock()
	args := c.command()
	path := ""
	if len(args) > 0 {
		path, args = args[0], args[1:]
	}
	ports := map[string][]portBinding{}
	for _, p := range c.ports {
		ports[p.name()] = append(ports[p.name()], portBinding{HostIP: p.hostIP, HostPort: strconv.Itoa(int(p.hostPort))})
	}
	said := c.image.Config()
	return reply(w, http.StatusOK, map[string]any{
		"Id": c.id, "Name": "/" + c.name, "Created": stamp(c.created), "Path": path, "Args": args,
		"Image": imageID(c.imageID), "Platform": "linux", "Driver": "erofs", "RestartCount": 0,
		"State": map[string]any{
			"Status": c.state, "Running": c.state == "running", "Paused": false, "Restarting": false,
			"OOMKilled": false, "Dead": false, "Pid": 0, "ExitCode": c.exitCode, "Error": "",
			"StartedAt": stamp(c.started), "FinishedAt": stamp(c.finished),
		},
		"Config": map[string]any{
			"Hostname": c.name, "User": c.request.User, "Env": append(slices.Clone(said.Env), c.request.Env...),
			"Cmd": c.request.Cmd, "Entrypoint": c.request.Entrypoint, "Image": c.request.Image,
			"WorkingDir": c.request.WorkingDir, "Tty": c.request.Tty, "OpenStdin": c.request.OpenStdin,
			"StdinOnce": c.request.StdinOnce, "AttachStdin": c.request.AttachStdin, "AttachStdout": true, "AttachStderr": true,
			"ExposedPorts": c.request.ExposedPorts, "Labels": labels(c.request.Labels),
		},
		"HostConfig": map[string]any{
			"NetworkMode": c.request.HostConfig.NetworkMode, "AutoRemove": c.request.HostConfig.AutoRemove,
			"PortBindings": c.request.HostConfig.PortBindings, "Binds": c.request.HostConfig.Binds,
		},
		"NetworkSettings": map[string]any{"Ports": ports, "Networks": networks, "IPAddress": ""},
		"Mounts":          []any{},
	})
}

func labels(l map[string]string) map[string]string {
	if l == nil {
		return map[string]string{}
	}
	return l
}

func (s *Server) containerList(w http.ResponseWriter, r *http.Request) error {
	// The filters this package takes: the API's object of lists by
	// name, with those for a container's name, ID, state and labels.
	var filters map[string][]string
	if raw := r.URL.Query().Get("filters"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &filters); err != nil {
			// An older form: an object of sets.
			var sets map[string]map[string]bool
			if err := json.Unmarshal([]byte(raw), &sets); err != nil {
				return badRequest("the filters: %v", err)
			}
			filters = map[string][]string{}
			for name, set := range sets {
				for value := range set {
					filters[name] = append(filters[name], value)
				}
			}
		}
	}
	all := flag(r, "all") || len(filters["status"]) > 0
	s.mu.Lock()
	listed := make([]*container, 0, len(s.containers))
	for _, c := range s.containers {
		listed = append(listed, c)
	}
	s.mu.Unlock()
	slices.SortFunc(listed, func(a, b *container) int { return b.created.Compare(a.created) })
	out := []map[string]any{}
	for _, c := range listed {
		networks := s.networksOf(c)
		c.mu.Lock()
		keep := all || c.state == "running"
		keep = keep && matches(filters["name"], func(v string) bool { return strings.Contains(c.name, strings.TrimPrefix(v, "/")) })
		keep = keep && matches(filters["id"], func(v string) bool { return strings.HasPrefix(c.id, v) })
		keep = keep && matches(filters["status"], func(v string) bool { return v == c.state })
		for _, want := range filters["label"] {
			key, value, hasValue := strings.Cut(want, "=")
			got, ok := c.request.Labels[key]
			keep = keep && ok && (!hasValue || got == value)
		}
		if keep {
			var ports []map[string]any
			for _, p := range c.ports {
				ports = append(ports, map[string]any{"IP": p.hostIP, "PrivatePort": p.number, "PublicPort": p.hostPort, "Type": p.protocol})
			}
			out = append(out, map[string]any{
				"Id": c.id, "Names": []string{"/" + c.name}, "Image": c.request.Image, "ImageID": imageID(c.imageID),
				"Command": strings.Join(c.command(), " "), "Created": c.created.Unix(), "State": c.state, "Status": c.status(),
				"Ports": ports, "Labels": labels(c.request.Labels), "Mounts": []any{},
				"NetworkSettings": map[string]any{"Networks": networks},
			})
		}
		c.mu.Unlock()
	}
	return reply(w, http.StatusOK, out)
}

// matches reports whether a filter lets a container through: one
// without values lets every container, else one of its values has to
// fit.
func matches(values []string, fits func(string) bool) bool {
	return len(values) == 0 || slices.ContainsFunc(values, fits)
}
