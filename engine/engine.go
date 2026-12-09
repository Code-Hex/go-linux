// Package engine serves the Docker Engine API on go-linux machines: a
// client of docker (the docker command with DOCKER_HOST set, or a
// library that speaks the API) runs containers that are machines of
// this process, with no docker daemon anywhere.
//
//	server := engine.New(engine.Options{})
//	defer server.Close()
//	listener, err := net.Listen("tcp", "127.0.0.1:2375")
//	go http.Serve(listener, server)
//	// DOCKER_HOST=tcp://127.0.0.1:2375 docker run --rm alpine echo hello
//
// A container is one machine on its image; it has the machine's
// properties (package linux), which differ from docker's where the
// README says so: the image has to have a linux/arm64 variant, the
// processor is emulated, and the image's program is not process 1.
//
// What is served is what running containers takes: images (pull, list,
// inspect, remove), containers (create, start, attach, wait, logs,
// inspect, list, stop, kill, remove, resize), exec, copying files in
// and out, and networks whose containers find each other by name.
// Building images, volumes, events and the rest of the API are answered
// with "not found".
package engine

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/net"
	"github.com/goccy/go-linux/oci"
)

// Options says how a Server runs containers.
type Options struct {
	// Images says where images are cached and how they are pulled.
	Images oci.Options
	// Network is what a container may reach outside. Nil is every
	// host, as a container of docker's default network reaches; a
	// NetworkConfig without rules is no network at all.
	Network *linux.NetworkConfig
	// MemoryBytes is the memory of a container that asks for none;
	// zero is 512 MiB.
	MemoryBytes uint64
	// PublishAddress is the address of the host a published port
	// listens on when the client names none; empty is 127.0.0.1, this
	// computer only (docker's own default is every address).
	PublishAddress string
	// ErrorLog takes the failures no request is answered with: those of
	// the end of a container's run (the end of the programs it left) and
	// of a container's removal when its run ended. Nil is the log
	// package's standard logger, as for an http.Server.
	ErrorLog *log.Logger
}

// apiVersion is the version of the API the Server answers as.
const apiVersion = "1.47"

// Server serves the Docker Engine API. It is an http.Handler.
type Server struct {
	opts Options
	mux  *http.ServeMux

	// mu guards the maps. A container's own lock is taken before it,
	// never while it is held: what holds mu takes nothing else.
	mu         sync.Mutex
	containers map[string]*container
	execs      map[string]*execution
	networks   map[string]*network
}

// New makes a Server. Close ends its containers.
func New(opts Options) *Server {
	if opts.MemoryBytes == 0 {
		opts.MemoryBytes = 512 << 20
	}
	if opts.PublishAddress == "" {
		opts.PublishAddress = "127.0.0.1"
	}
	s := &Server{opts: opts, mux: http.NewServeMux(), containers: map[string]*container{}, execs: map[string]*execution{}, networks: map[string]*network{}}
	for name := range predefined {
		n := &network{id: newID(), name: name, created: time.Now()}
		s.networks[n.id] = n
	}
	handle := func(pattern string, h func(http.ResponseWriter, *http.Request) error) {
		s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if err := h(w, r); err != nil {
				fail(w, err)
			}
		})
	}
	handle("/_ping", s.ping)
	handle("GET /version", s.version)
	handle("GET /info", s.info)

	handle("POST /images/create", s.imagePull)
	handle("GET /images/json", s.imageList)
	handle("GET /images/{name...}", s.imageInspect)
	handle("DELETE /images/{name...}", s.imageRemove)

	handle("POST /containers/create", s.containerCreate)
	handle("GET /containers/json", s.containerList)
	handle("GET /containers/{id}/json", s.containerInspect)
	handle("POST /containers/{id}/start", s.containerStart)
	handle("POST /containers/{id}/attach", s.containerAttach)
	handle("POST /containers/{id}/wait", s.containerWait)
	handle("GET /containers/{id}/logs", s.containerLogs)
	handle("POST /containers/{id}/stop", s.containerStop)
	handle("POST /containers/{id}/restart", s.containerRestart)
	handle("POST /containers/{id}/kill", s.containerKill)
	handle("POST /containers/{id}/resize", s.containerResize)
	handle("DELETE /containers/{id}", s.containerRemove)
	handle("PUT /containers/{id}/archive", s.archivePut)
	handle("GET /containers/{id}/archive", s.archiveGet)
	handle("HEAD /containers/{id}/archive", s.archiveGet)

	handle("POST /containers/{id}/exec", s.execCreate)
	handle("POST /exec/{id}/start", s.execStart)
	handle("GET /exec/{id}/json", s.execInspect)
	handle("POST /exec/{id}/resize", s.execResize)

	handle("GET /networks", s.networkList)
	handle("POST /networks/create", s.networkCreate)
	handle("GET /networks/{id}", s.networkInspect)
	handle("DELETE /networks/{id}", s.networkRemove)
	return s
}

// ServeHTTP serves one request. A path may start with the version of
// the API the client speaks ("/v1.47/containers/json").
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if rest, ok := strings.CutPrefix(r.URL.Path, "/v"); ok {
		if version, path, ok := strings.Cut(rest, "/"); ok && strings.Trim(version, "0123456789.") == "" {
			r.URL.Path = "/" + path
		}
	}
	w.Header().Set("Api-Version", apiVersion)
	w.Header().Set("Ostype", "linux")
	w.Header().Set("Server", "go-linux")
	s.mux.ServeHTTP(w, r)
}

// Close ends every container and releases their images.
func (s *Server) Close() error {
	s.mu.Lock()
	all := make([]*container, 0, len(s.containers))
	for _, c := range s.containers {
		all = append(all, c)
	}
	s.containers = map[string]*container{}
	s.mu.Unlock()
	var err error
	for _, c := range all {
		err = errors.Join(err, c.release())
	}
	return err
}

// apiError is an error with the HTTP status the API answers it with.
type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string { return e.message }

func notFound(format string, args ...any) error {
	return &apiError{http.StatusNotFound, fmt.Sprintf(format, args...)}
}

func conflict(format string, args ...any) error {
	return &apiError{http.StatusConflict, fmt.Sprintf(format, args...)}
}

func badRequest(format string, args ...any) error {
	return &apiError{http.StatusBadRequest, fmt.Sprintf(format, args...)}
}

// fail answers a request with an error, as the API does: a JSON object
// with the message.
func fail(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	var known *apiError
	if errors.As(err, &known) {
		status = known.status
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"message": err.Error()}) //nolint:errcheck // the response has begun: a write that fails has no client left to tell
}

// reply answers a request with a JSON document. A document that cannot
// be encoded is the handler's error, told before the answer begins.
func reply(w http.ResponseWriter, status int, document any) error {
	body, err := json.Marshal(document)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(append(body, '\n')) //nolint:errcheck // the response has begun: a write that fails has no client left to tell
	return nil
}

// newID is a new identifier of a container, an exec or a network: 64
// hexadecimal digits.
func newID() string {
	var id [32]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func (s *Server) ping(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if r.Method != http.MethodHead {
		w.Write([]byte("OK")) //nolint:errcheck // the response has begun: a write that fails has no client left to tell
	}
	return nil
}

func (s *Server) version(w http.ResponseWriter, _ *http.Request) error {
	return reply(w, http.StatusOK, map[string]any{
		"Version": "go-linux", "ApiVersion": apiVersion, "MinAPIVersion": "1.24",
		"Os": "linux", "Arch": "arm64", "GoVersion": runtime.Version(),
		"Components": []map[string]any{{"Name": "Engine", "Version": "go-linux"}},
	})
}

func (s *Server) info(w http.ResponseWriter, _ *http.Request) error {
	s.mu.Lock()
	all := make([]*container, 0, len(s.containers))
	for _, c := range s.containers {
		all = append(all, c)
	}
	s.mu.Unlock()
	total, running := len(all), 0
	for _, c := range all {
		if c.running() {
			running++
		}
	}
	images, err := oci.List(s.opts.Images)
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, map[string]any{
		"ID": "go-linux", "Name": "go-linux", "ServerVersion": "go-linux",
		"Containers": total, "ContainersRunning": running, "ContainersStopped": total - running,
		"Images": len(images), "OSType": "linux", "Architecture": "aarch64", "OperatingSystem": "go-linux",
		"NCPU": 1, "MemTotal": s.opts.MemoryBytes, "Driver": "erofs",
	})
}

// outside is what a container may reach outside.
func (s *Server) outside() linux.NetworkConfig {
	if s.opts.Network != nil {
		return *s.opts.Network
	}
	return linux.NetworkConfig{Allow: []*net.AllowPolicy{net.AllowAll()}}
}

// logf reports a failure no request is answered with.
func (s *Server) logf(format string, args ...any) {
	if s.opts.ErrorLog != nil {
		s.opts.ErrorLog.Printf(format, args...)
		return
	}
	log.Printf(format, args...)
}
