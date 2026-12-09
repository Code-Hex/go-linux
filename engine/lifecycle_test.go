package engine_test

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// output reads a container's or an exec's output as it comes: the
// frames of the API's multiplexed stream, or what a terminal shows, as
// it is.
type output struct {
	t   *testing.T
	r   io.Reader
	raw bool
	// stdout has what came on the terminal too.
	stdout, stderr strings.Builder
}

// next reads one more piece of the output, and reports whether there
// was one before the stream's end.
func (o *output) next() bool {
	o.t.Helper()
	if o.raw {
		buf := make([]byte, 4096)
		n, err := o.r.Read(buf)
		o.stdout.Write(buf[:n])
		return n > 0 || err == nil
	}
	var header [8]byte
	if _, err := io.ReadFull(o.r, header[:]); err != nil {
		return false
	}
	data := make([]byte, binary.BigEndian.Uint32(header[4:]))
	if _, err := io.ReadFull(o.r, data); err != nil {
		o.t.Fatalf("a stream cut within a frame: %v", err)
	}
	if header[0] == 2 {
		o.stderr.Write(data)
	} else {
		o.stdout.Write(data)
	}
	return true
}

// until reads until the standard output has text, and returns all of
// it so far.
func (o *output) until(text string) string {
	o.t.Helper()
	for !strings.Contains(o.stdout.String(), text) {
		if !o.next() {
			o.t.Fatalf("the output ended before %q: %q, %q", text, o.stdout.String(), o.stderr.String())
		}
	}
	return o.stdout.String()
}

// rest reads to the output's end, and returns all of it.
func (o *output) rest() (stdout, stderr string) {
	o.t.Helper()
	for o.next() {
	}
	return o.stdout.String(), o.stderr.String()
}

// follow follows a container's output from its start, as docker logs
// -f does.
func (d *daemon) follow(id string) *output {
	d.t.Helper()
	// A followed output that does not end is a failure, not a wait for
	// the test's timeout.
	response, err := httpClient.Get(d.url + "/containers/" + id + "/logs?follow=1&stdout=1&stderr=1")
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() {
		if err := response.Body.Close(); err != nil {
			d.t.Error(err)
		}
	})
	if response.StatusCode != http.StatusOK {
		d.t.Fatalf("logs: status %d", response.StatusCode)
	}
	return &output{t: d.t, r: response.Body, raw: response.Header.Get("Content-Type") == "application/vnd.docker.raw-stream"}
}

// begin makes a request and returns once its answer has begun: for
// an answer that ends later, as that of a wait.
func (d *daemon) begin(method, path string) *http.Response {
	d.t.Helper()
	request, err := http.NewRequest(method, d.url+path, nil)
	if err != nil {
		d.t.Fatal(err)
	}
	response, err := httpClient.Do(request)
	if err != nil {
		d.t.Fatal(err)
	}
	// An answer a failed test leaves open would keep the server's
	// Close waiting for its handler; a second close of one read to its
	// end does nothing.
	d.t.Cleanup(func() {
		if err := response.Body.Close(); err != nil {
			d.t.Error(err)
		}
	})
	if response.StatusCode != http.StatusOK {
		d.t.Fatalf("%s %s: status %d", method, path, response.StatusCode)
	}
	return response
}

// exitCodeOf reads the answer of a wait to its end: the exit code it
// tells.
func exitCodeOf(t *testing.T, response *http.Response) int {
	t.Helper()
	var ended struct{ StatusCode int }
	err := json.NewDecoder(response.Body).Decode(&ended)
	if closeErr := response.Body.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	return ended.StatusCode
}

// wait waits for a container's end and returns its exit code.
func (d *daemon) wait(id string) int {
	d.t.Helper()
	return exitCodeOf(d.t, d.begin("POST", "/containers/"+id+"/wait"))
}

// state is a container's state as inspect tells it.
type state struct {
	Status   string
	Running  bool
	ExitCode int
}

func (d *daemon) state(id string) state {
	d.t.Helper()
	var inspected struct{ State state }
	d.ask("GET", "/containers/"+id+"/json", nil, &inspected)
	return inspected.State
}

// stream makes a request whose answer is a stream of both ways, as
// upgrade does, and returns the connection and the answer's head, with
// the stream after it. Without upgrading the answer is a stream all the
// same, behind a head of 200 OK, as older clients take it.
func (d *daemon) stream(path string, upgrading bool) (net.Conn, *http.Response, *bufio.Reader) {
	d.t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(d.url, "http://"))
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			d.t.Error(err)
		}
	})
	head := "POST " + path + " HTTP/1.1\r\nHost: daemon\r\nContent-Type: application/json\r\nContent-Length: 2\r\n"
	if upgrading {
		head += "Connection: Upgrade\r\nUpgrade: tcp\r\n"
	}
	if _, err := io.WriteString(conn, head+"\r\n{}"); err != nil {
		d.t.Fatal(err)
	}
	// As upgrade's: a stream that does not end is a failure.
	if err := conn.SetReadDeadline(time.Now().Add(streamDeadline)); err != nil {
		d.t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	response, err := http.ReadResponse(r, nil)
	if err != nil {
		d.t.Fatal(err)
	}
	return conn, response, r
}

// A container that runs is not started again, and one that has ended
// is neither killed nor stopped; a kill sends the signal it names, and
// SIGKILL when it names none.
func TestKillSendsTheSignalItNames(t *testing.T) {
	d := serve(t)
	id := d.create("signalled", map[string]any{"Cmd": []string{`trap 'echo got USR1; exit 5' USR1; echo ready; while :; do sleep 1; done`}})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if status, answer := d.do("POST", "/containers/"+id+"/start", nil); status != http.StatusNotModified {
		t.Errorf("a running container started again: status %d: %s", status, answer)
	}
	d.follow(id).until("ready\n")
	if status, answer := d.do("POST", "/containers/"+id+"/kill?signal=SIGNOTHING", nil); status != http.StatusBadRequest {
		t.Errorf("a kill with a signal that is not one: status %d: %s", status, answer)
	}
	d.ask("POST", "/containers/"+id+"/kill?signal=SIGUSR1", nil, nil)
	if code := d.wait(id); code != 5 {
		t.Errorf("the exit code after the signal: %d", code)
	}
	if stdout, _ := d.logs(id); stdout != "ready\ngot USR1\n" {
		t.Errorf("what the signalled program wrote: %q", stdout)
	}
	if status, answer := d.do("POST", "/containers/"+id+"/kill", nil); status != http.StatusConflict {
		t.Errorf("a kill of a container that has ended: status %d: %s", status, answer)
	}
	if status, answer := d.do("POST", "/containers/"+id+"/stop", nil); status != http.StatusNotModified {
		t.Errorf("a stop of a container that has ended: status %d: %s", status, answer)
	}

	killed := d.create("killed", map[string]any{"Cmd": []string{`while :; do sleep 1; done`}})
	d.ask("POST", "/containers/"+killed+"/start", nil, nil)
	d.ask("POST", "/containers/"+killed+"/kill", nil, nil)
	if code := d.wait(killed); code != 128+9 {
		t.Errorf("the exit code of a program killed: %d", code)
	}
}

// A stop sends the container's own stop signal, and kills a program
// that is still there when the grace period ends.
func TestStopUsesTheContainersStopSignal(t *testing.T) {
	d := serve(t)
	graceful := d.create("graceful", map[string]any{
		"StopSignal": "SIGUSR1",
		"Cmd":        []string{`trap 'echo stopping; exit 3' USR1; echo ready; while :; do sleep 1; done`},
	})
	d.ask("POST", "/containers/"+graceful+"/start", nil, nil)
	d.follow(graceful).until("ready\n")
	d.ask("POST", "/containers/"+graceful+"/stop?t=60", nil, nil)
	if got := d.state(graceful); got.Status != "exited" || got.ExitCode != 3 {
		t.Errorf("a container stopped by its signal: %+v", got)
	}
	if stdout, _ := d.logs(graceful); stdout != "ready\nstopping\n" {
		t.Errorf("what the stopped program wrote: %q", stdout)
	}

	stubborn := d.create("stubborn", map[string]any{
		"StopSignal": "USR2",
		"Cmd":        []string{`trap '' USR2; echo ready; while :; do sleep 1; done`},
	})
	d.ask("POST", "/containers/"+stubborn+"/start", nil, nil)
	d.follow(stubborn).until("ready\n")
	d.ask("POST", "/containers/"+stubborn+"/stop?t=0", nil, nil)
	if got := d.state(stubborn); got.Status != "exited" || got.ExitCode != 128+9 {
		t.Errorf("a container that ignores its stop signal: %+v", got)
	}

	// A stop signal that is none is the client's mistake, refused when
	// the container is made, as docker's; so is one a stop names, and
	// the container runs on.
	if status, answer := d.do("POST", "/containers/create", map[string]any{"Image": d.image, "StopSignal": "SIGNOTHING"}); status != http.StatusBadRequest {
		t.Errorf("a container with a stop signal that is none: status %d: %s", status, answer)
	}
	running := d.running("mistaken")
	if status, answer := d.do("POST", "/containers/"+running+"/stop?signal=SIGNOTHING", nil); status != http.StatusBadRequest {
		t.Errorf("a stop with a signal that is none: status %d: %s", status, answer)
	}
	if got := d.state(running); !got.Running {
		t.Errorf("the container after a stop that failed: %+v", got)
	}
	d.ask("DELETE", "/containers/"+running+"?force=true", nil, nil)
}

// A wait for a container's removal ends with it: for a container that
// never started, and for one that has ended.
func TestWaitEndsWhenTheContainerIsRemoved(t *testing.T) {
	d := serve(t)
	never := d.create("never-started", map[string]any{})
	waiting := d.begin("POST", "/containers/"+never+"/wait?condition=removed")
	d.ask("DELETE", "/containers/"+never, nil, nil)
	if code := exitCodeOf(t, waiting); code != 0 {
		t.Errorf("the wait of a container removed before its start: %d", code)
	}

	ended := d.create("ended", map[string]any{"Cmd": []string{"exit 6"}})
	d.ask("POST", "/containers/"+ended+"/start", nil, nil)
	if code := d.wait(ended); code != 6 {
		t.Errorf("the container's end: %d", code)
	}
	waiting = d.begin("POST", "/containers/"+ended+"/wait?condition=removed")
	d.ask("DELETE", "/containers/"+ended, nil, nil)
	if code := exitCodeOf(t, waiting); code != 6 {
		t.Errorf("the wait for the removal of a container that has ended: %d", code)
	}
}

// A container that is removed automatically (docker run --rm) is gone
// once it has ended; the client's waits for its end and for its removal
// end then, with the code it ended with.
func TestAutoRemovedContainerIsGoneAfterItsEnd(t *testing.T) {
	d := serve(t)
	id := d.create("transient", map[string]any{"Cmd": []string{"echo once; exit 3"}, "HostConfig": map[string]any{"AutoRemove": true}})
	removal := d.begin("POST", "/containers/"+id+"/wait?condition=removed")
	end := d.begin("POST", "/containers/"+id+"/wait?condition=next-exit")
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if code := exitCodeOf(t, removal); code != 3 {
		t.Errorf("the container's end, waited for to its removal: %d", code)
	}
	if code := exitCodeOf(t, end); code != 3 {
		t.Errorf("the container's end: %d", code)
	}
	if status, _ := d.do("GET", "/containers/"+id+"/json", nil); status != http.StatusNotFound {
		t.Errorf("an automatically removed container inspected: status %d", status)
	}
	var listed []struct{ Id string }
	d.ask("GET", "/containers/json?all=1", nil, &listed)
	if len(listed) != 0 {
		t.Errorf("the containers after the removal: %+v", listed)
	}
}

// A container on a terminal has one stream of output, as the terminal
// shows it, which its logs and an attached client get as it is.
func TestContainerOnATerminal(t *testing.T) {
	d := serve(t)
	id := d.create("tty", map[string]any{"Tty": true, "Cmd": []string{`[ -t 0 ] && [ -t 1 ] && echo "a terminal of $(stty size)"; echo to stderr >&2`}})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if code := d.wait(id); code != 0 {
		t.Errorf("the container's end: %d", code)
	}
	// A terminal made without ConsoleSize is 24 by 80, a machine's
	// terminal of no size, where docker's is 0 by 0 until the resize its
	// clients send at once.
	const shown = "a terminal of 24 80\r\nto stderr\r\n"
	response := d.begin("GET", "/containers/"+id+"/logs?stdout=1&stderr=1")
	logs, err := io.ReadAll(response.Body)
	if closeErr := response.Body.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	if kind := response.Header.Get("Content-Type"); kind != "application/vnd.docker.raw-stream" || string(logs) != shown {
		t.Errorf("the logs of a container on a terminal: %s: %q", kind, logs)
	}
	// An attached client that asks for the logs gets them; of a
	// container that has ended, without its stream, which would be its
	// next run's (docker start -a).
	_, head, r := d.stream("/containers/"+id+"/attach?logs=1&stream=0&stdout=1&stderr=1", true)
	attached := &output{t: t, r: r, raw: true}
	if stdout, _ := attached.rest(); head.StatusCode != http.StatusSwitchingProtocols || head.Header.Get("Content-Type") != "application/vnd.docker.raw-stream" || stdout != shown {
		t.Errorf("attached to a container on a terminal: %s %s: %q", head.Status, head.Header.Get("Content-Type"), stdout)
	}
}

// A resize tells the program on a container's terminal the new size of
// its window.
func TestResizeTellsTheContainersTerminal(t *testing.T) {
	d := serve(t)
	id := d.create("resized", map[string]any{"Tty": true, "OpenStdin": true, "AttachStdin": true, "Cmd": []string{`echo ready; read line; stty size`}})
	conn, r := d.upgrade("/containers/"+id+"/attach?stream=1&stdin=1&stdout=1&stderr=1", nil)
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	screen := &output{t: t, r: r, raw: true}
	screen.until("ready")
	d.ask("POST", "/containers/"+id+"/resize?h=40&w=100", nil, nil)
	if _, err := io.WriteString(conn, "\n"); err != nil {
		t.Fatal(err)
	}
	screen.until("40 100")
	if code := d.wait(id); code != 0 {
		t.Errorf("the container's end: %d", code)
	}
	if status, _ := d.do("POST", "/containers/nobody/resize?h=40&w=100", nil); status != http.StatusNotFound {
		t.Errorf("a resize of a container that is not there: status %d", status)
	}
}

// What a client asks of a container's logs is what it gets: the
// standard output alone, or its errors alone.
func TestLogsGiveTheStreamsAskedFor(t *testing.T) {
	d := serve(t)
	id := d.create("both", map[string]any{"Cmd": []string{`echo out; echo err >&2`}})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if code := d.wait(id); code != 0 {
		t.Errorf("the container's end: %d", code)
	}
	for query, want := range map[string][2]string{
		"stdout=1":          {"out\n", ""},
		"stderr=1":          {"", "err\n"},
		"stdout=1&stderr=1": {"out\n", "err\n"},
	} {
		status, raw := d.do("GET", "/containers/"+id+"/logs?"+query, nil)
		if stdout, stderr := streams(t, strings.NewReader(string(raw))); status != http.StatusOK || stdout != want[0] || stderr != want[1] {
			t.Errorf("logs?%s: status %d: %q, %q", query, status, stdout, stderr)
		}
	}
}

// The output of a restarted container goes on: logs that follow it
// follow the new run, after what the runs before wrote.
func TestRestartedContainersOutputIsFollowed(t *testing.T) {
	d := serve(t)
	id := d.create("again", map[string]any{"Cmd": []string{"echo run; sleep 1; echo later"}})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if code := d.wait(id); code != 0 {
		t.Fatalf("the first run's end: %d", code)
	}
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	status, raw := d.do("GET", "/containers/"+id+"/logs?follow=1&stdout=1", nil)
	if status != http.StatusOK {
		t.Fatalf("logs: status %d: %s", status, raw)
	}
	if stdout, stderr := streams(t, bytes.NewReader(raw)); stdout != "run\nlater\nrun\nlater\n" || stderr != "" {
		t.Errorf("the followed logs of a restarted container: %q, %q", stdout, stderr)
	}
}
