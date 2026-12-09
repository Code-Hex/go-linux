package engine_test

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goccy/go-linux/engine"
	"github.com/goccy/go-linux/internal/ocitest"
	"github.com/goccy/go-linux/oci"
)

// load puts an image into the daemon's cache, as docker load does, and
// returns its ID.
func (d *daemon) load(image *ocitest.Image) string {
	d.t.Helper()
	loaded, err := oci.Load(ocitest.Layout(d.t, map[string]*ocitest.Image{"linux/arm64": image}), d.cache)
	if err != nil {
		d.t.Fatal(err)
	}
	if err := loaded.Close(); err != nil {
		d.t.Fatal(err)
	}
	return strings.TrimPrefix(image.Manifest, "sha256:")
}

// serveRegistry serves images as a registry does: the manifests by
// "repository:tag" and every blob by its digest. It returns the
// registry's host, as a reference names it.
func serveRegistry(t *testing.T, tags map[string][]byte, blobs map[string][]byte) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v2/"), "/")
		if len(parts) < 3 {
			http.NotFound(w, r)
			return
		}
		repository, kind, name := strings.Join(parts[:len(parts)-2], "/"), parts[len(parts)-2], parts[len(parts)-1]
		content, ok := blobs[name]
		if kind == "manifests" && !ok {
			content, ok = tags[repository+":"+name]
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		if _, err := w.Write(content); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

// pulled pulls an image through the daemon and returns the lines of
// JSON its answer had.
func (d *daemon) pulled(query string) []map[string]any {
	d.t.Helper()
	response := d.begin("POST", "/images/create?"+query)
	var lines []map[string]any
	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() {
		var line map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			d.t.Fatalf("a line of the pull's answer: %v: %q", err, scanner.Text())
		}
		lines = append(lines, line)
	}
	err := scanner.Err()
	if closeErr := response.Body.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		d.t.Fatal(err)
	}
	return lines
}

// An image pulled from a registry, by tag or by digest, is in the
// cache under its reference: listed, inspected, run, and removed by
// it. A pull that fails says so in its answer, which has begun.
func TestImagePulledFromARegistry(t *testing.T) {
	d := serve(t)
	pushed := ocitest.Small(t, ocitest.ARM64, "pulled\n")
	index, blobs := ocitest.Index(t, map[string]*ocitest.Image{
		"linux/amd64": ocitest.Small(t, ocitest.Config{Architecture: "amd64", OS: "linux"}, "for amd64\n"),
		"linux/arm64": pushed,
	})
	host := serveRegistry(t, map[string][]byte{"team/app:v1": index}, blobs)
	reference := host + "/team/app:v1"

	// As docker's: the first pull brings the image, the next finds it.
	lines := d.pulled("fromImage=" + host + "/team/app&tag=v1")
	if len(lines) != 2 || lines[0]["status"] != "Pulling "+reference+" (linux/arm64)" || lines[1]["status"] != "Status: Downloaded newer image for "+reference {
		t.Errorf("the first pull's answer: %v", lines)
	}
	lines = d.pulled("fromImage=" + host + "/team/app&tag=v1")
	if len(lines) != 2 || lines[1]["status"] != "Status: Image is up to date for "+reference {
		t.Errorf("the second pull's answer: %v", lines)
	}
	var images []struct {
		Id       string
		RepoTags []string
	}
	d.ask("GET", "/images/json", nil, &images)
	found := false
	for _, image := range images {
		if image.Id == "sha256:"+strings.TrimPrefix(pushed.Manifest, "sha256:") {
			found = len(image.RepoTags) == 1 && image.RepoTags[0] == reference
		} else if image.RepoTags == nil || len(image.RepoTags) != 0 {
			t.Errorf("an image loaded without a reference: %+v", image)
		}
	}
	if len(images) != 2 || !found {
		t.Errorf("the images after the pull: %+v", images)
	}
	var inspected struct{ RepoTags []string }
	d.ask("GET", "/images/"+reference+"/json", nil, &inspected)
	if len(inspected.RepoTags) != 1 || inspected.RepoTags[0] != reference {
		t.Errorf("the pulled image inspected: %+v", inspected)
	}
	var created struct{ Id string }
	d.ask("POST", "/containers/create", map[string]any{"Image": reference, "Cmd": []string{"cat", "/content"}}, &created)
	d.ask("POST", "/containers/"+created.Id+"/start", nil, nil)
	if code := d.wait(created.Id); code != 0 {
		t.Errorf("the pulled image's container ended with %d", code)
	}
	if stdout, _ := d.logs(created.Id); stdout != "pulled\n" {
		t.Errorf("the pulled image's file: %q", stdout)
	}

	// By digest, the reference has it in place of a tag.
	byDigest := d.pulled("fromImage=" + host + "/team/app&tag=" + pushed.Manifest)
	if len(byDigest) != 2 || byDigest[0]["status"] != "Pulling "+host+"/team/app@"+pushed.Manifest+" (linux/arm64)" {
		t.Errorf("the pull by digest: %v", byDigest)
	}
	// Without a tag, it is the image the registry calls latest, which
	// this one does not have.
	failed := d.pulled("fromImage=" + host + "/team/app")
	if len(failed) != 2 || failed[0]["status"] != "Pulling "+host+"/team/app (linux/arm64)" {
		t.Fatalf("a pull of an image the registry does not have: %v", failed)
	}
	if detail, ok := failed[1]["errorDetail"].(map[string]any); !ok || failed[1]["error"] == "" || detail["message"] != failed[1]["error"] {
		t.Errorf("the failure of a pull: %v", failed[1])
	}
	if status, answer := d.do("POST", "/images/create?fromSrc=-", nil); status != http.StatusBadRequest {
		t.Errorf("an import, which is not served: status %d: %s", status, answer)
	}

	var untagged []map[string]string
	d.ask("DELETE", "/images/"+reference, nil, &untagged)
	if len(untagged) != 1 || untagged[0]["Untagged"] != reference {
		t.Errorf("the image removed: %v", untagged)
	}
	if status, answer := d.do("DELETE", "/images/"+reference, nil); status != http.StatusNotFound {
		t.Errorf("an image removed twice: status %d: %s", status, answer)
	}
}

// What an image's configuration says is what inspect tells of it.
func TestImageInspectTellsTheConfiguration(t *testing.T) {
	d := serve(t)
	config := ocitest.ARM64
	config.Config = ocitest.ImageSection{
		Env:          []string{"PATH=/bin"},
		Cmd:          []string{"sh"},
		ExposedPorts: map[string]struct{}{"8080/tcp": {}},
		Volumes:      map[string]struct{}{"/data": {}},
		StopSignal:   "SIGUSR1",
		Healthcheck:  &ocitest.Healthcheck{Test: []string{"CMD", "true"}, Interval: 5e9, Retries: 3},
	}
	id := d.load(ocitest.Build(t, config, ocitest.Layer(t, ocitest.Tools(t)...)))
	var inspected struct {
		Id, Architecture, Os string
		RepoTags             []string
		Config               struct {
			Cmd          []string
			ExposedPorts map[string]struct{}
			Volumes      map[string]struct{}
			StopSignal   string
			Health       struct {
				Test     []string
				Interval int64
				Retries  int
			} `json:"Healthcheck"`
		}
	}
	d.ask("GET", "/images/sha256:"+id+"/json", nil, &inspected)
	c := inspected.Config
	if inspected.Id != "sha256:"+id || inspected.Architecture != "arm64" || inspected.Os != "linux" || inspected.RepoTags == nil || len(inspected.RepoTags) != 0 {
		t.Errorf("the image inspected: %+v", inspected)
	}
	if len(c.Cmd) != 1 || c.Cmd[0] != "sh" || len(c.ExposedPorts) != 1 || len(c.Volumes) != 1 || c.StopSignal != "SIGUSR1" {
		t.Errorf("the image's configuration: %+v", c)
	}
	if _, ok := c.ExposedPorts["8080/tcp"]; !ok {
		t.Errorf("the image's ports: %v", c.ExposedPorts)
	}
	if _, ok := c.Volumes["/data"]; !ok {
		t.Errorf("the image's volumes: %v", c.Volumes)
	}
	if h := c.Health; len(h.Test) != 2 || h.Test[1] != "true" || h.Interval != 5e9 || h.Retries != 3 {
		t.Errorf("the image's health check: %+v", h)
	}
	// An image's path is answered under /json only.
	if status, answer := d.do("GET", "/images/sha256:"+id, nil); status != http.StatusNotFound {
		t.Errorf("an image's path without json: status %d: %s", status, answer)
	}
}

// A cache that cannot be made is the daemon's failure, not "no such
// image": listing, running and removing images fail, and so does the
// daemon's own description, which counts the images.
func TestImageCacheThatCannotBeMade(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(blocked, []byte("in the way\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server := engine.New(engine.Options{Images: oci.Options{CacheDir: filepath.Join(blocked, "images")}})
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
	})
	listening := httptest.NewServer(server)
	t.Cleanup(listening.Close)
	d := &daemon{t: t, url: listening.URL, server: server}
	for _, request := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/images/json", nil},
		{"GET", "/images/alpine/json", nil},
		{"POST", "/containers/create", map[string]any{"Image": "alpine"}},
		{"DELETE", "/images/alpine", nil},
		{"GET", "/info", nil},
	} {
		if status, answer := d.do(request.method, request.path, request.body); status != http.StatusInternalServerError {
			t.Errorf("%s %s: status %d: %s", request.method, request.path, status, answer)
		}
	}
}

// A daemon of the zero Options gives each machine 512 MiB, and has
// nothing yet.
func TestDaemonDescribesItsDefaults(t *testing.T) {
	server := engine.New(engine.Options{Images: oci.Options{CacheDir: t.TempDir()}})
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
	})
	listening := httptest.NewServer(server)
	t.Cleanup(listening.Close)
	d := &daemon{t: t, url: listening.URL, server: server}
	var info struct {
		Images, Containers int
		MemTotal           int64
	}
	d.ask("GET", "/info", nil, &info)
	if info.Images != 0 || info.Containers != 0 || info.MemTotal != 512<<20 {
		t.Errorf("the daemon's description: %+v", info)
	}
}
