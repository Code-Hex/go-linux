# go-linux

[![PkgGoDev](https://pkg.go.dev/badge/github.com/goccy/go-linux)](https://pkg.go.dev/github.com/goccy/go-linux)
[![CI](https://github.com/goccy/go-linux/actions/workflows/ci.yml/badge.svg)](https://github.com/goccy/go-linux/actions/workflows/ci.yml)

A Linux machine inside a Go process: a real Linux kernel, translated to
Go, that boots in 23 milliseconds on memory of its own and reaches
nothing of the host but what its `Config` gives it. No daemon, no root,
no hypervisor, no cgo.

The kernel is [unkernel](https://github.com/pithings/unkernel)'s (Linux
with an emulated 64-bit ARM processor, as WebAssembly), translated to Go
by [wasm2go](https://github.com/goccy/wasm2go). Programs of the guest
are ordinary Linux programs for arm64.

## Features

- **A real Linux kernel in your process.** A library call starts a
  machine: pure Go, no cgo, no daemon, no root, no KVM or hypervisor, on
  macOS and on Linux. Each machine has its own kernel, processes, file
  systems and network stack.
- **Any container as one pure-Go binary.** An OCI image, written to one
  file by `golinux save` and embedded with `//go:embed`, runs from the
  program's own binary (`oci.Read`): the kernel and the container ship
  as a single file built with `CGO_ENABLED=0`, and nothing is installed
  or downloaded where it runs.
- **Secure by default.** A machine's zero `Config` reaches nothing of the
  host. Every file system, network destination, host program and limit
  is granted from Go: network rules are judged on the host for each
  connection, a name resolves only when a rule allows it, a host
  directory cannot be left through `..` or a symbolic link, and the
  guest's memory is confined to a guarded reservation of its own.
- **Fast to start.** 23 ms from `linux.New` to the result of the first
  program, 50 ms on an OCI image; a snapshot of a running machine
  restores in 2 to 3 ms, and a PostgreSQL restored from one takes
  connections 46 ms later.
- **JIT.** An opt-in JIT compiles the guest's hot code to native code on
  arm64 hosts (a shell loop 2.1 times as fast, `sha256sum` 6 times), and
  proves each
  compiled function on its machine code to keep its memory accesses in
  the guest's memory and its branches in its code before it runs.
- **Docker compatible.** OCI images from any registry or from `docker
  save`, a docker-like API in Go, a `golinux run` command, and the Docker
  Engine API served in your own process, so the `docker` command and
  libraries like testcontainers-go run their containers as machines.
- **Networks by name.** Machines on a `linux.Network`, and servers of
  your own process, reach each other by name as docker compose services
  do; `Publish` makes a guest port a host port.
- **Go functions as Linux programs.** A `linux.Program` is a Go function
  of the host that runs as a process of the guest, at the host's speed.
- **Files and snapshots from Go.** The machine's files as an `io/fs.FS`
  that can also write, tar archives in and out, and snapshots of a
  running machine, every process included.

## Compared with other ways to run containers

| | go-linux | Docker | gVisor | Firecracker |
| --- | --- | --- | --- | --- |
| What runs it | a library, in your Go process | a daemon (dockerd, containerd) | an OCI runtime (`runsc`) under Docker or containerd | a virtual machine monitor, one process per microVM |
| What the host needs | nothing but the program: no cgo, root, daemon or KVM | the daemon, root or a rootless setup | Linux; ptrace, seccomp or KVM | Linux with KVM |
| Host systems | macOS, Linux; amd64 and arm64 | Linux (macOS and Windows through a Linux VM) | Linux | Linux |
| Kernel of the workload | its own Linux, in the process | the host's | gVisor's own, a reimplementation of Linux's system calls in user space | its own Linux, in a VM |
| Isolation | a machine of its own; nothing of the host but what the `Config` grants | namespaces, cgroups, seccomp | system calls answered by a user-space kernel | hardware virtualization |
| Workload's processor | emulated arm64, on any host's processor (JIT opt-in on arm64 hosts) | native | native | native |
| Images | OCI, linux/arm64 | OCI | OCI | a root file system image |
| One self-contained binary | yes, with the image embedded | no | no | no |

The price of go-linux is speed: the guest's processor is emulated, so
programs compute many times slower than on the host (see Speed).
Starting is fast; computing is not.

## Synopsis

```go
package main

import (
	"context"
	"fmt"
	"log"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/oci"
)

func main() {
	ctx := context.Background()

	// A machine with nothing of the host.
	vm, err := linux.New(linux.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer vm.Close()
	res, err := vm.Exec(ctx, "sh", "-c", "uname -sm && echo hello")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(res.Stdout) // "Linux aarch64\nhello\n"

	// A machine on an OCI image, running its own program, with its
	// port published to the host.
	image, err := oci.Pull(ctx, "redis:7-alpine", oci.Options{})
	if err != nil {
		log.Fatal(err)
	}
	defer image.Close()
	redis, err := linux.New(linux.Config{Image: image})
	if err != nil {
		log.Fatal(err)
	}
	defer redis.Close()
	if err := redis.Entrypoint().Start(ctx); err != nil {
		log.Fatal(err)
	}
	if err := redis.WaitFor(ctx, "tcp", "127.0.0.1:6379"); err != nil {
		log.Fatal(err)
	}
	port, err := redis.Publish("tcp", "127.0.0.1:0", "127.0.0.1:6379")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("redis at", port.Addr())
}
```

## OCI images

`oci.Pull` takes a reference as `docker pull` does (see the Synopsis);
`oci.Load` takes an archive of `docker save` or an OCI image layout. An
image is converted once, into one read-only file of a cache directory
that every machine on it shares; a machine's changes stay in its own
memory.

### One binary with the container in it

`golinux save` (or `oci.Image.WriteTo`) writes a converted image to one
file, and `oci.Read` makes the image of that file's bytes again, with
nothing converted and no cache. Embedded with `//go:embed`, the image
ships inside the program:

```sh
golinux save -o alpine.img alpine:3.22
```

```go
//go:embed alpine.img
var alpine []byte

func main() {
	image, err := oci.Read(bytes.NewReader(alpine))
	if err != nil {
		log.Fatal(err)
	}
	vm, err := linux.New(linux.Config{Image: image})
	if err != nil {
		log.Fatal(err)
	}
	defer vm.Close()
	res, err := vm.Exec(context.Background(), "cat", "/etc/alpine-release")
	// res.Stdout == "3.22.8\n"
}
```

Built with `CGO_ENABLED=0`, this program is one 75 MB file (the kernel
and an 8.6 MB image) that gives its first result 59 ms after it starts,
on any macOS or Linux machine of its architecture, with nothing
installed. A file `WriteTo` wrote is read by the version of go-linux
that wrote it: another version that converts images another way refuses
it, and the image is saved again.

### docker's commands in go-linux

| docker | go-linux |
| --- | --- |
| `docker pull`, `docker load` | `oci.Pull`, `oci.Load` |
| `docker images`, `docker rmi` | `oci.List`, `oci.Remove` |
| `docker run IMAGE` | `linux.New(linux.Config{Image: image})`, then `vm.Entrypoint().Start(ctx)` |
| `docker run IMAGE CMD...` | `vm.Entrypoint(args...)` |
| `docker exec` | `vm.Exec`, `vm.Command` |
| `-e`, `-w`, `-u` | `Config.Process` (`Env`, `WorkDir`, `User`), or the same fields of a `Cmd` |
| `-p HOST:PORT` | `vm.Publish("tcp", host, guest)` (`"udp"` too) |
| `-v HOST:PATH` | `Config.Mounts` (`linux.OpenHostDir`, or any `io/fs.FS`) |
| `--network`, `--name`, `--network-alias` | `linux.Network`, `NetworkConfig.Name`, `NetworkConfig.Aliases` |
| `--memory` | `Limits.MemoryBytes` |
| `--init` | always: a small init is the first process |
| `-t` | `Cmd.Terminal`, `Cmd.Resize` |
| `docker cp` | `vm.CopyTo`, `vm.CopyFrom` (tar archives), or `vm.FS`: the machine's files as an `io/fs.FS` |
| `docker logs` | `Cmd.Stdout`, `Cmd.Stderr` |
| `docker stop` | `Cmd.Stop(ctx)` (the image's stop signal, then a kill) |
| health check | `vm.WaitHealthy(ctx)` |
| `docker commit`, checkpoint | `vm.Snapshot`, `linux.Restore` |

Several machines on one `linux.Network` reach each other by name:

```go
var backend linux.Network
db, err := linux.New(linux.Config{Image: postgres,
	Process: linux.ProcessConfig{Env: []string{"POSTGRES_PASSWORD=secret"}},
	Network: linux.NetworkConfig{Join: &backend, Name: "db"}})
app, err := linux.New(linux.Config{Image: application,
	Network: linux.NetworkConfig{Join: &backend, Name: "app"}})
// A program of app connects to db:5432.
```

Servers of the test's own process join a network the same way, as
docker compose's services do: the machines find them by name, and the
process finds the machines by theirs, with no socket of the host.

```go
api, err := backend.Listen("tcp", "api:8080")   // a net.Listener
go http.Serve(api, fakeAPI)                       // app's programs reach http://api:8080/
conn, err := backend.Dial(ctx, "tcp", "db:5432")  // the test reaches db by name
```

What does not work as with docker:

- Images have to have a **linux/arm64** variant, whatever the host's
  processor: the kernel unkernel builds runs its programs on kwemu, a
  64-bit ARM processor emulated in the kernel. An image for amd64 only
  is refused (`oci.ErrPlatform`).
- The processor is emulated, so programs run many times slower than on
  the host (see Speed). Starting is fast; computing is not.
- The image's program is not process 1: an init is, as with
  `docker run --init`.
- There is no `docker build`.

### From the command line

`golinux` runs an image the way `docker run` does. Each
[release](https://github.com/goccy/go-linux/releases) has it built for
macOS and Linux on amd64 and arm64 (archives, and deb, rpm and apk
packages), with the licenses and notices of what it carries
([THIRD-PARTY.md](THIRD-PARTY.md)); or
`go install github.com/goccy/go-linux/cmd/golinux@latest`.
`golinux version` tells which it is.

```sh
golinux run -t alpine:3.22                      # a shell of the image
golinux run -e GREETING=hi alpine:3.22 sh -c 'echo "$GREETING from $(cat /etc/alpine-release)"'
golinux run -p 6379:6379 redis:7-alpine
golinux run --allow example.com:80 alpine:3.22 wget -qO- http://example.com
golinux run -v "$PWD":/work -w /work python:3.13-alpine python3 script.py
golinux save -o redis.img redis:7-alpine          # one file for a program to embed (oci.Read)
```

The machine has no network unless `--allow` names what it may reach,
and a published port is on 127.0.0.1 unless the flag names another
address.

### With the docker command

`golinux dockerd` serves the Docker Engine API (package `engine`), so
that the `docker` command, and libraries that speak to a docker daemon,
run their containers as machines of that one process:

```sh
golinux dockerd -H tcp://127.0.0.1:2375 &
export DOCKER_HOST=tcp://127.0.0.1:2375
docker run --rm alpine:3.22 echo hello
docker run -d --name cache -p 6379:6379 redis:7-alpine
docker exec cache redis-cli ping
docker logs cache && docker stop cache && docker rm cache
```

A Go test whose library speaks to docker (testcontainers-go, for one)
needs no daemon at all: it serves the API in its own process.

```go
func TestMain(m *testing.M) {
	daemon, err := engine.Listen("127.0.0.1:0", engine.Options{})
	if err != nil {
		log.Fatal(err)
	}
	os.Setenv("DOCKER_HOST", daemon.Host())
	os.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true") // its cleanup container needs docker's own socket
	code := m.Run()
	daemon.Close()
	os.Exit(code)
}
```

Served are images (pull, list, inspect, remove), containers (run,
start, attach, wait, logs, inspect, list, stop, kill, remove), exec,
`docker cp`, and networks whose containers find each other by name
and by their aliases (docker compose's service names).
Building images, volumes and events are not.

## The Config

A `Config`'s zero value is a machine that can do nothing outside
itself. Each field gives it one thing:

| Field | What the machine gets |
| --- | --- |
| `Image` | its root file system: a distribution image, or an OCI image |
| `Mounts` | directories of the host, or `io/fs` file systems, at guest paths; read-only if asked |
| `Network` | what it may reach: `net.Allow("api.example.com").Port(443)`, `net.Deny(...)`, and `Permit`, a Go function for what no rule decides; nothing by default. `Connect` carries an allowed connection, to the host's network or to a server in the process |
| `Programs` | Go functions of the host that run as processes of the guest |
| `Process` | the environment, working directory and user of its programs |
| `Limits` | memory, a time limit and an output limit for `Exec`, the number of host programs at once |
| `CPU` | `JIT`: the guest's hot code compiled to native code (off by default; arm64 Linux and macOS) |
| `System` | how the guest's system boots: `RandomizeAddresses`, the processes' address space layout randomization (off by default) |

`Mounts`, `Network` and `Programs` are the only ways a machine reaches
outside itself, each as far as it is given. A host directory mount
keeps the guest inside the directory: no path leads out, not through
`..` and not through a symbolic link. The network rules are judged on
the host for every connection the guest makes; a name resolves for the
guest only if a rule allows it. Of the other fields, `Limits`,
`CPU.JIT` and `System.RandomizeAddresses` bear on security too: what the
machine may use, whether the host maps executable memory for the
guest's code, and how hard the guest's own programs are to attack.

## Programs of the host as processes of the guest

A `linux.Program` puts an executable file into the guest whose process
is run by a Go function of the host, at the host's speed. To the guest
it is an ordinary process, with a pid, a user, a working directory and
pipes; to the function, the guest is a `linux.Process`: its files (with
the permissions of the process's user), child processes, pipes and
connections.

```go
vm, err := linux.New(linux.Config{Programs: []linux.Program{{
	Path: "/usr/bin/upper",
	Run: func(ctx context.Context, p *linux.Process) int {
		input, _ := io.ReadAll(p.Stdin())
		p.Stdout().Write(bytes.ToUpper(input))
		return 0
	},
}}})
res, err := vm.Exec(ctx, "sh", "-c", "echo hello | upper")
```

This is how an interpreter that exists as Go code (a Perl, a Python)
runs for the guest without the emulated processor, while its files and
its permissions stay the guest's.

## The machine's files from Go

`vm.FS` is the machine's file system as its programs see it, as an
`io/fs.FS`, with `WriteFile`, `Mkdir`, `Remove`, `Rename` and the other
changes. What a program of the machine made is read in place, and what
the host writes is there for the next program: no archive, no shared
directory, no copy.

```go
fsys, err := vm.FS(ctx)
defer fsys.Close()
_, err = vm.Exec(ctx, "sh", "-c", "make report > /work/report.json")
report, err := fs.ReadFile(fsys, "work/report.json")
```

## Snapshots

`vm.Snapshot` saves a running machine, every process included, in a few
milliseconds, and `linux.Restore` continues it in a new machine, any
number of times. A snapshot is written to a file with `WriteTo` and
read back with `linux.ReadSnapshot`.

A server that takes seconds to initialize is initialized once: a
machine restored from the snapshot of a running PostgreSQL takes
connections 46 ms after `Restore`.

## Speed

Measured on an Apple M5 (arm64):

| | |
| --- | ---: |
| boot of the base system to the first program's result | 23 ms |
| boot on an OCI image to the first program's result | 50 ms |
| restore of a snapshot to the first program's result | 2 to 3 ms |
| one `Exec` | 0.9 ms (2.9 ms on an OCI image) |
| `redis:7-alpine` from `linux.New` to its first answer | about 160 ms |
| `postgres:17-alpine`, first start with `initdb` | about 8 s |

The guest's processor is emulated: a Perl program of the guest took 7
to 38 times as long as the same program run by the host through a
`Program`.

With `Config.CPU.JIT`, the emulated processor's hot code is compiled to
native code: a shell loop ran 2.1 times as fast, `sort` 1.7 times and
`sha256sum` 6 times. It is off by default, since it maps executable
memory into the process and compiles code the guest chooses; each
compiled function is proved on its machine code to keep its memory
accesses inside the guest's memory and its branches inside its code
before it runs.

## Requirements

Go 1.25.12 or newer. The tests of the distribution image need it fetched
once: `make testdata`.

## License

go-linux's own code is under the MIT license (`LICENSE`).
`internal/zstd` holds source files of the Go standard library under the
Go project's license.

The kernel it runs is not. `github.com/goccy/linuxwasm2go` is the Linux
kernel that unkernel builds, with the BusyBox system of its initramfs,
translated from WebAssembly to Go. Linux and BusyBox are under the GNU
General Public License, version 2 (GPL-2.0-only), and translating them
into another language does not change that: the Go of linuxwasm2go is a
work based on them, under the same license, and every program built
with go-linux contains it.

- **Running it yourself is fine.** The GPL-2.0's conditions apply to
  distributing the program, and running it is not distributing it: a
  backend server, a CI job or a service that others reach over a network
  uses go-linux without obligations to the people it serves (the
  GPL-2.0, unlike the AGPL, has no clause for use over a network).
- **Distributing a binary needs care.** A binary built with go-linux,
  given to others as a download, in a product or on a device, carries
  the kernel's GPL-2.0 code: it has to be distributed on the GPL-2.0's
  terms, which include offering the complete corresponding source, and
  as one program linked with that code, the rest of the binary may be
  bound by them too. Check with whoever advises you on licenses before
  you distribute one. An OCI image a binary embeds carries the licenses
  of the software in it as well. [THIRD-PARTY.md](THIRD-PARTY.md) names
  what the kernel holds and where its complete source is, at the
  revisions built; the `golinux` binaries of the releases carry it with
  the license texts (`licenses/`).

This section explains, it is not legal advice; the license texts decide.
