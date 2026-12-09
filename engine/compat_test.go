package engine_test

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A stop signal that cannot be sent is followed by the kill a while
// later, as docker's follows one whose sending fails: the stop does not
// fail. A real-time signal is one this engine cannot send (a machine
// passes on signals of a name only), where docker's would send it.
func TestStopWithASignalThatCannotBeSentKills(t *testing.T) {
	d := serve(t)
	id := d.create("stubborn", map[string]any{"Cmd": []string{"while :; do sleep 1; done"}, "StopSignal": "40"})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if status, answer := d.do("POST", "/containers/"+id+"/stop?t=1", nil); status != http.StatusNoContent {
		t.Fatalf("stop: status %d: %s", status, answer)
	}
	if got := d.state(id); got.Status != "exited" || got.ExitCode != 128+9 {
		t.Errorf("the container after the stop: %+v, want killed", got)
	}
}

// A stop that names its signal (docker stop -s) sends that one.
func TestStopSendsTheSignalItNames(t *testing.T) {
	d := serve(t)
	id := d.create("signalled", map[string]any{"Cmd": []string{"trap 'exit 5' USR1; echo ready; while :; do sleep 1; done"}})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	d.follow(id).until("ready")
	if status, answer := d.do("POST", "/containers/"+id+"/stop?signal=SIGUSR1&t=30", nil); status != http.StatusNoContent {
		t.Fatalf("stop: status %d: %s", status, answer)
	}
	if got := d.state(id); got.ExitCode != 5 {
		t.Errorf("the container after a stop with SIGUSR1: %+v, want its trap's exit 5", got)
	}
}

// docker start -ai of a container that has ended: the client waits for
// the next exit and attaches before it starts, and gets the next run's
// output, gives it its input, and learns its exit code.
func TestStartAttachedToAContainerThatEnded(t *testing.T) {
	d := serve(t)
	id := d.create("again", map[string]any{
		"Cmd":       []string{`read line; echo "run: $line"; exit ${#line}`},
		"OpenStdin": true, "AttachStdin": true, "StdinOnce": true,
	})
	run := func(input string) (stdout string, code int) {
		waiting := d.begin("POST", "/containers/"+id+"/wait?condition=next-exit")
		conn, r := d.upgrade("/containers/"+id+"/attach?stream=1&stdin=1&stdout=1&stderr=1", nil)
		d.ask("POST", "/containers/"+id+"/start", nil, nil)
		if _, err := io.WriteString(conn, input+"\n"); err != nil {
			t.Fatal(err)
		}
		if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}
		stdout, _ = (&output{t: t, r: r}).rest()
		return stdout, exitCodeOf(t, waiting)
	}
	for _, input := range []string{"one", "three"} {
		if stdout, code := run(input); stdout != "run: "+input+"\n" || code != len(input) {
			t.Errorf("a run given %q: %q, exit code %d", input, stdout, code)
		}
	}
}

// A container whose network was removed while it did not run does not
// start again, as docker's: a network made again under the name is
// another one.
func TestRestartOnARemovedNetworkIsRefused(t *testing.T) {
	d := serve(t)
	d.ask("POST", "/networks/create", map[string]any{"Name": "net"}, nil)
	id := d.create("member", map[string]any{"Cmd": []string{"true"}, "HostConfig": map[string]any{"NetworkMode": "net"}})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	d.wait(id)
	d.ask("DELETE", "/networks/net", nil, nil)
	d.ask("POST", "/networks/create", map[string]any{"Name": "net"}, nil)
	if status, answer := d.do("POST", "/containers/"+id+"/start", nil); status != http.StatusNotFound {
		t.Errorf("a restart on a removed network: status %d: %s", status, answer)
	}
}

// A wait for a container's removal tells the code of its last run,
// though the container was restarted after the wait began.
func TestWaitForRemovalTellsTheLastRun(t *testing.T) {
	d := serve(t)
	id := d.create("twice", map[string]any{"Cmd": []string{"[ -e /tmp/again ] && exit 7; touch /tmp/again; exit 3"}})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if code := d.wait(id); code != 3 {
		t.Fatalf("the first run: %d", code)
	}
	removal := d.begin("POST", "/containers/"+id+"/wait?condition=removed")
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if code := d.wait(id); code != 7 {
		t.Fatalf("the second run: %d", code)
	}
	d.ask("DELETE", "/containers/"+id, nil, nil)
	if code := exitCodeOf(t, removal); code != 7 {
		t.Errorf("the wait for the removal: %d, want the last run's 7", code)
	}
}

// As docker's, only a running container has a terminal to resize.
func TestResizeOfAContainerThatDoesNotRun(t *testing.T) {
	d := serve(t)
	id := d.create("still", map[string]any{"Tty": true, "Cmd": []string{"true"}})
	if status, _ := d.do("POST", "/containers/"+id+"/resize?h=40&w=100", nil); status != http.StatusConflict {
		t.Errorf("a resize of a container not started: status %d", status)
	}
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	d.wait(id)
	if status, _ := d.do("POST", "/containers/"+id+"/resize?h=40&w=100", nil); status != http.StatusConflict {
		t.Errorf("a resize of a container that ended: status %d", status)
	}
}

// As docker's, a container removed when it ends is removed when it
// cannot start, too: here, because its port is another program's.
func TestAutoRemovedContainerThatCannotStartIsRemoved(t *testing.T) {
	d := serve(t)
	taken, err := net.Listen("tcp", "127.0.0.1:"+freeHostPort(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := taken.Close(); err != nil {
			t.Error(err)
		}
	})
	_, port, err := net.SplitHostPort(taken.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	id := d.create("doomed", map[string]any{"Cmd": []string{"true"}, "HostConfig": map[string]any{
		"AutoRemove":   true,
		"PortBindings": map[string]any{"80/tcp": []map[string]string{{"HostIp": "127.0.0.1", "HostPort": port}}},
	}})
	if status, _ := d.do("POST", "/containers/"+id+"/start", nil); status != http.StatusInternalServerError {
		t.Errorf("a start on a port that is taken: status %d", status)
	}
	if status, _ := d.do("GET", "/containers/"+id+"/json", nil); status != http.StatusNotFound {
		t.Errorf("the container after its start failed: status %d", status)
	}
}

// A wait for the next exit of a container that runs is for the end of
// the run in progress, as docker's.
func TestWaitForTheNextExitOfARunningContainer(t *testing.T) {
	d := serve(t)
	id := d.create("running", map[string]any{"Cmd": []string{"echo ready; read line; exit 9"}, "OpenStdin": true})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	d.follow(id).until("ready")
	waiting := d.begin("POST", "/containers/"+id+"/wait?condition=next-exit")
	conn, _ := d.upgrade("/containers/"+id+"/attach?stream=1&stdin=1", nil)
	if _, err := io.WriteString(conn, "go on\n"); err != nil {
		t.Fatal(err)
	}
	if code := exitCodeOf(t, waiting); code != 9 {
		t.Errorf("the next exit of a running container: %d, want 9", code)
	}
}

// A client attached before the start of a container removed when it
// ends gets its output, however soon it ends and goes: docker run --rm
// of a container whose files were copied in before its start.
func TestAttachedClientGetsTheOutputOfAContainerThatEndsAtOnce(t *testing.T) {
	d := serve(t)
	id := d.create("brief", map[string]any{"Cmd": []string{"echo brief"}, "HostConfig": map[string]any{"AutoRemove": true}})
	// A copy boots the machine, so that the start is quick.
	request, err := http.NewRequest("HEAD", d.url+"/containers/"+id+"/archive?path=/etc/passwd", nil)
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
	_, r := d.upgrade("/containers/"+id+"/attach?stream=1&stdout=1&stderr=1", nil)
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	if stdout, _ := (&output{t: t, r: r}).rest(); stdout != "brief\n" {
		t.Errorf("the output of a container that ended and went at once: %q", stdout)
	}
}

// A restart stops a container that runs, as stop does, and starts it
// again.
func TestRestartStopsAndStartsAgain(t *testing.T) {
	d := serve(t)
	id := d.create("again", map[string]any{"Cmd": []string{"trap 'exit 0' TERM; echo run; while :; do sleep 1; done"}})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	followed := d.follow(id)
	followed.until("run")
	d.ask("POST", "/containers/"+id+"/restart?t=30", nil, nil)
	if got := d.state(id); got.Status != "running" {
		t.Errorf("the container after a restart: %+v", got)
	}
	// The second run's output follows the first's.
	d.follow(id).until("run\nrun\n")
	d.ask("POST", "/containers/"+id+"/kill", nil, nil)
}

// A restart keeps a container that is removed when it ends, as
// docker's does: the restart is no end of it.
func TestRestartKeepsAnAutoRemovedContainer(t *testing.T) {
	d := serve(t)
	id := d.create("kept", map[string]any{"Cmd": []string{"trap 'exit 0' TERM; echo run; while :; do sleep 1; done"}, "HostConfig": map[string]any{"AutoRemove": true}})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	d.follow(id).until("run")
	d.ask("POST", "/containers/"+id+"/restart?t=30", nil, nil)
	if got := d.state(id); got.Status != "running" {
		t.Errorf("an auto-removed container after a restart: %+v", got)
	}
	d.ask("POST", "/containers/"+id+"/kill", nil, nil)
}

// A client attached to a run follows that run to its end, not on into
// a restart's: its stream ends with the stop.
func TestAttachEndsWithTheRunARestartStops(t *testing.T) {
	d := serve(t)
	id := d.create("restarted", map[string]any{"Cmd": []string{"trap 'exit 0' TERM; echo run; while :; do sleep 1; done"}})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	d.follow(id).until("run")
	conn, r := d.upgrade("/containers/"+id+"/attach?stream=1&stdout=1", nil)
	d.ask("POST", "/containers/"+id+"/restart?t=30", nil, nil)
	// A stream that went on into the next run would not end: the
	// deadline makes that a failure, not a wait for the test's timeout.
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if stdout, _ := (&output{t: t, r: r}).rest(); stdout != "" {
		t.Errorf("an attach after its run ended: %q", stdout)
	}
	d.ask("POST", "/containers/"+id+"/kill", nil, nil)
}

// A bind's options are docker's: a comma list, of which ro makes it
// read-only and the others change nothing on a machine.
func TestBindOptionsAreDockers(t *testing.T) {
	d := serve(t)
	dir := t.TempDir()
	for options, want := range map[string]string{"cached": "rw", "z": "rw", "ro,Z": "ro", "rw,rprivate": "rw"} {
		id := d.create("", map[string]any{
			"Cmd":        []string{"touch /data/f 2>/dev/null && echo rw || echo ro"},
			"HostConfig": map[string]any{"Binds": []string{dir + ":/data:" + options}},
		})
		d.ask("POST", "/containers/"+id+"/start", nil, nil)
		d.wait(id)
		if stdout, _ := d.logs(id); stdout != want+"\n" {
			t.Errorf("a bind with %s: %q, want %s", options, stdout, want)
		}
	}
	if status, _ := d.do("POST", "/containers/create", map[string]any{"Image": d.image, "HostConfig": map[string]any{"Binds": []string{dir + ":/data:nosuch"}}}); status != http.StatusBadRequest {
		t.Errorf("a bind with an option that is none of docker's: status %d", status)
	}
}

// freeHostPort is a TCP port of the loopback that is free. A port of
// 30000 to 31999 is no listener's of port 0 (those are given from 32768
// up on Linux and 49152 up on macOS), and no other package's tests take
// one of them.
func freeHostPort(t *testing.T) string {
	t.Helper()
	for port := 30000 + rand.IntN(2000); ; port = 30000 + (port-30000+1)%2000 {
		l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			continue
		}
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		return strconv.Itoa(port)
	}
}

// As docker's, a container that does not run holds no port of the host:
// another container publishes the port after its stop.
func TestStoppedContainerGivesItsPortsBack(t *testing.T) {
	d := serve(t)
	port := freeHostPort(t)
	config := func() map[string]any {
		return map[string]any{
			"Cmd":        []string{"while :; do sleep 1; done"},
			"HostConfig": map[string]any{"PortBindings": map[string]any{"80/tcp": []map[string]string{{"HostIp": "127.0.0.1", "HostPort": port}}}},
		}
	}
	first := d.create("first", config())
	d.ask("POST", "/containers/"+first+"/start", nil, nil)
	d.ask("POST", "/containers/"+first+"/stop?t=0", nil, nil)
	second := d.create("second", config())
	if status, answer := d.do("POST", "/containers/"+second+"/start", nil); status != http.StatusNoContent {
		t.Errorf("a start on the port of a stopped container: status %d: %s", status, answer)
	}
	d.ask("POST", "/containers/"+second+"/kill", nil, nil)
}

// As docker's, the logs of a container that never started are not
// followed, and a wait's condition is one of docker's.
func TestLogsOfACreatedContainerAndWaitConditions(t *testing.T) {
	d := serve(t)
	id := d.create("created", map[string]any{"Cmd": []string{"echo hello"}})
	status, answer := d.do("GET", "/containers/"+id+"/logs?follow=1&stdout=1", nil)
	if status != http.StatusOK || len(answer) != 0 {
		t.Errorf("the followed logs of a created container: status %d: %q", status, answer)
	}
	if status, answer := d.do("POST", "/containers/"+id+"/wait?condition=sometime", nil); status != http.StatusBadRequest {
		t.Errorf("a wait of no known condition: status %d: %s", status, answer)
	}
}

// A wait that began before a restart answers with the end of the run
// the restart stopped, every such wait, as docker's.
func TestWaitsAnswerTheRunARestartStops(t *testing.T) {
	d := serve(t)
	id := d.create("restarted", map[string]any{"Cmd": []string{"trap 'exit 7' TERM; echo run; while :; do sleep 1; done"}})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	d.follow(id).until("run")
	ending := d.begin("POST", "/containers/"+id+"/wait")
	next := d.begin("POST", "/containers/"+id+"/wait?condition=next-exit")
	d.ask("POST", "/containers/"+id+"/restart?t=30", nil, nil)
	for name, waiting := range map[string]*http.Response{"not-running": ending, "next-exit": next} {
		if code := exitCodeOf(t, waiting); code != 7 {
			t.Errorf("the %s wait across a restart: %d, want the stopped run's 7", name, code)
		}
	}
	d.ask("POST", "/containers/"+id+"/kill", nil, nil)
}

// As docker's, a container on the network none has no network, where
// one on the default network reaches out.
func TestContainerOnTheNetworkNoneHasNone(t *testing.T) {
	d := serveOn(t, nil)
	for mode, want := range map[string]string{"": "eth0 lo", "none": "lo"} {
		id := d.create("", map[string]any{"Cmd": []string{"echo $(ls /sys/class/net)"}, "HostConfig": map[string]any{"NetworkMode": mode}})
		d.ask("POST", "/containers/"+id+"/start", nil, nil)
		d.wait(id)
		if stdout, _ := d.logs(id); stdout != want+"\n" {
			t.Errorf("the network devices of a container on %q: %q, want %q", mode, stdout, want)
		}
	}
	if status, _ := d.do("POST", "/containers/create", map[string]any{"Image": d.image, "HostConfig": map[string]any{
		"PortBindings": map[string]any{"80/tcp": []map[string]string{{"HostPort": "eighty"}}},
	}}); status != http.StatusBadRequest {
		t.Errorf("a host port that is no port: status %d", status)
	}
}

// archivedSize is the size of a file of a container, as docker cp gives
// it.
func archivedSize(t *testing.T, d *daemon, id, path string) int64 {
	t.Helper()
	status, answer := d.do("GET", "/containers/"+id+"/archive?path="+path, nil)
	if status != http.StatusOK {
		t.Fatalf("the archive of %s: status %d: %s", path, status, answer)
	}
	header, err := tar.NewReader(bytes.NewReader(answer)).Next()
	if err != nil {
		t.Fatal(err)
	}
	return header.Size
}

// As docker's, the end of a container's first process ends its other
// processes: a program it left running stops with it.
func TestStopEndsTheProgramsAContainerLeftRunning(t *testing.T) {
	d := serve(t)
	id := d.create("parent", map[string]any{"Cmd": []string{"(while :; do echo x >> /tmp/alive; sleep 0.2; done) & echo run; while :; do sleep 1; done"}})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	d.follow(id).until("run")
	d.ask("POST", "/containers/"+id+"/stop?t=0", nil, nil)
	before := archivedSize(t, d, id, "/tmp/alive")
	time.Sleep(time.Second)
	if after := archivedSize(t, d, id, "/tmp/alive"); after != before {
		t.Errorf("a program the container left grew its file from %d to %d bytes after the stop", before, after)
	}
}

// HostConfig.Mounts (docker run --mount) of the type bind are served as
// Binds are; the other types, and a source that is not there, are
// refused when the container is made, as docker's.
func TestMountsOfTypeBind(t *testing.T) {
	d := serve(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("mounted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	id := d.create("mounted", map[string]any{
		"Cmd":        []string{"cat /mnt/f; touch /mnt/g 2>/dev/null && echo rw || echo ro"},
		"HostConfig": map[string]any{"Mounts": []map[string]any{{"Type": "bind", "Source": dir, "Target": "/mnt", "ReadOnly": true}}},
	})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	d.wait(id)
	if stdout, _ := d.logs(id); stdout != "mounted\nro\n" {
		t.Errorf("a read-only bind mount: %q", stdout)
	}
	for name, mount := range map[string]map[string]any{
		"a volume":           {"Type": "volume", "Source": "data", "Target": "/data"},
		"a source not there": {"Type": "bind", "Source": filepath.Join(dir, "missing"), "Target": "/data"},
		"a relative target":  {"Type": "bind", "Source": dir, "Target": "data"},
	} {
		if status, answer := d.do("POST", "/containers/create", map[string]any{"Image": d.image, "HostConfig": map[string]any{"Mounts": []map[string]any{mount}}}); status != http.StatusBadRequest {
			t.Errorf("%s: status %d: %s", name, status, answer)
		}
	}
}

// As docker's, an exec runs once: a second start is refused.
func TestExecRunsOnce(t *testing.T) {
	d := serve(t)
	id := d.running("execs")
	exec := d.execCreated(id, map[string]any{"Cmd": []string{"true"}})
	d.ask("POST", "/exec/"+exec+"/start", map[string]any{"Detach": true}, nil)
	if status, answer := d.do("POST", "/exec/"+exec+"/start", map[string]any{"Detach": true}); status != http.StatusConflict {
		t.Errorf("a second start of an exec: status %d: %s", status, answer)
	}
	d.ask("DELETE", "/containers/"+id+"?force=1", nil, nil)
}

// A client attached before a start that fails is let go, its stream
// ended: there is no run to follow.
func TestAttachBeforeAFailedStartEnds(t *testing.T) {
	d := serve(t)
	taken, err := net.Listen("tcp", "127.0.0.1:"+freeHostPort(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := taken.Close(); err != nil {
			t.Error(err)
		}
	})
	_, port, err := net.SplitHostPort(taken.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	id := d.create("unlucky", map[string]any{"Cmd": []string{"true"}, "HostConfig": map[string]any{
		"PortBindings": map[string]any{"80/tcp": []map[string]string{{"HostIp": "127.0.0.1", "HostPort": port}}},
	}})
	conn, r := d.upgrade("/containers/"+id+"/attach?stream=1&stdout=1", nil)
	if status, _ := d.do("POST", "/containers/"+id+"/start", nil); status != http.StatusInternalServerError {
		t.Fatalf("a start on a port that is taken: status %d", status)
	}
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if stdout, _ := (&output{t: t, r: r}).rest(); stdout != "" {
		t.Errorf("the attach of a start that failed: %q", stdout)
	}
}

// pathStatOf is the description the API gives of a path of a container
// (the X-Docker-Container-Path-Stat of a HEAD), with the answer's status.
func pathStatOf(t *testing.T, d *daemon, id, path string) (int, map[string]any) {
	t.Helper()
	request, err := http.NewRequest("HEAD", d.url+"/containers/"+id+"/archive?path="+path, nil)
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
		return response.StatusCode, nil
	}
	raw, err := base64.StdEncoding.DecodeString(response.Header.Get("X-Docker-Container-Path-Stat"))
	if err != nil {
		t.Fatal(err)
	}
	var stat map[string]any
	if err := json.Unmarshal(raw, &stat); err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, stat
}

// As docker's, a path's description tells a directory from a file and
// a link from both (docker cp reads it to decide where a copy goes),
// and a path that is not there is not found.
func TestPathStatTellsWhatThePathIs(t *testing.T) {
	d := serve(t)
	id := d.running("described")
	if _, stderr, code := d.exec(id, "sh", "-c", "busybox mkdir -p /tmp/dir && printf abc > /tmp/dir/file && busybox ln -s file /tmp/dir/link && busybox ln -s link /tmp/dir/chain && busybox ln -s /tmp/dir/chain /tmp/absolute && busybox ln -s ../dir/./link /tmp/dir/up && busybox ln -s loop /tmp/loop && busybox ln -s dir /tmp/dirlink"); code != 0 {
		t.Fatalf("the files: exit code %d: %s", code, stderr)
	}
	for path, want := range map[string]struct {
		mode   fs.FileMode
		size   float64
		target string
		name   string
	}{
		"/tmp/dir":      {fs.ModeDir, -1, "", "dir"},
		"/tmp/dir/file": {0, 3, "", "file"},
		// A link's target is where it leads, as docker's: every link on
		// the way followed.
		"/tmp/dir/link":  {fs.ModeSymlink, -1, "/tmp/dir/file", "link"},
		"/tmp/dir/chain": {fs.ModeSymlink, -1, "/tmp/dir/file", "chain"},
		"/tmp/absolute":  {fs.ModeSymlink, -1, "/tmp/dir/file", "absolute"},
		"/tmp/dir/up":    {fs.ModeSymlink, -1, "/tmp/dir/file", "up"},
		"/tmp/dirlink":   {fs.ModeSymlink, -1, "/tmp/dir", "dirlink"},
		// As docker's: a path that ends in "/" or "/." is the directory
		// it leads to, and one that ends in "/." is named ".".
		"/tmp/dirlink/":  {fs.ModeDir, -1, "", "dirlink"},
		"/tmp/dirlink/.": {fs.ModeDir, -1, "", "."},
		"/tmp/dir/.":     {fs.ModeDir, -1, "", "."},
	} {
		status, stat := pathStatOf(t, d, id, path)
		if status != http.StatusOK {
			t.Errorf("%s: status %d", path, status)
			continue
		}
		mode := fs.FileMode(uint32(stat["mode"].(float64)))
		if mode.Type() != want.mode || (want.size >= 0 && stat["size"] != want.size) || stat["linkTarget"] != want.target || stat["name"] != want.name {
			t.Errorf("%s: %v, want a mode of type %v", path, stat, want.mode)
		}
	}
	if status, _ := pathStatOf(t, d, id, "/tmp/dir/file/"); status != http.StatusInternalServerError {
		t.Errorf("a file's path that ends in /: status %d", status)
	}
	if status, _ := pathStatOf(t, d, id, "/tmp/loop"); status != http.StatusInternalServerError {
		t.Errorf("a link that leads to itself: status %d", status)
	}
	if status, _ := pathStatOf(t, d, id, "/no/such/path"); status != http.StatusNotFound {
		t.Errorf("a path that is not there: status %d", status)
	}
	if status, answer := d.do("GET", "/containers/"+id+"/archive?path=/no/such/path", nil); status != http.StatusNotFound {
		t.Errorf("the archive of a path that is not there: status %d: %s", status, answer)
	}
	d.ask("DELETE", "/containers/"+id+"?force=1", nil, nil)
}

// As docker's, a container's network aliases are names its fellow
// containers find it by (compose's service names among them), and
// inspect shows them.
func TestNetworkAliasesNameAContainer(t *testing.T) {
	d := serve(t)
	d.ask("POST", "/networks/create", map[string]any{"Name": "proj_default"}, nil)
	server := d.create("proj-db-1", map[string]any{
		"Cmd":              []string{`exec nc -lk -p 9000 -e sh -c 'read line; echo "db heard: $line"'`},
		"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{"proj_default": map[string]any{"Aliases": []string{"db", "proj-db-1"}}}},
	})
	d.ask("POST", "/containers/"+server+"/start", nil, nil)
	client := d.create("proj-app-1", map[string]any{
		"Cmd":              []string{`while ! echo "from $(hostname)" | nc -w 2 db 9000; do sleep 0.1; done`},
		"HostConfig":       map[string]any{"NetworkMode": "proj_default"},
		"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{"proj_default": map[string]any{"Aliases": []string{"app"}}}},
	})
	d.ask("POST", "/containers/"+client+"/start", nil, nil)
	if _, answer := d.do("POST", "/containers/"+client+"/wait", nil); !strings.Contains(string(answer), `"StatusCode":0`) {
		t.Errorf("the client's end: %s", answer)
	}
	if stdout, stderr := d.logs(client); stdout != "db heard: from proj-app-1\n" {
		t.Errorf("what the client heard: %q, %q", stdout, stderr)
	}
	var inspected struct {
		NetworkSettings struct {
			Networks map[string]struct {
				Aliases  []string
				DNSNames []string
			}
		}
	}
	d.ask("GET", "/containers/"+server+"/json", nil, &inspected)
	endpoint := inspected.NetworkSettings.Networks["proj_default"]
	if !slices.Equal(endpoint.Aliases, []string{"db", "proj-db-1"}) || !slices.Equal(endpoint.DNSNames, []string{"proj-db-1", "db"}) {
		t.Errorf("the endpoint inspect shows: %+v", endpoint)
	}

	// As docker's, a container is found on its network while it runs:
	// not when it was only made (here booted for a copy), nor once it
	// has stopped.
	cache := d.create("proj-cache-1", map[string]any{
		"Cmd":              []string{"sleep 1000"},
		"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{"proj_default": map[string]any{"Aliases": []string{"cache"}}}},
	})
	if status, _ := d.do("GET", "/containers/"+cache+"/archive?path=/etc/hostname", nil); status != http.StatusOK {
		t.Fatalf("a copy out of a container that was only made: status %d", status)
	}
	resolves := func(name string) bool {
		_, _, code := d.exec(server, "sh", "-c", "busybox nslookup "+name)
		return code == 0
	}
	if resolves("cache") || resolves("proj-cache-1") {
		t.Error("a container that was only made is found on its network")
	}
	d.ask("POST", "/containers/"+cache+"/start", nil, nil)
	if !resolves("cache") || !resolves("proj-cache-1") {
		t.Error("a running container is not found on its network")
	}
	d.ask("POST", "/containers/"+cache+"/stop?t=0", nil, nil)
	if resolves("cache") || resolves("proj-cache-1") {
		t.Error("a container that stopped is found on its network")
	}
	d.ask("POST", "/containers/"+cache+"/start", nil, nil)
	if !resolves("cache") {
		t.Error("a container started again is not found on its network")
	}
	for _, id := range []string{cache, server} {
		d.ask("DELETE", "/containers/"+id+"?force=1", nil, nil)
	}
}

// As docker's, a container named as compose names those of a project
// in a directory with "_" in its name runs on its network.
func TestContainerWithUnderscoreRunsOnANetwork(t *testing.T) {
	d := serve(t)
	d.ask("POST", "/networks/create", map[string]any{"Name": "my_app_default"}, nil)
	id := d.create("my_app-web-1", map[string]any{
		"Cmd":        []string{"busybox nslookup my_app-web-1 > /dev/null"},
		"HostConfig": map[string]any{"NetworkMode": "my_app_default"},
	})
	if status, answer := d.do("POST", "/containers/"+id+"/start", nil); status != http.StatusNoContent {
		t.Fatalf("the start: status %d: %s", status, answer)
	}
	if _, answer := d.do("POST", "/containers/"+id+"/wait", nil); !strings.Contains(string(answer), `"StatusCode":0`) {
		t.Errorf("the container's end: %s", answer)
	}
	d.ask("DELETE", "/containers/"+id, nil, nil)
}

// An exec's resize that comes while the exec starts waits for its
// start, as docker's does: it is never a failure of the server.
func TestExecResizeDuringItsStart(t *testing.T) {
	d := serve(t)
	id := d.running("resized")
	for range 5 {
		var created struct{ Id string }
		d.ask("POST", "/containers/"+id+"/exec", map[string]any{"Cmd": []string{"sleep", "1000"}, "Tty": true}, &created)
		started := make(chan int, 1)
		go func() {
			status, _ := d.do("POST", "/exec/"+created.Id+"/start", map[string]any{"Detach": true})
			started <- status
		}()
	resize:
		for {
			switch status, answer := d.do("POST", "/exec/"+created.Id+"/resize?h=10&w=20", nil); status {
			case http.StatusOK:
				break resize
			case http.StatusConflict:
			default:
				t.Fatalf("a resize while the exec starts: status %d: %s", status, answer)
			}
		}
		if status := <-started; status != http.StatusOK {
			t.Fatalf("the exec's start: status %d", status)
		}
	}
	d.ask("DELETE", "/containers/"+id+"?force=1", nil, nil)
}

// As docker's, a container removed when it ends does not start again
// in the while before its removal: a start then is refused, never run.
func TestAutoRemovedContainerDoesNotStartAgainBeforeItsRemoval(t *testing.T) {
	d := serve(t)
	for range 3 {
		id := d.create("", map[string]any{"Cmd": []string{"true"}, "HostConfig": map[string]any{"AutoRemove": true}})
		d.ask("POST", "/containers/"+id+"/start", nil, nil)
		for {
			status, answer := d.do("POST", "/containers/"+id+"/start", nil)
			if status == http.StatusNotFound {
				break
			}
			if status != http.StatusNotModified && status != http.StatusConflict {
				t.Fatalf("a start of a container that ends to be removed: status %d: %s", status, answer)
			}
			// Nor is it removed a second time: its removal is on its way.
			status, answer = d.do("DELETE", "/containers/"+id, nil)
			if status == http.StatusNotFound {
				break
			}
			if status != http.StatusConflict {
				t.Fatalf("a removal of a container that ends to be removed: status %d: %s", status, answer)
			}
		}
	}
}

// As docker's, a network is removed only when no container runs on it,
// whichever of a start and the removal comes first.
func TestNetworkRemovalAndAStartDoNotBothSucceed(t *testing.T) {
	d := serve(t)
	for range 5 {
		var network struct{ Id string }
		d.ask("POST", "/networks/create", map[string]any{"Name": "contested"}, &network)
		id := d.create("", map[string]any{"Cmd": []string{"sleep 1000"}, "HostConfig": map[string]any{"NetworkMode": "contested"}})
		started := make(chan int, 1)
		go func() {
			status, _ := d.do("POST", "/containers/"+id+"/start", nil)
			started <- status
		}()
		removal, _ := d.do("DELETE", "/networks/"+network.Id, nil)
		start := <-started
		if removal == http.StatusNoContent && start == http.StatusNoContent {
			t.Fatal("the network was removed and a container started on it")
		}
		d.ask("DELETE", "/containers/"+id+"?force=1", nil, nil)
		if removal != http.StatusNoContent {
			d.ask("DELETE", "/networks/"+network.Id, nil, nil)
		}
	}
}

// As docker's, the end of a container's run ends its execs: one that
// starts as the run ends is ended with it, or is refused.
func TestExecStartedAsARunEndsDoesNotOutliveIt(t *testing.T) {
	d := serve(t)
	id := d.create("", map[string]any{"Cmd": []string{"sleep 0.3"}})
	d.ask("POST", "/containers/"+id+"/start", nil, nil)
	var execs []string
	for {
		// The run may end between any two requests: a refusal ends the
		// loop.
		status, answer := d.do("POST", "/containers/"+id+"/exec", map[string]any{"Cmd": []string{"sleep", "1000"}})
		if status != http.StatusCreated {
			break
		}
		var created struct{ Id string }
		if err := json.Unmarshal(answer, &created); err != nil {
			t.Fatal(err)
		}
		if status, _ := d.do("POST", "/exec/"+created.Id+"/start", map[string]any{"Detach": true}); status != http.StatusOK {
			break
		}
		execs = append(execs, created.Id)
	}
	if _, answer := d.do("POST", "/containers/"+id+"/wait", nil); !strings.Contains(string(answer), `"StatusCode":0`) {
		t.Fatalf("the container's end: %s", answer)
	}
	deadline := time.Now().Add(time.Minute)
	for _, e := range execs {
		for {
			var state struct{ Running bool }
			d.ask("GET", "/exec/"+e+"/json", nil, &state)
			if !state.Running {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("exec %s runs after its container's end", e)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	d.ask("DELETE", "/containers/"+id, nil, nil)
}

// As docker's, a running container that is removed is killed: a wait
// for its removal answers with the exit code of a killed program.
func TestRemovedRunningContainerEndsKilled(t *testing.T) {
	d := serve(t)
	id := d.running("removed-running")
	// The wait is in place once its answer has begun.
	waited := d.begin("POST", "/containers/"+id+"/wait?condition=removed")
	d.ask("DELETE", "/containers/"+id+"?force=1", nil, nil)
	if code := exitCodeOf(t, waited); code != 137 {
		t.Errorf("the exit code of a removed running container: %d, want 137", code)
	}
}
