package engine_test

import (
	"archive/tar"
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/engine"
	"github.com/goccy/go-linux/internal/ocitest"
	"github.com/goccy/go-linux/oci"
)

// daemon is a Server on a port of this computer, with the test image
// in its cache, and the client the tests ask it with.
type daemon struct {
	t      *testing.T
	url    string
	server *engine.Server
	// image is the test image's ID.
	image string
	// cache is where the daemon keeps its images.
	cache oci.Options
}

func serve(t *testing.T) *daemon {
	t.Helper()
	return serveOn(t, &linux.NetworkConfig{})
}

// serveOn is serve with what the containers reach outside (nil: every
// host, as docker's default network).
func serveOn(t *testing.T, network *linux.NetworkConfig) *daemon {
	t.Helper()
	opts := engine.Options{Images: oci.Options{CacheDir: t.TempDir()}, Network: network, MemoryBytes: 128 << 20}
	image, err := oci.Load(ocitest.Layout(t, map[string]*ocitest.Image{"linux/arm64": ocitest.TestImage(t)}), opts.Images)
	if err != nil {
		t.Fatal(err)
	}
	if err := image.Close(); err != nil {
		t.Fatal(err)
	}
	cached, err := oci.List(opts.Images)
	if err != nil || len(cached) != 1 {
		t.Fatalf("the cache: %v, %v", cached, err)
	}
	server := engine.New(opts)
	listening := httptest.NewServer(server)
	t.Cleanup(func() {
		listening.Close()
		if err := server.Close(); err != nil {
			t.Error(err)
		}
	})
	return &daemon{t: t, url: listening.URL, server: server, image: cached[0].ID, cache: opts.Images}
}

// do makes a request with a JSON body, and returns the answer's status
// and body.
func (d *daemon) do(method, path string, body any) (int, []byte) {
	d.t.Helper()
	var sent io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			d.t.Fatal(err)
		}
		sent = bytes.NewReader(raw)
	}
	request, err := http.NewRequest(method, d.url+path, sent)
	if err != nil {
		d.t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := httpClient.Do(request)
	if err != nil {
		d.t.Fatal(err)
	}
	answer, err := io.ReadAll(response.Body)
	if closeErr := response.Body.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		d.t.Fatal(err)
	}
	return response.StatusCode, answer
}

// ask is do for a request that has to succeed, with the answer read
// into a document.
func (d *daemon) ask(method, path string, body, into any) {
	d.t.Helper()
	status, answer := d.do(method, path, body)
	if status >= 300 {
		d.t.Fatalf("%s %s: status %d: %s", method, path, status, answer)
	}
	if into != nil {
		if err := json.Unmarshal(answer, into); err != nil {
			d.t.Fatalf("%s %s: %v in %s", method, path, err, answer)
		}
	}
}

// create creates a container of the test image.
func (d *daemon) create(name string, config map[string]any) string {
	d.t.Helper()
	config["Image"] = d.image
	var created struct{ Id string }
	d.ask("POST", "/v1.47/containers/create?name="+name, config, &created)
	return created.Id
}

// streams reads a multiplexed stream to its end and returns what came
// on each stream.
func streams(t *testing.T, r io.Reader) (stdout, stderr string) {
	t.Helper()
	var out, errs bytes.Buffer
	for {
		var header [8]byte
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return out.String(), errs.String()
		}
		data := make([]byte, binary.BigEndian.Uint32(header[4:]))
		if _, err := io.ReadFull(r, data); err != nil {
			t.Fatalf("a stream cut within a frame: %v", err)
		}
		if header[0] == 2 {
			errs.Write(data)
		} else {
			out.Write(data)
		}
	}
}

// logs are what a container wrote.
func (d *daemon) logs(id string) (stdout, stderr string) {
	d.t.Helper()
	status, raw := d.do("GET", "/containers/"+id+"/logs?stdout=1&stderr=1", nil)
	if status != http.StatusOK {
		d.t.Fatalf("logs: status %d: %s", status, raw)
	}
	return streams(d.t, bytes.NewReader(raw))
}

// streamDeadline is how long a test reads a stream of the daemon at
// most.
const streamDeadline = 2 * time.Minute

// httpClient asks the daemon: an answer that does not come is a
// failure, not a wait for the test's timeout.
var httpClient = &http.Client{Timeout: streamDeadline}

// upgrade makes a request whose answer is a stream of both ways, and
// returns the connection once the answer's head is read.
func (d *daemon) upgrade(path string, body any) (net.Conn, *bufio.Reader) {
	d.t.Helper()
	raw := []byte{}
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			d.t.Fatal(err)
		}
	}
	conn, err := net.Dial("tcp", strings.TrimPrefix(d.url, "http://"))
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			d.t.Error(err)
		}
	})
	if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: daemon\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n%s", path, len(raw), raw); err != nil {
		d.t.Fatal(err)
	}
	// A stream that does not end, or brings nothing, is a failure, not
	// a wait for the test's timeout: what the tests read comes within
	// seconds. A test that waits longer sets its own deadline.
	if err := conn.SetReadDeadline(time.Now().Add(streamDeadline)); err != nil {
		d.t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	status, err := r.ReadString('\n')
	if err != nil || !strings.Contains(status, "101") {
		d.t.Fatalf("%s: %q, %v", path, status, err)
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			d.t.Fatal(err)
		}
		if line == "\r\n" {
			return conn, r
		}
	}
}

// exec runs a program in a container and returns its output and exit
// code.
func (d *daemon) exec(id string, cmd ...string) (stdout, stderr string, code int) {
	d.t.Helper()
	var created struct{ Id string }
	d.ask("POST", "/containers/"+id+"/exec", map[string]any{"Cmd": cmd, "AttachStdout": true, "AttachStderr": true}, &created)
	_, r := d.upgrade("/exec/"+created.Id+"/start", map[string]any{"Detach": false})
	stdout, stderr = streams(d.t, r)
	var state struct {
		Running  bool
		ExitCode int
	}
	d.ask("GET", "/exec/"+created.Id+"/json", nil, &state)
	if state.Running {
		d.t.Errorf("exec of %q still runs after its output ended", cmd)
	}
	return stdout, stderr, state.ExitCode
}

func TestContainerRunsToItsEnd(t *testing.T) {
	d := serve(t)
	id := d.create("once", map[string]any{
		"Cmd": []string{"echo to stdout as $(id -un) with $ADDED; echo to stderr >&2; exit 4"},
		"Env": []string{"ADDED=the client's"},
	})
	// The client waits before it starts, as docker's does: the wait's
	// answer begins, and ends with the program's.
	waiting := d.begin("POST", "/containers/"+id+"/wait?condition=next-exit")
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if code := exitCodeOf(t, waiting); code != 4 {
		t.Errorf("the wait's answer: %d", code)
	}
	// The image's entrypoint (sh -c) ran the client's command, as the
	// image's user.
	if stdout, stderr := d.logs(id); stdout != "to stdout as app with the client's\n" || stderr != "to stderr\n" {
		t.Errorf("the container's output: %q, %q", stdout, stderr)
	}
	var inspected struct {
		Name  string
		State struct {
			Status   string
			Running  bool
			ExitCode int
		}
	}
	d.ask("GET", "/containers/once/json", nil, &inspected)
	if inspected.Name != "/once" || inspected.State.Status != "exited" || inspected.State.Running || inspected.State.ExitCode != 4 {
		t.Errorf("the container inspected: %+v", inspected)
	}
	// Listed among all, not among the running; gone once removed.
	var listed []struct {
		Id     string
		Names  []string
		State  string
		Status string
	}
	d.ask("GET", "/containers/json", nil, &listed)
	if len(listed) != 0 {
		t.Errorf("the running containers: %+v", listed)
	}
	d.ask("GET", "/containers/json?all=1", nil, &listed)
	if len(listed) != 1 || listed[0].Id != id || listed[0].Names[0] != "/once" || listed[0].State != "exited" || !strings.HasPrefix(listed[0].Status, "Exited (4)") {
		t.Errorf("all containers: %+v", listed)
	}
	d.ask("DELETE", "/containers/"+id[:12], nil, nil)
	if status, _ := d.do("GET", "/containers/once/json", nil); status != http.StatusNotFound {
		t.Errorf("a removed container inspected: status %d", status)
	}
}

func TestContainerServesExecAndFiles(t *testing.T) {
	d := serve(t)
	id := d.create("server", map[string]any{
		"Cmd":        []string{`exec nc -lk -p 9000 -e sh -c 'read line; echo "heard: $line"'`},
		"HostConfig": map[string]any{"PortBindings": map[string]any{"9000/tcp": []map[string]string{{"HostPort": ""}}}},
	})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	// The port the client did not choose is the one the container tells.
	var inspected struct {
		NetworkSettings struct {
			Ports map[string][]struct{ HostIp, HostPort string }
		}
	}
	d.ask("GET", "/containers/"+id+"/json", nil, &inspected)
	bound := inspected.NetworkSettings.Ports["9000/tcp"]
	if len(bound) != 1 || bound[0].HostIp != "127.0.0.1" || bound[0].HostPort == "" || bound[0].HostPort == "0" {
		t.Fatalf("the published port: %+v", inspected.NetworkSettings.Ports)
	}
	var answer []byte
	for range 100 {
		conn, err := net.Dial("tcp", net.JoinHostPort(bound[0].HostIp, bound[0].HostPort))
		if err != nil {
			t.Fatal(err)
		}
		// A connection that comes before the container's server listens
		// is ended at once: with an error, or with nothing read.
		if _, err = io.WriteString(conn, "through the port\n"); err == nil {
			answer, err = io.ReadAll(conn)
		}
		if closeErr := conn.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err == nil && len(answer) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if string(answer) != "heard: through the port\n" {
		t.Errorf("the container's server: %q", answer)
	}

	// A program beside the container's own.
	if stdout, stderr, code := d.exec(id, "sh", "-c", "echo beside; echo oops >&2; exit 3"); stdout != "beside\n" || stderr != "oops\n" || code != 3 {
		t.Errorf("exec: %q, %q, exit code %d", stdout, stderr, code)
	}
	if _, stderr, code := d.exec(id, "no-such-program"); code != 127 || !strings.Contains(stderr, "no-such-program") {
		t.Errorf("exec of a program that is not there: %q, exit code %d", stderr, code)
	}

	// Files in, and out again: into a directory that is there, as
	// docker's has it.
	if _, stderr, code := d.exec(id, "busybox", "mkdir", "/tmp/in"); code != 0 {
		t.Fatalf("the directory to copy into: %s", stderr)
	}
	archive := ocitest.Layer(t, ocitest.File("note.txt", "copied in\n", 0o644))
	request, err := http.NewRequest("PUT", d.url+"/containers/"+id+"/archive?path=/tmp/in", bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	response, err := httpClient.Do(request)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("archive in: %v, %v", response, err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if stdout, _, _ := d.exec(id, "cat", "/tmp/in/note.txt"); stdout != "copied in\n" {
		t.Errorf("the file copied in: %q", stdout)
	}
	status, raw := d.do("GET", "/containers/"+id+"/archive?path=/tmp/in/note.txt", nil)
	if status != http.StatusOK {
		t.Fatalf("archive out: status %d: %s", status, raw)
	}
	out := tar.NewReader(bytes.NewReader(raw))
	if header, err := out.Next(); err != nil || header.Name != "note.txt" {
		t.Errorf("the archive out: %+v, %v", header, err)
	} else if content, err := io.ReadAll(out); err != nil || string(content) != "copied in\n" {
		t.Errorf("the file copied out: %q, %v", content, err)
	}
	if status, _ := d.do("GET", "/containers/"+id+"/archive?path=/no/such", nil); status != http.StatusNotFound {
		t.Errorf("a file that is not there: status %d", status)
	}

	// Stopped, the container keeps its files for its next start.
	if status, raw := d.do("DELETE", "/containers/"+id, nil); status != http.StatusConflict {
		t.Errorf("removing a running container: status %d: %s", status, raw)
	}
	d.ask("POST", "/containers/"+id+"/stop?t=5", nil, nil)
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if stdout, _, _ := d.exec(id, "cat", "/tmp/in/note.txt"); stdout != "copied in\n" {
		t.Errorf("the file after a restart: %q", stdout)
	}
	d.ask("DELETE", "/containers/"+id+"?force=1", nil, nil)
}

func TestContainerTakesItsInputFromAnAttachedClient(t *testing.T) {
	d := serve(t)
	id := d.create("reader", map[string]any{
		"Entrypoint": []string{"cat"}, "OpenStdin": true, "StdinOnce": true, "AttachStdin": true,
	})
	// As docker run -i: attach, then start, then write and end the
	// input.
	conn, r := d.upgrade("/containers/"+id+"/attach?stream=1&stdin=1&stdout=1&stderr=1", nil)
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if _, err := io.WriteString(conn, "typed by the client\n"); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if stdout, _ := streams(t, r); stdout != "typed by the client\n" {
		t.Errorf("what the container gave back: %q", stdout)
	}
	_, answer := d.do("POST", "/containers/"+id+"/wait", nil)
	if !strings.Contains(string(answer), `"StatusCode":0`) {
		t.Errorf("the container's end: %s", answer)
	}
}

func TestContainersOfANetworkFindEachOther(t *testing.T) {
	d := serve(t)
	var network struct{ Id string }
	d.ask("POST", "/networks/create", map[string]any{"Name": "backend"}, &network)
	server := d.create("db", map[string]any{
		"Cmd":        []string{`exec nc -lk -p 9000 -e sh -c 'read line; echo "db heard: $line"'`},
		"HostConfig": map[string]any{"NetworkMode": "backend"},
	})
	d.ask("POST", "/containers/"+server+"/start", nil, nil)
	client := d.create("app", map[string]any{
		"Cmd":              []string{`while ! echo "from $(hostname)" | nc -w 2 db 9000; do sleep 0.1; done`},
		"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{"backend": map[string]any{}}},
	})
	d.ask("POST", "/containers/"+client+"/start", nil, nil)
	if _, answer := d.do("POST", "/containers/"+client+"/wait", nil); !strings.Contains(string(answer), `"StatusCode":0`) {
		t.Errorf("the client's end: %s", answer)
	}
	if stdout, stderr := d.logs(client); stdout != "db heard: from app\n" {
		t.Errorf("what the client heard: %q, %q", stdout, stderr)
	}
	// As docker's: a container of a network that is not there is
	// refused when it is made.
	if status, _ := d.do("POST", "/containers/create", map[string]any{"Image": d.image, "HostConfig": map[string]any{"NetworkMode": "nowhere"}}); status != http.StatusNotFound {
		t.Errorf("a container of a network that is not there: status %d", status)
	}
}

func TestWhatIsNotThere(t *testing.T) {
	d := serve(t)
	for path, body := range map[string]any{
		"POST /containers/create":       map[string]any{"Image": "no-such-image:latest"},
		"POST /containers/nobody/start": nil,
		"GET /containers/nobody/json":   nil,
		"GET /images/no-such/json":      nil,
		"GET /exec/nothing/json":        nil,
		"GET /networks/nowhere":         nil,
		"GET /volumes":                  nil,
	} {
		method, path, _ := strings.Cut(path, " ")
		if status, answer := d.do(method, path, body); status != http.StatusNotFound {
			t.Errorf("%s %s: status %d: %s", method, path, status, answer)
		}
	}
	d.create("taken", map[string]any{})
	if status, _ := d.do("POST", "/containers/create?name=taken", map[string]any{"Image": d.image}); status != http.StatusConflict {
		t.Errorf("a second container of a name: status %d", status)
	}
	// What the daemon tells of itself and its images.
	var version struct{ ApiVersion, Os, Arch string }
	d.ask("GET", "/version", nil, &version)
	if version.ApiVersion == "" || version.Os != "linux" || version.Arch != "arm64" {
		t.Errorf("the version: %+v", version)
	}
	var images []struct {
		Id   string
		Size int64
	}
	d.ask("GET", "/images/json", nil, &images)
	if len(images) != 1 || images[0].Id != "sha256:"+d.image || images[0].Size == 0 {
		t.Errorf("the images: %+v", images)
	}
	var image struct {
		Config struct {
			User       string
			Entrypoint []string
		}
	}
	d.ask("GET", "/images/"+d.image[:12]+"/json", nil, &image)
	if image.Config.User != "app" || len(image.Config.Entrypoint) != 2 {
		t.Errorf("the image inspected: %+v", image)
	}
	if response, err := http.Head(d.url + "/_ping"); err != nil || response.Header.Get("Api-Version") == "" {
		t.Errorf("ping: %v, %v", response, err)
	}
}

func TestListenServesOnAPortOfItsOwn(t *testing.T) {
	daemon, err := engine.Listen("127.0.0.1:0", engine.Options{Images: oci.Options{CacheDir: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	address, ok := strings.CutPrefix(daemon.Host(), "tcp://")
	if !ok {
		t.Fatalf("the daemon's host: %q", daemon.Host())
	}
	response, err := http.Get("http://" + address + "/_ping")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if string(body) != "OK" {
		t.Errorf("ping: %q", body)
	}
	if err := daemon.Close(); err != nil {
		t.Error(err)
	}
	if _, err := http.Get("http://" + address + "/_ping"); err == nil {
		t.Error("the daemon answers after Close")
	}
}
