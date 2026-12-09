package engine

import (
	"errors"
	"fmt"
	"net"
	"net/http"
)

// Daemon is a Server that listens: what a client of docker connects
// to.
type Daemon struct {
	*Server
	listener net.Listener
	serving  *http.Server
}

// Listen starts a Server on a TCP address ("127.0.0.1:0" for a free
// port of this computer). A test that uses docker through a library
// has its containers run in its own process this way:
//
//	func TestMain(m *testing.M) {
//		daemon, err := engine.Listen("127.0.0.1:0", engine.Options{})
//		if err != nil {
//			log.Fatal(err)
//		}
//		os.Setenv("DOCKER_HOST", daemon.Host())
//		code := m.Run()
//		daemon.Close()
//		os.Exit(code)
//	}
//
// The address is reachable by whoever reaches the computer's address
// it is on, without a password: keep it on 127.0.0.1.
func Listen(address string, opts Options) (*Daemon, error) {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("engine: %w", err)
	}
	d := &Daemon{Server: New(opts), listener: listener}
	d.serving = &http.Server{Handler: d.Server}
	// Serve ends with http.ErrServerClosed when the daemon closes.
	go d.serving.Serve(listener) //nolint:errcheck // see above
	return d, nil
}

// Host is the daemon's address as the DOCKER_HOST variable takes it.
func (d *Daemon) Host() string { return "tcp://" + d.listener.Addr().String() }

// Close stops listening, ends the connections of the daemon's clients
// and ends its containers.
func (d *Daemon) Close() error {
	return errors.Join(d.serving.Close(), d.Server.Close())
}
