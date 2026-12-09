package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/goccy/go-linux/internal/ocitest"
	"github.com/goccy/go-linux/oci"
)

// dockerClient is a client of the Docker Engine API on a unix socket,
// as the docker command is with DOCKER_HOST=unix://PATH.
type dockerClient struct {
	t      *testing.T
	client *http.Client
}

func newDockerClient(t *testing.T, socket string) *dockerClient {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", socket)
	}
	// An answer that does not come is a failure, not a wait for the
	// test's timeout.
	return &dockerClient{t: t, client: &http.Client{Transport: &http.Transport{DialContext: dial}, Timeout: testDeadline}}
}

// ask makes a request with a JSON body that has to succeed, and returns
// the answer's body.
func (c *dockerClient) ask(method, path string, body any) []byte {
	c.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		c.t.Fatal(err)
	}
	request, err := http.NewRequest(method, "http://docker"+path, bytes.NewReader(raw))
	if err != nil {
		c.t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.client.Do(request)
	if err != nil {
		c.t.Fatal(err)
	}
	answer, err := io.ReadAll(response.Body)
	if closeErr := response.Body.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		c.t.Fatal(err)
	}
	if response.StatusCode >= 300 {
		c.t.Fatalf("%s %s: status %d: %s", method, path, response.StatusCode, answer)
	}
	return answer
}

// dockerd serves the Docker Engine API on the address -H names, with
// the images of the user's cache, until it is interrupted.
func TestDockerdServesTheEngineAPI(t *testing.T) {
	useTestCache(t)
	// The image the container runs, in the user's cache, by its ID.
	image := ocitest.TestImage(t)
	loaded, err := oci.Load(ocitest.Layout(t, map[string]*ocitest.Image{"linux/arm64": image}), oci.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := loaded.Close(); err != nil {
		t.Fatal(err)
	}
	// A socket's path is short: the system's temporary directory, not
	// the test's.
	dir, err := os.MkdirTemp("", "golinux")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	socket := filepath.Join(dir, "docker.sock")

	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// What the daemon says comes within seconds: a message that does not
	// is a failure, not a wait for the test's timeout.
	if err := r.SetReadDeadline(time.Now().Add(testDeadline)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, file := range []*os.File{stdin, stdout, r} {
			if err := file.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	restore := swapStandardFiles(standardFiles{stdin, stdout, w})
	var code int
	served := make(chan struct{})
	go func() {
		defer close(served)
		code = dockerd([]string{"-H", "unix://" + socket})
		restore()
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	}()
	// A test that failed before the daemon's end interrupts it, as it
	// would be.
	t.Cleanup(func() { interruptUntil(t, served) })
	// The daemon tells where it serves once it takes interrupts.
	messages := bufio.NewReader(r)
	if line, err := messages.ReadString('\n'); err != nil || line != "golinux: serving the Docker Engine API; use it with DOCKER_HOST=unix://"+socket+"\n" {
		t.Fatalf("the daemon's first message: %q, %v", line, err)
	}

	docker := newDockerClient(t, socket)
	t.Cleanup(docker.client.CloseIdleConnections)
	var version struct{ ApiVersion, Os string }
	if err := json.Unmarshal(docker.ask("GET", "/v1.47/version", nil), &version); err != nil || version.ApiVersion == "" || version.Os != "linux" {
		t.Errorf("the daemon's version: %+v, %v", version, err)
	}
	var created struct{ Id string }
	if err := json.Unmarshal(docker.ask("POST", "/containers/create", map[string]any{"Image": strings.TrimPrefix(image.Manifest, "sha256:"), "Cmd": []string{"echo through dockerd"}}), &created); err != nil {
		t.Fatal(err)
	}
	docker.ask("POST", "/containers/"+created.Id+"/start", nil)
	var ended struct{ StatusCode int }
	if err := json.Unmarshal(docker.ask("POST", "/containers/"+created.Id+"/wait", nil), &ended); err != nil || ended.StatusCode != 0 {
		t.Errorf("the container's end: %+v, %v", ended, err)
	}
	// The output is one frame of the multiplexed stream: the standard
	// output's, and its length.
	logs := docker.ask("GET", "/containers/"+created.Id+"/logs?stdout=1", nil)
	if len(logs) < 8 || logs[0] != 1 || int(binary.BigEndian.Uint32(logs[4:8])) != len(logs)-8 || string(logs[8:]) != "through dockerd\n" {
		t.Errorf("the container's output: %q", logs)
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case <-served:
	case <-time.After(testDeadline):
		t.Fatal("dockerd did not end when it was interrupted")
	}
	if code != 0 {
		t.Errorf("dockerd ended with %d", code)
	}
	if rest, err := io.ReadAll(messages); err != nil || len(rest) != 0 {
		t.Errorf("what the daemon said after its first message: %q, %v", rest, err)
	}
	if conn, err := net.Dial("unix", socket); err == nil {
		t.Error("the daemon answers after its end")
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	}
}

// dockerd needs an address of TCP or of a unix socket, where it can
// listen.
func TestDockerdRefusesAnAddress(t *testing.T) {
	useTestCache(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := taken.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, c := range []struct {
		address string
		code    int
	}{
		// As dockerd's: an address without its scheme is tcp's.
		{taken.Addr().String(), 1},
		{"udp://127.0.0.1:2375", 2},
		{"tcp://" + taken.Addr().String(), 1},
		{"unix://" + filepath.Join(t.TempDir(), "missing", "docker.sock"), 1},
	} {
		if code, stdout, stderr := call(t, "", func() int { return dockerd([]string{"-H", c.address}) }); code != c.code || stdout != "" || stderr == "" {
			t.Errorf("dockerd -H %s: exit code %d, stdout %q, stderr %q", c.address, code, stdout, stderr)
		}
	}
}
