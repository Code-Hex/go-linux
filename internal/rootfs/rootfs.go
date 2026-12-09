// Package rootfs makes a root file system image from the layers of a
// container image (OCI image layer specification): each layer is a tar
// archive of the files it adds and changes, with marks for the files it
// removes, applied over the layers before it.
package rootfs

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/goccy/go-linux/internal/erofs"
)

// The marks of a layer: a file named whiteout+NAME removes NAME from
// the layers below, and a file named opaque in a directory removes all
// that the layers below have in that directory.
const (
	whiteout = ".wh."
	opaque   = ".wh..wh..opq"
)

// maxLinks is how many symbolic links a path of a layer may lead
// through.
const maxLinks = 40

// Tree is a root file system in the making.
type Tree struct {
	builder *erofs.Builder
	root    *erofs.Node
	// layer counts the layers applied, and from says which one each
	// file came with: a layer's mark that empties a directory spares
	// what the same layer put there, whichever comes first in its
	// archive.
	layer int
	from  map[*erofs.Node]int
}

// New starts a root file system whose image is written to out.
func New(out io.WriterAt) (*Tree, error) {
	builder, err := erofs.NewBuilder(out)
	if err != nil {
		return nil, err
	}
	t := &Tree{builder: builder, from: map[*erofs.Node]int{}}
	t.root = t.directory()
	return t, nil
}

// Close releases what the tree holds.
func (t *Tree) Close() error { return t.builder.Close() }

// directory is a new directory as an archive implies one it does not
// list: root's, mode 0755.
func (t *Tree) directory() *erofs.Node {
	n := &erofs.Node{Mode: erofs.ModeDirectory | 0o755, Entries: map[string]*erofs.Node{}}
	t.from[n] = t.layer
	return n
}

func isDir(n *erofs.Node) bool { return n != nil && n.Mode&erofs.ModeType == erofs.ModeDirectory }

// components are the names of a path of an archive, which starts at the
// root however it is written. A path that leaves the root is an error.
// The refusals of a layer's paths and entries.
var (
	errLeavesRoot = errors.New("rootfs: a path leaves the root")
	errLinkLoop   = errors.New("rootfs: too many symbolic links in a path")
	errEntryType  = errors.New("rootfs: an archive entry of a type a tree does not take")
)

func components(name string) ([]string, error) {
	var parts []string
	for _, part := range strings.Split(name, "/") {
		switch part {
		case "", ".":
		case "..":
			return nil, fmt.Errorf("%w: %q", errLeavesRoot, name)
		default:
			parts = append(parts, part)
		}
	}
	return parts, nil
}

// lookup is the directory the names lead to, made where it is missing.
// A symbolic link on the way is followed inside the tree, as a program
// that unpacks the archive in the root would follow it.
func (t *Tree) lookup(names []string, links int) (*erofs.Node, error) {
	// The directories from the root down to dir: ".." of a link's
	// target goes back up them.
	path := []*erofs.Node{t.root}
	for len(names) > 0 {
		name := names[0]
		names = names[1:]
		dir := path[len(path)-1]
		if name == ".." {
			path = path[:max(len(path)-1, 1)]
			continue
		}
		next := dir.Entries[name]
		switch {
		case next == nil:
			next = t.directory()
			dir.Entries[name] = next
		case next.Mode&erofs.ModeType == erofs.ModeSymlink:
			if links++; links > maxLinks {
				return nil, errLinkLoop
			}
			var target []string
			for _, part := range strings.Split(next.Target, "/") {
				if part != "" && part != "." {
					target = append(target, part)
				}
			}
			if strings.HasPrefix(next.Target, "/") {
				path = path[:1]
			}
			names = append(target, names...)
			continue
		case !isDir(next):
			// A file where the archive has a directory: the directory
			// takes its place.
			next = t.directory()
			dir.Entries[name] = next
		}
		path = append(path, next)
	}
	return path[len(path)-1], nil
}

// Apply applies a layer, an uncompressed tar archive, over the layers
// applied before.
func (t *Tree) Apply(layer io.Reader) error {
	t.layer++
	archive := tar.NewReader(layer)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("rootfs: %w", err)
		}
		if err := t.apply(header, archive); err != nil {
			return err
		}
	}
}

func (t *Tree) apply(header *tar.Header, content io.Reader) error {
	names, err := components(header.Name)
	if err != nil {
		return err
	}
	xattrs := xattrsOf(header)
	meta := func(n *erofs.Node, kind uint32) *erofs.Node {
		n.Mode = kind | uint32(header.Mode)&0o7777
		n.Uid, n.Gid, n.Mtime = uint32(header.Uid), uint32(header.Gid), header.ModTime
		n.Xattrs = xattrs
		return n
	}
	if len(names) == 0 {
		// The root itself.
		if header.Typeflag == tar.TypeDir {
			meta(t.root, erofs.ModeDirectory)
		}
		return nil
	}
	dir, err := t.lookup(names[:len(names)-1], 0)
	if err != nil {
		return err
	}
	name := names[len(names)-1]
	if name == opaque {
		t.hideBelow(dir)
		return nil
	}
	if gone, ok := strings.CutPrefix(name, whiteout); ok {
		if n := dir.Entries[gone]; n != nil && t.from[n] < t.layer {
			delete(dir.Entries, gone)
		}
		return nil
	}

	var n *erofs.Node
	switch header.Typeflag {
	case tar.TypeDir:
		// A directory of the layers below keeps what it has.
		if n = dir.Entries[name]; !isDir(n) {
			n = t.directory()
		}
		meta(n, erofs.ModeDirectory)
	case tar.TypeReg:
		stored, err := t.builder.Content(content, header.Size, xattrs)
		if err != nil {
			return fmt.Errorf("rootfs: %s: %w", header.Name, err)
		}
		n = meta(&erofs.Node{Content: stored}, erofs.ModeRegular)
	case tar.TypeSymlink:
		n = meta(&erofs.Node{Target: header.Linkname}, erofs.ModeSymlink)
	case tar.TypeLink:
		// Another name of a file the archive has already: the file a
		// path leads to, not a link at its end.
		target, err := components(header.Linkname)
		if err != nil {
			return err
		}
		if len(target) == 0 {
			return fmt.Errorf("rootfs: %s: a second name of the root", header.Name)
		}
		in, err := t.lookup(target[:len(target)-1], 0)
		if err != nil {
			return err
		}
		if n = in.Entries[target[len(target)-1]]; n == nil || isDir(n) {
			return fmt.Errorf("rootfs: %s: no file %s to be a second name of", header.Name, header.Linkname)
		}
	case tar.TypeChar, tar.TypeBlock:
		kind := uint32(erofs.ModeCharacter)
		if header.Typeflag == tar.TypeBlock {
			kind = erofs.ModeBlock
		}
		n = meta(&erofs.Node{Major: uint32(header.Devmajor), Minor: uint32(header.Devminor)}, kind)
	case tar.TypeFifo:
		n = meta(&erofs.Node{}, erofs.ModeFIFO)
	case tar.TypeXGlobalHeader:
		return nil
	default:
		return fmt.Errorf("%w: %s: type %q", errEntryType, header.Name, header.Typeflag)
	}
	if _, known := t.from[n]; !known || header.Typeflag == tar.TypeDir {
		t.from[n] = t.layer
	}
	dir.Entries[name] = n
	return nil
}

// xattrRecord is how an archive entry's extended attributes are kept:
// as records of the entry's extended header named xattrRecord and the
// attribute's name.
const xattrRecord = "SCHILY.xattr."

// xattrsOf are the extended attributes of an archive's entry that an
// image keeps.
func xattrsOf(header *tar.Header) map[string][]byte {
	var xattrs map[string][]byte
	for record, value := range header.PAXRecords {
		name, ok := strings.CutPrefix(record, xattrRecord)
		if !ok || !erofs.XattrKept(name) {
			continue
		}
		if xattrs == nil {
			xattrs = map[string][]byte{}
		}
		xattrs[name] = []byte(value)
	}
	return xattrs
}

// hideBelow removes from a directory what the layers below the current
// one put there: the files they brought, and from the directories the
// current layer lists too, what they had in them.
func (t *Tree) hideBelow(dir *erofs.Node) {
	for name, n := range dir.Entries {
		switch {
		case t.from[n] < t.layer:
			delete(dir.Entries, name)
		case isDir(n):
			t.hideBelow(n)
		}
	}
}

// Finish writes the image and returns its size. label names the
// image's volume.
func (t *Tree) Finish(label string, built time.Time) (int64, error) {
	return t.builder.Finish(t.root, label, built)
}
