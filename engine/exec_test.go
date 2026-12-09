package engine_test

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// running is a container of the test image that runs until it is
// removed.
func (d *daemon) running(name string) string {
	d.t.Helper()
	id := d.create(name, map[string]any{"Cmd": []string{"while :; do sleep 1; done"}})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	return id
}

// execCreated creates an exec in a container and returns its ID.
func (d *daemon) execCreated(container string, config map[string]any) string {
	d.t.Helper()
	var created struct{ Id string }
	d.ask("POST", "/containers/"+container+"/exec", config, &created)
	return created.Id
}

// An exec is refused for a container that does not run and for a
// request without a program; one created for a container that is gone
// by its start does not start.
func TestExecRefusesWhatCannotRun(t *testing.T) {
	d := serve(t)
	created := d.create("created", map[string]any{})
	if status, answer := d.do("POST", "/containers/"+created+"/exec", map[string]any{"Cmd": []string{"true"}}); status != http.StatusConflict {
		t.Errorf("an exec in a container that has not started: status %d: %s", status, answer)
	}
	id := d.running("running")
	if status, answer := d.do("POST", "/containers/"+id+"/exec", map[string]any{"Env": []string{"A=b"}}); status != http.StatusBadRequest {
		t.Errorf("an exec without a program: status %d: %s", status, answer)
	}
	response, err := http.Post(d.url+"/containers/"+id+"/exec", "application/json", strings.NewReader("not json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusBadRequest {
		t.Errorf("an exec request that is not JSON: status %d", response.StatusCode)
	}
	orphan := d.execCreated(id, map[string]any{"Cmd": []string{"true"}})
	d.ask("DELETE", "/containers/"+id+"?force=1", nil, nil)
	// As docker's: a container's execs go with it.
	if status, answer := d.do("POST", "/exec/"+orphan+"/start", map[string]any{"Detach": true}); status != http.StatusNotFound {
		t.Errorf("an exec started after its container was removed: status %d: %s", status, answer)
	}
}

// An exec on a terminal has one stream, as the terminal shows it, and
// hears of a resize of its window.
func TestExecOnATerminalIsResized(t *testing.T) {
	d := serve(t)
	id := d.running("terminal")
	exec := d.execCreated(id, map[string]any{
		"Cmd": []string{"sh", "-c", `echo "size $(stty size)"; read line; stty size; echo to stderr >&2`},
		"Tty": true, "AttachStdin": true, "AttachStdout": true,
	})
	conn, r := d.upgrade("/exec/"+exec+"/start", map[string]any{"Detach": false, "Tty": true})
	screen := &output{t: t, r: r, raw: true}
	// Without ConsoleSize, 24 by 80, a machine's terminal of no size
	// (docker's is 0 by 0 until the resize its clients send at once).
	screen.until("size 24 80\r\n")
	d.ask("POST", "/exec/"+exec+"/resize?h=30&w=90", nil, nil)
	if _, err := io.WriteString(conn, "\n"); err != nil {
		t.Fatal(err)
	}
	if shown, _ := screen.rest(); !strings.HasSuffix(shown, "30 90\r\nto stderr\r\n") {
		t.Errorf("the exec's terminal: %q", shown)
	}
	var inspected struct {
		Running       bool
		ExitCode      int
		ProcessConfig struct {
			Entrypoint string
			Tty        bool
		}
	}
	d.ask("GET", "/exec/"+exec+"/json", nil, &inspected)
	if inspected.ExitCode != 0 || inspected.ProcessConfig.Entrypoint != "sh" || !inspected.ProcessConfig.Tty {
		t.Errorf("the exec inspected: %+v", inspected)
	}
}

// An exec with an input reads what the client writes, to its end.
func TestExecReadsTheClientsInput(t *testing.T) {
	d := serve(t)
	id := d.running("input")
	exec := d.execCreated(id, map[string]any{"Cmd": []string{"cat"}, "AttachStdin": true, "AttachStdout": true})
	conn, r := d.upgrade("/exec/"+exec+"/start", map[string]any{"Detach": false})
	if _, err := io.WriteString(conn, "fed to the exec\n"); err != nil {
		t.Fatal(err)
	}
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		t.Fatalf("the connection is a %T", conn)
	}
	if err := tcp.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if stdout, stderr := streams(t, r); stdout != "fed to the exec\n" || stderr != "" {
		t.Errorf("what the exec gave back: %q, %q", stdout, stderr)
	}
}

// A detached exec runs on its own; a client without an upgrade gets
// the stream of another all the same, behind a plain answer.
func TestExecDetachedAndWithoutUpgrade(t *testing.T) {
	d := serve(t)
	id := d.running("background")
	detached := d.execCreated(id, map[string]any{"Cmd": []string{"sh", "-c", "echo from the background > /tmp/detached"}})
	if status, answer := d.do("POST", "/exec/"+detached+"/start", map[string]any{"Detach": true}); status != http.StatusOK || len(answer) != 0 {
		t.Errorf("a detached exec's start: status %d: %q", status, answer)
	}
	waiter := d.execCreated(id, map[string]any{"Cmd": []string{"sh", "-c", "while [ ! -s /tmp/detached ]; do sleep 0.1; done; cat /tmp/detached"}, "AttachStdout": true})
	_, head, r := d.stream("/exec/"+waiter+"/start", false)
	if head.StatusCode != http.StatusOK || head.Header.Get("Content-Type") != "application/vnd.docker.multiplexed-stream" {
		t.Errorf("the answer without an upgrade: %s %s", head.Status, head.Header.Get("Content-Type"))
	}
	if stdout, stderr := streams(t, r); stdout != "from the background\n" || stderr != "" {
		t.Errorf("what the detached exec wrote: %q, %q", stdout, stderr)
	}
}

// A stream needs a connection the server can take over: a client of
// HTTP/2, say, has none, and is told so.
func TestStreamsNeedAConnectionToTakeOver(t *testing.T) {
	d := serve(t)
	id := d.running("streams")
	exec := d.execCreated(id, map[string]any{"Cmd": []string{"true"}})
	for _, path := range []string{"/containers/" + id + "/attach?stream=1&stdout=1", "/exec/" + exec + "/start"} {
		recorder := httptest.NewRecorder()
		d.server.ServeHTTP(recorder, httptest.NewRequest("POST", path, strings.NewReader("{}")))
		var message struct{ Message string }
		if err := json.Unmarshal(recorder.Body.Bytes(), &message); err != nil || recorder.Code != http.StatusBadRequest || message.Message == "" {
			t.Errorf("%s over a connection that cannot be taken over: %d: %s", path, recorder.Code, recorder.Body)
		}
	}
}

// Files are copied to and from a container, before its start as well,
// as clients do (testcontainers copies them between create and start):
// a HEAD tells of a file without its archive, and what is no archive or
// names no path is refused.
func TestArchiveOfAContainer(t *testing.T) {
	d := serve(t)
	created := d.create("unstarted", map[string]any{"Cmd": []string{"cat /tmp/before"}})
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	if err := w.WriteHeader(&tar.Header{Name: "before", Mode: 0o644, Size: 7, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("copied\n")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest("PUT", d.url+"/containers/"+created+"/archive?path=/tmp", &archive)
	if err != nil {
		t.Fatal(err)
	}
	response, err := httpClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("a copy to a container before its start: status %d", response.StatusCode)
	}
	d.ask("POST", "/containers/"+created+"/start", nil, nil)
	if code := d.wait(created); code != 0 {
		t.Errorf("the container's end: %d", code)
	}
	if stdout, _ := d.logs(created); stdout != "copied\n" {
		t.Errorf("the program read the file copied before its start: %q", stdout)
	}
	id := d.running("copied")
	request, err = http.NewRequest("HEAD", d.url+"/containers/"+id+"/archive?path=/etc/passwd", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err = httpClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	var stat struct{ Name string }
	raw, err := base64.StdEncoding.DecodeString(response.Header.Get("X-Docker-Container-Path-Stat"))
	if err == nil {
		err = json.Unmarshal(raw, &stat)
	}
	if err != nil || response.StatusCode != http.StatusOK || stat.Name != "passwd" {
		t.Errorf("a HEAD of a file's archive: status %d: %+v, %v", response.StatusCode, stat, err)
	}
	// As docker's: a body that is no archive is the server's failure, a
	// request without a path the client's.
	for name, want := range map[string]struct {
		path   string
		status int
	}{
		"no archive":            {"/containers/" + id + "/archive?path=/tmp", http.StatusInternalServerError},
		"no path":               {"/containers/" + id + "/archive", http.StatusBadRequest},
		"a path not there":      {"/containers/" + id + "/archive?path=/no/such/dir", http.StatusNotFound},
		"a file's path":         {"/containers/" + id + "/archive?path=/etc/passwd", http.StatusBadRequest},
		"a path through a file": {"/containers/" + id + "/archive?path=/etc/passwd/x", http.StatusInternalServerError},
		"a file's path and /":   {"/containers/" + id + "/archive?path=/etc/passwd/", http.StatusInternalServerError},
	} {
		path := want.path
		request, err := http.NewRequest("PUT", d.url+path, bytes.NewReader([]byte("not an archive")))
		if err != nil {
			t.Fatal(err)
		}
		response, err := httpClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != want.status {
			t.Errorf("an archive put with %s: status %d, want %d", name, response.StatusCode, want.status)
		}
	}
}
