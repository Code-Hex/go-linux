package engine_test

import (
	"maps"
	"net/http"
	"testing"
)

// A network is created once by its name, listed and inspected by its
// name or ID, and is gone once removed.
func TestNetworksAreCreatedListedAndRemoved(t *testing.T) {
	d := serve(t)
	var created struct{ Id string }
	d.ask("POST", "/networks/create", map[string]any{"Name": "front"}, &created)
	if status, answer := d.do("POST", "/networks/create", map[string]any{"Name": "front"}); status != http.StatusConflict {
		t.Errorf("a second network of a name: status %d: %s", status, answer)
	}
	if status, answer := d.do("POST", "/networks/create", map[string]any{"Driver": "bridge"}); status != http.StatusBadRequest {
		t.Errorf("a network without a name: status %d: %s", status, answer)
	}
	type described struct{ Id, Name, Driver, Scope string }
	// docker's own networks are listed beside those made, and are not
	// removed.
	drivers := func() map[string]string {
		var listed []described
		d.ask("GET", "/networks", nil, &listed)
		got := map[string]string{}
		for _, n := range listed {
			got[n.Name] = n.Driver
			if n.Scope != "local" || n.Id == "" {
				t.Errorf("a network listed: %+v", n)
			}
		}
		return got
	}
	if got := drivers(); !maps.Equal(got, map[string]string{"bridge": "bridge", "host": "host", "none": "null", "front": "bridge"}) {
		t.Errorf("the networks: %v", got)
	}
	if status, answer := d.do("DELETE", "/networks/bridge", nil); status != http.StatusForbidden {
		t.Errorf("a removal of docker's bridge: status %d: %s", status, answer)
	}
	for _, name := range []string{"front", created.Id} {
		var inspected described
		d.ask("GET", "/networks/"+name, nil, &inspected)
		if inspected.Id != created.Id || inspected.Name != "front" {
			t.Errorf("the network inspected as %s: %+v", name, inspected)
		}
	}
	d.ask("DELETE", "/networks/front", nil, nil)
	if status, answer := d.do("DELETE", "/networks/front", nil); status != http.StatusNotFound {
		t.Errorf("a network removed twice: status %d: %s", status, answer)
	}
	if got := drivers(); !maps.Equal(got, map[string]string{"bridge": "bridge", "host": "host", "none": "null"}) {
		t.Errorf("the networks after the removal: %v", got)
	}
}

// A network keeps while a container runs on it, as docker's does; once
// the container has stopped, it can be removed.
func TestNetworkOfARunningContainerIsKept(t *testing.T) {
	d := serve(t)
	d.ask("POST", "/networks/create", map[string]any{"Name": "busy"}, nil)
	id := d.create("member", map[string]any{
		"Cmd":        []string{"sleep 600"},
		"HostConfig": map[string]any{"NetworkMode": "busy"},
	})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if status, answer := d.do("DELETE", "/networks/busy", nil); status != http.StatusForbidden {
		t.Errorf("removal of a network a container runs on: status %d: %s", status, answer)
	}
	d.ask("POST", "/containers/"+id+"/kill", nil, nil)
	d.wait(id)
	d.ask("DELETE", "/networks/busy", nil, nil)
}
