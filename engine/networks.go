package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	linux "github.com/goccy/go-linux"
)

// predefined are docker's own networks and their drivers, which it
// lists and inspects and never removes. A container on one of them is
// on no network of this package: it reaches out as Options.Network says.
var predefined = map[string]string{"bridge": "bridge", "host": "host", "none": "null"}

// network is a network of containers: a linux.Network, on which the
// containers that name it find each other by their names.
type network struct {
	id, name string
	created  time.Time
	network  linux.Network
}

func (n *network) describe() map[string]any {
	driver := "bridge"
	if own := predefined[n.name]; own != "" {
		driver = own
	}
	return map[string]any{
		"Id": n.id, "Name": n.name, "Created": stamp(n.created), "Scope": "local", "Driver": driver,
		"IPAM": map[string]any{"Driver": "default", "Config": []any{}}, "Containers": map[string]any{},
		"Options": map[string]string{}, "Labels": map[string]string{},
	}
}

func (s *Server) networkCreate(w http.ResponseWriter, r *http.Request) error {
	var request struct {
		Name string `json:"Name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request); err != nil || request.Name == "" {
		return badRequest("a network needs a name")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.networks {
		if n.name == request.Name {
			return conflict("network with name %s already exists", request.Name)
		}
	}
	n := &network{id: newID(), name: request.Name, created: time.Now()}
	s.networks[n.id] = n
	return reply(w, http.StatusCreated, map[string]any{"Id": n.id, "Warning": ""})
}

// networkNamed is the network of an ID or a name.
func (s *Server) networkNamed(name string) (*network, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, n := range s.networks {
		if id == name || n.name == name {
			return n, nil
		}
	}
	return nil, notFound("network %s not found", name)
}

func (s *Server) networkList(w http.ResponseWriter, _ *http.Request) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	networks := []map[string]any{}
	for _, n := range s.networks {
		networks = append(networks, n.describe())
	}
	return reply(w, http.StatusOK, networks)
}

func (s *Server) networkInspect(w http.ResponseWriter, r *http.Request) error {
	n, err := s.networkNamed(r.PathValue("id"))
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, n.describe())
}

func (s *Server) networkRemove(w http.ResponseWriter, r *http.Request) error {
	n, err := s.networkNamed(r.PathValue("id"))
	if err != nil {
		return err
	}
	if predefined[n.name] != "" {
		return &apiError{http.StatusForbidden, fmt.Sprintf("%s is a pre-defined network and cannot be removed", n.name)}
	}
	// As docker does, a network keeps while a container runs on it: a
	// network made again under its name would be another.
	for {
		removed, err := s.removeNetwork(n)
		if err != nil {
			return err
		}
		if removed {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
	}
}

// removeNetwork removes a network no container runs on, and says false
// when the containers changed while it looked (it is asked again).
//
// Every container's lock is held, in the order of their IDs, while it
// looks and removes: a start, which takes its container's lock and
// under it finds its network listed, comes before, and the network is
// in use, or after, and the network is gone. Nothing else holds two
// containers' locks.
func (s *Server) removeNetwork(n *network) (bool, error) {
	s.mu.Lock()
	all := make([]*container, 0, len(s.containers))
	for _, c := range s.containers {
		all = append(all, c)
	}
	s.mu.Unlock()
	slices.SortFunc(all, func(a, b *container) int { return strings.Compare(a.id, b.id) })
	for _, c := range all {
		c.mu.Lock()
		defer c.mu.Unlock()
	}
	for _, c := range all {
		if c.network == n && c.state == "running" {
			return false, &apiError{http.StatusForbidden, fmt.Sprintf("error while removing network: network %s id %s has active endpoints", n.name, n.id)}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.containers) != len(all) || slices.ContainsFunc(all, func(c *container) bool { return s.containers[c.id] != c }) {
		return false, nil
	}
	delete(s.networks, n.id)
	return true, nil
}
