package engine_test

import (
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/goccy/go-linux/internal/ocitest"
)

// A container has the host directories it binds, read-only where the
// bind says so, and the memory it asks for.
func TestContainerHasItsBindsAndMemory(t *testing.T) {
	d := serve(t)
	shared, written := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(shared, "note"), []byte("from the host\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	id := d.create("bound", map[string]any{
		"User": "root",
		"Cmd": []string{`cat /mnt/shared/note; touch /mnt/shared/new 2>/dev/null || echo read-only; echo written > /mnt/written/out
busybox awk '/^MemTotal:/ { print ($2 > 128 * 1024) ? "more than 128 MiB" : "128 MiB or less" }' /proc/meminfo`},
		"HostConfig": map[string]any{"Binds": []string{shared + ":/mnt/shared:ro", written + ":/mnt/written"}, "Memory": 256 << 20},
	})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if code := d.wait(id); code != 0 {
		t.Errorf("the container's end: %d", code)
	}
	if stdout, stderr := d.logs(id); stdout != "from the host\nread-only\nmore than 128 MiB\n" {
		t.Errorf("the container's output: %q, %q", stdout, stderr)
	}
	if content, err := os.ReadFile(filepath.Join(written, "out")); err != nil || string(content) != "written\n" {
		t.Errorf("the file the container wrote to the host: %q, %v", content, err)
	}
	if _, err := os.Stat(filepath.Join(shared, "new")); !os.IsNotExist(err) {
		t.Errorf("a file made in the read-only bind: %v", err)
	}
	// The daemon's machines have its own memory otherwise.
	small := d.create("small", map[string]any{"Cmd": []string{`busybox awk '/^MemTotal:/ { print ($2 > 128 * 1024) ? "more than 128 MiB" : "128 MiB or less" }' /proc/meminfo`}})
	d.ask("POST", "/containers/"+small+"/start", nil, nil)
	if code := d.wait(small); code != 0 {
		t.Errorf("the container's end: %d", code)
	}
	if stdout, stderr := d.logs(small); stdout != "128 MiB or less\n" {
		t.Errorf("the memory of a container that asks for none: %q, %q", stdout, stderr)
	}
}

// A start that cannot be done is refused with the reason, and leaves
// the container created, to be removed.
func TestStartRefusesWhatCannotRun(t *testing.T) {
	d := serve(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := taken.Close(); err != nil {
			t.Error(err)
		}
	})
	_, takenPort, err := net.SplitHostPort(taken.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	commandless := d.load(ocitest.Small(t, ocitest.ARM64, "no program\n"))
	dir := t.TempDir()
	file := filepath.Join(dir, "a-file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		config map[string]any
		status int
	}{
		// A bind of a file, which docker serves, is not: a machine
		// mounts directories.
		"a bind of a file": {map[string]any{"Image": d.image, "HostConfig": map[string]any{"Binds": []string{file + ":/data"}}}, http.StatusBadRequest},
		"a port another program has": {map[string]any{"Image": d.image, "HostConfig": map[string]any{
			"PortBindings": map[string]any{"80/tcp": []map[string]string{{"HostIp": "127.0.0.1", "HostPort": takenPort}}},
		}}, http.StatusInternalServerError},
	} {
		var created struct{ Id string }
		d.ask("POST", "/containers/create", c.config, &created)
		if status, answer := d.do("POST", "/containers/"+created.Id+"/start", nil); status != c.status {
			t.Errorf("%s: status %d: %s", name, status, answer)
		}
		if got := d.state(created.Id); got.Status != "created" {
			t.Errorf("%s: the container after its start was refused: %+v", name, got)
		}
		d.ask("DELETE", "/containers/"+created.Id, nil, nil)
	}
	// What cannot be a bind is refused when the container is made, as
	// docker's refuses it; a named volume, which docker serves and this
	// engine does not, is too.
	for name, binds := range map[string][]string{
		"a bind that is not HOSTDIR:PATH": {"only-one-part"},
		"a bind to a relative path":       {dir + ":/data", dir + ":relative"},
		"a named volume":                  {"a-named-volume:/data"},
	} {
		if status, answer := d.do("POST", "/containers/create", map[string]any{"Image": d.image, "HostConfig": map[string]any{"Binds": binds}}); status != http.StatusBadRequest {
			t.Errorf("%s: status %d: %s", name, status, answer)
		}
	}
	// As docker's: a container without a program is refused when it is
	// made.
	if status, answer := d.do("POST", "/containers/create", map[string]any{"Image": commandless}); status != http.StatusBadRequest {
		t.Errorf("an image without a program: status %d: %s", status, answer)
	}
}

// As docker's, a bind of a host directory that is not there makes it.
func TestBindMakesItsHostDirectory(t *testing.T) {
	d := serve(t)
	missing := filepath.Join(t.TempDir(), "made", "here")
	id := d.create("binds", map[string]any{
		"Cmd":        []string{"echo written > /data/file"},
		"HostConfig": map[string]any{"Binds": []string{missing + ":/data"}},
	})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if code := d.wait(id); code != 0 {
		t.Fatalf("the container's end: %d", code)
	}
	if got, err := os.ReadFile(filepath.Join(missing, "file")); err != nil || string(got) != "written\n" {
		t.Errorf("the file written through the bind: %q, %v", got, err)
	}
}

// A request to create a container that is not JSON is refused.
func TestCreateRefusesARequestThatIsNotJSON(t *testing.T) {
	d := serve(t)
	response, err := http.Post(d.url+"/containers/create", "application/json", strings.NewReader("{"))
	if err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusBadRequest {
		t.Errorf("a request that is not JSON: status %d", response.StatusCode)
	}
}

// With PublishAllPorts every port the image or the client exposes is
// published at a free port of the host, which inspect and the list
// tell.
func TestPublishAllPortsPublishesEveryExposedPort(t *testing.T) {
	d := serve(t)
	config := ocitest.ARM64
	config.Config = ocitest.ImageSection{
		Env:          []string{"PATH=/bin"},
		Entrypoint:   []string{"/bin/sh", "-c"},
		ExposedPorts: map[string]struct{}{"8080/tcp": {}},
	}
	image := d.load(ocitest.Build(t, config, ocitest.Layer(t, ocitest.Tools(t)...)))
	var created struct{ Id string }
	d.ask("POST", "/containers/create?name=exposed", map[string]any{
		"Image": image, "Cmd": []string{"while :; do sleep 1; done"},
		"ExposedPorts": map[string]any{"9000": map[string]any{}},
		"HostConfig":   map[string]any{"PublishAllPorts": true},
	}, &created)
	d.ask("POST", "/containers/"+created.Id+"/start", nil, nil)
	var inspected struct {
		NetworkSettings struct {
			Ports map[string][]struct{ HostIp, HostPort string }
		}
	}
	d.ask("GET", "/containers/exposed/json", nil, &inspected)
	ports := inspected.NetworkSettings.Ports
	published := map[int]int{}
	for _, port := range []string{"9000/tcp", "8080/tcp"} {
		bound := ports[port]
		if len(bound) != 1 || bound[0].HostIp != "127.0.0.1" {
			t.Fatalf("%s published at %+v", port, bound)
		}
		host, err := strconv.Atoi(bound[0].HostPort)
		if err != nil || host == 0 {
			t.Fatalf("%s published at the port %q", port, bound[0].HostPort)
		}
		private, err := strconv.Atoi(strings.TrimSuffix(port, "/tcp"))
		if err != nil {
			t.Fatal(err)
		}
		published[private] = host
	}
	if len(ports) != 2 {
		t.Errorf("the published ports: %+v", ports)
	}
	var listed []struct {
		Ports []struct {
			IP          string
			PrivatePort int
			PublicPort  int
			Type        string
		}
	}
	d.ask("GET", "/containers/json", nil, &listed)
	if len(listed) != 1 || len(listed[0].Ports) != 2 {
		t.Fatalf("the containers listed: %+v", listed)
	}
	for _, port := range listed[0].Ports {
		if port.IP != "127.0.0.1" || port.Type != "tcp" || published[port.PrivatePort] != port.PublicPort {
			t.Errorf("a port listed: %+v; published %v", port, published)
		}
	}
	d.ask("DELETE", "/containers/exposed?force=1", nil, nil)
}

// The list of containers has those that run, or all of them, the
// newest first, and those the filters let through: by name, ID, state
// and label, in the API's form of lists or its older form of sets.
func TestListFiltersContainers(t *testing.T) {
	d := serve(t)
	var network struct{ Id string }
	d.ask("POST", "/networks/create", map[string]any{"Name": "backend"}, &network)
	web := d.create("web-1", map[string]any{"Labels": map[string]string{"tier": "front"}})
	db := d.create("db-1", map[string]any{
		"Labels":     map[string]string{"tier": "back", "keep": ""},
		"Cmd":        []string{"while :; do sleep 1; done"},
		"HostConfig": map[string]any{"NetworkMode": "backend"},
	})
	d.ask("POST", "/containers/"+db+"/start", nil, nil)
	type listed struct {
		Id     string
		Names  []string
		State  string
		Status string
		Labels map[string]string
	}
	list := func(query url.Values) []string {
		t.Helper()
		var containers []listed
		d.ask("GET", "/containers/json?"+query.Encode(), nil, &containers)
		var names []string
		for _, c := range containers {
			names = append(names, strings.Join(c.Names, ","))
		}
		return names
	}
	for query, want := range map[string][]string{
		"":                               {"/db-1"},
		"all=1":                          {"/db-1", "/web-1"},
		`all=1&filters={"name":["web"]}`: {"/web-1"},
		`all=1&filters={"id":["` + web[:10] + `"]}`: {"/web-1"},
		`filters={"status":["created"]}`:            {"/web-1"},
		`all=1&filters={"label":["tier=back"]}`:     {"/db-1"},
		`all=1&filters={"label":["keep"]}`:          {"/db-1"},
		`all=1&filters={"label":["tier"]}`:          {"/db-1", "/web-1"},
		`all=1&filters={"name":{"db":true}}`:        {"/db-1"},
	} {
		parsed, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		if got := list(parsed); strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s: %q, want %q", query, got, want)
		}
	}
	if status, answer := d.do("GET", "/containers/json?filters=not-json", nil); status != http.StatusBadRequest {
		t.Errorf("filters that are not JSON: status %d: %s", status, answer)
	}
	// What the list and inspect say of each.
	var all []listed
	d.ask("GET", "/containers/json?all=1", nil, &all)
	if len(all) != 2 || all[0].State != "running" || !strings.HasPrefix(all[0].Status, "Up ") || all[1].State != "created" || all[1].Status != "Created" || all[1].Labels["tier"] != "front" {
		t.Errorf("all containers: %+v", all)
	}
	var inspected struct {
		Config          struct{ Labels map[string]string }
		NetworkSettings struct {
			Networks map[string]struct{ NetworkID string }
		}
	}
	d.ask("GET", "/containers/"+db+"/json", nil, &inspected)
	if inspected.Config.Labels["tier"] != "back" || len(inspected.NetworkSettings.Networks) != 1 || inspected.NetworkSettings.Networks["backend"].NetworkID != network.Id {
		t.Errorf("a container on a network inspected: %+v", inspected)
	}
	d.ask("GET", "/containers/"+web+"/json", nil, &inspected)
	if _, ok := inspected.NetworkSettings.Networks["bridge"]; !ok {
		t.Errorf("a container on docker's own network inspected: %+v", inspected)
	}
	// The daemon's own description counts them.
	var info struct {
		Containers, ContainersRunning, ContainersStopped, Images int
		MemTotal                                                 int64
	}
	d.ask("GET", "/info", nil, &info)
	if info.Containers != 2 || info.ContainersRunning != 1 || info.ContainersStopped != 1 || info.Images != 1 || info.MemTotal != 128<<20 {
		t.Errorf("the daemon's description: %+v", info)
	}
	d.ask("DELETE", "/containers/"+db+"?force=1", nil, nil)
}

// Every request about a container names one that is there.
func TestRequestsForAContainerThatIsNotThere(t *testing.T) {
	d := serve(t)
	for _, request := range []string{
		"POST /containers/nobody/attach?stream=1",
		"POST /containers/nobody/wait",
		"GET /containers/nobody/logs?stdout=1",
		"POST /containers/nobody/stop",
		"POST /containers/nobody/kill",
		"POST /containers/nobody/resize?h=1&w=1",
		"DELETE /containers/nobody",
		"PUT /containers/nobody/archive?path=/tmp",
		"GET /containers/nobody/archive?path=/tmp",
		"POST /exec/nothing/start",
		"POST /exec/nothing/resize?h=1&w=1",
	} {
		method, path, _ := strings.Cut(request, " ")
		status, answer := d.do(method, path, nil)
		var message struct{ Message string }
		if err := json.Unmarshal(answer, &message); err != nil || status != http.StatusNotFound || message.Message == "" {
			t.Errorf("%s: status %d: %s", request, status, answer)
		}
	}
	// As docker's: an exec's request is read before its container is
	// looked for.
	if status, answer := d.do("POST", "/containers/nobody/exec", map[string]any{"Cmd": []string{"true"}}); status != http.StatusNotFound {
		t.Errorf("an exec in no container: status %d: %s", status, answer)
	}
	if status, answer := d.do("POST", "/containers/nobody/exec", map[string]any{}); status != http.StatusBadRequest {
		t.Errorf("an exec of no command in no container: status %d: %s", status, answer)
	}
}
