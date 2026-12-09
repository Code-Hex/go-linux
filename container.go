package linux

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/goccy/go-linux/internal/session"
)

// defaultTerm is the kind of terminal a program is told of when its
// Terminal names none.
const defaultTerm = "xterm-256color"

// imageRoot is where the guest has the root file system of an OCIImage:
// the root its programs run in.
const imageRoot = "/run/go-linux/root"

// enterRoot makes the root of an OCIImage in the guest's base system:
// the image, which is the machine's first disk, under an overlay whose
// changes are in the machine's memory, with the kernel's file systems
// and the devices where programs look for them, the base system's name
// servers, which are the machine's network's, and processes of its own
// (the guest's end as init, $2, which also mounts their /proc). $1 is
// the root, and $3 the machine's name on a Network, if it has one. The
// root's files name the machine's own name, that or the base system's,
// so that a program finds its own host without asking a name server,
// which a machine without a network would wait for in vain.
const enterRoot = `set -e
image=$1.image changes=$1.changes
mkdir -p "$1" "$image" "$changes"
mount -t erofs -o ro /dev/wda "$image"
mount -t tmpfs -o mode=755,size=80% tmpfs "$changes"
mkdir "$changes/upper" "$changes/work"
mount -t overlay overlay -o "lowerdir=$image,upperdir=$changes/upper,workdir=$changes/work" "$1"
mkdir -p "$1/proc" "$1/sys" "$1/dev" "$1/etc"
[ -d "$1/tmp" ] || mkdir -m 1777 "$1/tmp"
mount -t sysfs sysfs "$1/sys"
mount --rbind /dev "$1/dev"
[ ! -s /etc/resolv.conf ] || cat /etc/resolv.conf > "$1/etc/resolv.conf"
[ -e "$1/etc/hosts" ] || echo '127.0.0.1 localhost' > "$1/etc/hosts"
name=${3:-$(hostname)}
echo "$name" > "$1/etc/hostname"
echo "127.0.0.1 $name" >> "$1/etc/hosts"
"$2" "$1"`

// root is the directory of the guest that the machine's programs have
// as their root: empty for the guest's own.
func (vm *Machine) root() string {
	if _, ok := vm.config.Image.(OCIImage); ok {
		return imageRoot
	}
	return ""
}

// enterImage makes the root of the Config's OCIImage, if it has one.
func (vm *Machine) enterImage(ctx context.Context) error {
	if vm.root() == "" {
		return nil
	}
	if err := vm.installGuestEnd(ctx); err != nil {
		return err
	}
	if err := vm.runSystem(ctx, "sh", "-c", enterRoot, "sh", imageRoot, guestInit, vm.config.Network.Name); err != nil {
		return fmt.Errorf("linux: the image's root: %w", err)
	}
	return nil
}

// KillImagePrograms ends every program that runs in the machine's
// container image, with SIGKILL, as the end of a docker container's
// first process ends the container's other processes: those a program
// started and left behind, and those Command started beside it, each
// whose Start returned before the call. A machine without an OCIImage
// has none.
func (vm *Machine) KillImagePrograms(ctx context.Context) error {
	if vm.root() == "" {
		return nil
	}
	// The programs Command started before this call: their sessions'
	// processes are ended too, for a program the image's init has not
	// been asked for yet.
	vm.guest.Lock()
	started := slices.Clone(vm.imagePrograms)
	vm.guest.Unlock()
	if err := vm.installGuestEnd(ctx); err != nil {
		return err
	}
	if err := vm.runSystem(ctx, guestKillAll, vm.root()); err != nil {
		return fmt.Errorf("linux: kill the image's programs: %w", err)
	}
	var err error
	for _, p := range started {
		if failed := p.Signal(signalNames[SIGKILL]); failed != nil {
			// A program that ends takes no signal (the kill above may
			// have ended it, and its session ends after it): one whose
			// session does not end is a failure.
			select {
			case <-p.Done():
			case <-ctx.Done():
				err = errors.Join(err, failed, ctx.Err())
			}
		}
	}
	if err != nil {
		return fmt.Errorf("linux: kill the image's programs: %w", err)
	}
	return nil
}

// addImageProgram records the session of a program Cmd started in the
// image, for KillImagePrograms, and lets go of those that ended.
func (vm *Machine) addImageProgram(p *session.Process) {
	vm.guest.Lock()
	defer vm.guest.Unlock()
	vm.imagePrograms = slices.DeleteFunc(vm.imagePrograms, func(p *session.Process) bool {
		select {
		case <-p.Done():
			return true
		default:
			return false
		}
	})
	vm.imagePrograms = append(vm.imagePrograms, p)
}

// rootedCommand is the session command of a program the machine runs
// for itself, as root at the root: of an image, the image's root, where
// the program is the base system's, chrooted, not a process of the
// image's PID namespace, whose programs are the image's own
// (KillImagePrograms ends them).
//
// It may hold as many files open as an image's programs may (the guest
// helper's init gives them maxOpenFiles, 1<<20).
func (vm *Machine) rootedCommand(args []string) session.Command {
	if root := vm.root(); root != "" {
		args = append([]string{"chroot", root}, args...)
	}
	args = append([]string{"sh", "-c", `ulimit -n 1048576 && exec "$@"`, "sh"}, args...)
	return session.Command{Args: args, Dir: "/", User: "0"}
}

// command is the session command of a program: the program as it is in
// the guest's own root, or in an OCIImage the guest's end entering the
// image's root for it, with the image's configuration under what the
// Config and the Cmd say.
func (vm *Machine) command(args, env []string, dir, user string, terminal *Terminal) session.Command {
	image, ok := vm.config.Image.(OCIImage)
	if !ok {
		return session.Command{Args: args, Env: env, Dir: dir, User: user}
	}

	config := image.Config()
	if dir == "" {
		dir = config.WorkingDir
	}
	if user == "" {
		user = config.User
	}
	env = append(append([]string(nil), config.Env...), env...)
	if terminal != nil {
		// The kind of terminal is the session's to say in the guest's
		// own root; in an image's it comes with the environment, under
		// what the image and the caller say.
		kind := terminal.Term
		if kind == "" {
			kind = defaultTerm
		}
		env = append([]string{"TERM=" + kind}, env...)
	}
	enter := []string{guestEnter, imageRoot, user, dir, strconv.Itoa(len(env))}
	enter = append(append(enter, env...), args...)
	return session.Command{Args: enter, Dir: "/", User: "root"}
}

// Entrypoint returns a Cmd that runs the program of the machine's
// OCI image, as docker run does: the image's entrypoint with
// args, or without args with the image's own default arguments. A
// machine whose Image is no OCIImage has no such program, and the
// Cmd's Start says so.
func (vm *Machine) Entrypoint(args ...string) *Cmd {
	var program []string
	if image, ok := vm.config.Image.(OCIImage); ok {
		config := image.Config()
		if len(args) == 0 {
			args = config.Cmd
		}
		program = append(append(program, config.Entrypoint...), args...)
	}
	return &Cmd{vm: vm, Args: program}
}
