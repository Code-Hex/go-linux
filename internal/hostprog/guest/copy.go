//go:build linux && arm64

package main

import (
	"archive/tar"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"github.com/goccy/go-linux/internal/hostprog/wire"
)

// copyFiles carries files between the host and a root of the guest as
// tar archives:
//
//	copy ROOT in DIR     unpack the archive on the standard input into DIR
//	copy ROOT out NAME   write the file or the tree NAME to the standard output
//
// ROOT is the root the paths are in: an image's, or empty for the
// guest's own. Links are followed and made inside that root. The files
// unpacked get the modes, owners and times the archive has for them,
// and directories on the way that are missing are made. Extended
// attributes go both ways, as records of an entry's extended header
// (SCHILY.xattr. and the attribute's name).
func copyFiles(args []string) {
	// A failure ends the copy with its error number as the exit code,
	// for the host, and its text on the standard error, for a person.
	stop := func(err error) {
		writeAll(2, []byte(err.Error()+"\n")) //nolint:errcheck // the standard error is the last place to tell
		var errno syscall.Errno
		if errors.As(err, &errno) && errno > 0 && int(errno) < wire.CopyWithoutErrno-wire.CopyErrnoBase {
			os.Exit(wire.CopyErrnoBase + int(errno))
		}
		os.Exit(wire.CopyWithoutErrno)
	}
	if len(args) != 3 {
		stop(errors.New("the arguments are ROOT, in or out, and a path"))
	}
	root, way, name := args[0], args[1], args[2]
	if root != "" {
		if err := syscall.Chroot(root); err != nil {
			stop(err)
		}
	}
	if err := syscall.Chdir("/"); err != nil {
		stop(err)
	}
	syscall.Umask(0)
	var err error
	switch way {
	case "in":
		err = unpack(os.Stdin, name)
	case "out":
		out := tar.NewWriter(os.Stdout)
		if err = pack(out, name); err == nil {
			err = out.Close()
		}
	default:
		stop(errors.New("the way is in or out"))
	}
	if err != nil {
		stop(err)
	}
	os.Exit(0)
}

// replaceable makes way for an entry of an archive where a file may be:
// the file goes, as tar replaces one.
func replaceable(name string) error {
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// unpack unpacks an archive into a directory.
func unpack(archive io.Reader, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	in := tar.NewReader(archive)
	// The times of directories are set when everything is in them.
	var dirs []*tar.Header
	for {
		header, err := in.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		// A path of the archive is below the directory, whatever it
		// says.
		name := path.Join(dir, path.Join("/", header.Name))
		if err := os.MkdirAll(path.Dir(name), 0o755); err != nil {
			return err
		}
		mode := fs.FileMode(header.Mode).Perm()
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.Mkdir(name, mode); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			dirs = append(dirs, header)
		case tar.TypeReg:
			// What is there is replaced, not written through.
			if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
			if err != nil {
				return err
			}
			_, err = io.Copy(file, in)
			if closeErr := file.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := replaceable(name); err != nil {
				return err
			}
			if err := os.Symlink(header.Linkname, name); err != nil {
				return err
			}
		case tar.TypeLink:
			if err := replaceable(name); err != nil {
				return err
			}
			if err := os.Link(path.Join(dir, path.Join("/", header.Linkname)), name); err != nil {
				return err
			}
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			kind := map[byte]uint32{tar.TypeChar: syscall.S_IFCHR, tar.TypeBlock: syscall.S_IFBLK, tar.TypeFifo: syscall.S_IFIFO}[header.Typeflag]
			// The device, as the kernel packs one into a number.
			major, minor := uint64(header.Devmajor), uint64(header.Devminor)
			device := minor&0xff | major<<8 | minor&^0xff<<12
			if err := replaceable(name); err != nil {
				return err
			}
			if err := syscall.Mknod(name, kind|uint32(mode), int(device)); err != nil {
				return &fs.PathError{Op: "mknod", Path: name, Err: err}
			}
		case tar.TypeXGlobalHeader:
			continue
		default:
			return errors.New(header.Name + ": an archive entry of a type that is not unpacked")
		}
		if header.Typeflag == tar.TypeLink {
			continue
		}
		if err := os.Lchown(name, header.Uid, header.Gid); err != nil {
			return err
		}
		// After the owner: a change of owner takes a file's
		// capabilities away.
		for record, value := range header.PAXRecords {
			if attribute, ok := strings.CutPrefix(record, xattrRecord); ok {
				if errno := setXattr(name, attribute, []byte(value)); errno != 0 {
					return &fs.PathError{Op: "setxattr " + attribute, Path: name, Err: errno}
				}
			}
		}
		if header.Typeflag == tar.TypeSymlink {
			continue
		}
		// The mode again, with the bits a new file is not given at
		// once and those a change of owner takes away.
		if err := os.Chmod(name, modeOf(header.Mode)); err != nil {
			return err
		}
		if header.Typeflag != tar.TypeDir {
			if err := os.Chtimes(name, header.ModTime, header.ModTime); err != nil {
				return err
			}
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		name := path.Join(dir, path.Join("/", dirs[i].Name))
		if err := os.Chtimes(name, dirs[i].ModTime, dirs[i].ModTime); err != nil {
			return err
		}
	}
	return nil
}

// modeOf is the mode of an archive's entry in the bits of io/fs.
func modeOf(mode int64) fs.FileMode {
	m := fs.FileMode(mode).Perm()
	for bit, special := range map[int64]fs.FileMode{0o4000: fs.ModeSetuid, 0o2000: fs.ModeSetgid, 0o1000: fs.ModeSticky} {
		if mode&bit != 0 {
			m |= special
		}
	}
	return m
}

// pack writes a file, or a directory with all that is in it, to an
// archive, under its own name.
func pack(out *tar.Writer, name string) error {
	asked := "/" + name
	source := path.Clean(asked)
	// The archive has the file under its own name; as docker's, a path
	// that ends in "/." has the directory's contents under ".", and one
	// that ends in "/" or "/." is the directory it leads to, a link at
	// its end followed.
	rebase := path.Base(source)
	if strings.HasSuffix(asked, "/.") {
		rebase = "."
	}
	// The root asked for as it is ("/") is an archive of its own: the
	// root is ".", and what is in it is under its own name.
	root := rebase == "/"
	if source != "/" && (strings.HasSuffix(asked, "/") || strings.HasSuffix(asked, "/.")) {
		resolved, err := filepath.EvalSymlinks(source)
		if err != nil {
			return err
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return &fs.PathError{Op: "copy", Path: name, Err: syscall.ENOTDIR}
		}
		source = resolved
	}
	return filepath.Walk(source, func(file string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		// A socket has no place in an archive.
		if info.Mode()&fs.ModeSocket != 0 {
			return nil
		}
		target := ""
		if info.Mode()&fs.ModeSymlink != 0 {
			if target, err = os.Readlink(file); err != nil {
				return err
			}
		}
		header, err := tar.FileInfoHeader(info, target)
		if err != nil {
			return err
		}
		inside := strings.TrimPrefix(strings.TrimPrefix(file, source), "/")
		switch {
		case root && inside == "":
			header.Name = "."
		case root:
			header.Name = inside
		case inside == "":
			header.Name = rebase
		default:
			header.Name = rebase + "/" + inside
		}
		if info.IsDir() {
			header.Name += "/"
		}
		// A file the kernel makes up as it is read (the source itself:
		// the directories of such files are archived empty) has no size
		// of its contents: it is read first, and its size is what was
		// read.
		var madeUp []byte
		if info.Mode().IsRegular() && file == source && kernelFiles(path.Dir(file)) {
			if madeUp, err = os.ReadFile(file); err != nil {
				return err
			}
			header.Size = int64(len(madeUp))
		}
		// Owners by number: the names are the guest's.
		header.Uname, header.Gname = "", ""
		for attribute, value := range xattrsOf(file) {
			if header.PAXRecords == nil {
				header.PAXRecords = map[string]string{}
			}
			header.PAXRecords[xattrRecord+attribute] = string(value)
		}
		if err := out.WriteHeader(header); err != nil {
			return err
		}
		// As docker's, whose archive is of the container's files, not
		// of what the kernel shows in them: the kernel's file systems
		// (proc, sysfs) are empty directories.
		if info.IsDir() && kernelFiles(file) {
			return filepath.SkipDir
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if madeUp != nil {
			_, err := out.Write(madeUp)
			return err
		}
		content, err := os.Open(file)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, content)
		return errors.Join(err, content.Close())
	})
}

// xattrRecord is how an archive entry's extended attributes are kept:
// as records of the entry's extended header named xattrRecord and the
// attribute's name.
const xattrRecord = "SCHILY.xattr."

// xattrsOf are the extended attributes of a file, a link's own for a
// link. A file system without them has none.
func xattrsOf(file string) map[string][]byte {
	names := make([]byte, 64<<10)
	n, errno := call(syscall.SYS_LLISTXATTR, text(file), ptr(&names[0]), num(len(names)))
	if errno != 0 || n == 0 {
		return nil
	}
	xattrs := map[string][]byte{}
	// The names come one after another, each ended by a zero byte.
	for _, name := range strings.Split(strings.TrimSuffix(string(names[:n]), "\x00"), "\x00") {
		value := make([]byte, 64<<10)
		size, errno := call(syscall.SYS_LGETXATTR, text(file), text(name), ptr(&value[0]), num(len(value)))
		if errno == 0 {
			xattrs[name] = value[:size]
		}
	}
	return xattrs
}

// setXattr sets an extended attribute of a file, a link's own for a
// link.
func setXattr(file, name string, value []byte) syscall.Errno {
	_, errno := call(syscall.SYS_LSETXATTR, text(file), text(name), ptr(unsafe.SliceData(value)), num(len(value)), num(0))
	runtime.KeepAlive(value)
	return errno
}

// The file system types (statfs's f_type) whose files the kernel makes
// up as they are read: their sizes are no sizes of their contents.
const (
	procMagic  = 0x9fa0
	sysfsMagic = 0x62656572
)

// kernelFiles reports whether a directory is the root of, or in, a file
// system of the kernel's own (proc or sysfs).
func kernelFiles(dir string) bool {
	var fsys syscall.Statfs_t
	if err := syscall.Statfs(dir, &fsys); err != nil {
		return false
	}
	return fsys.Type == procMagic || fsys.Type == sysfsMagic
}
