package rootfs

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goccy/go-linux/internal/erofs"
)

// entry is one file of a layer: its header, and for a regular file its
// content.
type entry struct {
	header  tar.Header
	content string
}

func dir(name string) entry {
	return entry{header: tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755}}
}

func file(name, content string) entry {
	return entry{header: tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))}, content: content}
}

func symlink(name, target string) entry {
	return entry{header: tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0o777}}
}

func hardlink(name, target string) entry {
	return entry{header: tar.Header{Name: name, Typeflag: tar.TypeLink, Linkname: target}}
}

// layer is the archive of entries, in their order.
func layer(t *testing.T, entries ...entry) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, e := range entries {
		h := e.header
		if err := w.WriteHeader(&h); err != nil {
			t.Fatalf("archive %s: %v", h.Name, err)
		}
		if _, err := w.Write([]byte(e.content)); err != nil {
			t.Fatalf("archive %s: %v", h.Name, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

// closeAtEnd closes c when the test ends.
func closeAtEnd(t *testing.T, c io.Closer) {
	t.Helper()
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
}

// newTree is a tree whose image goes to a file of the test.
func newTree(t *testing.T) *Tree {
	t.Helper()
	out, err := os.Create(filepath.Join(t.TempDir(), "image.erofs"))
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, out)
	tree, err := New(out)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, tree)
	return tree
}

// node is the file a path of the tree names, without following links;
// nil when there is none.
func (t *Tree) node(path string) *erofs.Node {
	n := t.root
	for _, name := range strings.Split(strings.Trim(path, "/"), "/") {
		if name == "" {
			continue
		}
		if !isDir(n) {
			return nil
		}
		if n = n.Entries[name]; n == nil {
			return nil
		}
	}
	return n
}

// Symbolic links on the path of an entry are followed inside the tree,
// as a program that unpacks the layer in the root would follow them: a
// relative target from the link's directory, an absolute one from the
// root, ".." up the directories walked, never above the root.
func TestEntriesFollowLinksOnTheirPathInsideTheTree(t *testing.T) {
	tree := newTree(t)
	err := tree.Apply(layer(t,
		dir("usr/"), dir("usr/lib/"), dir("usr/share/"),
		symlink("lib", "usr/lib"),
		symlink("usr/docs", "/usr/share"),
		symlink("usr/lib/sibling", "../share"),
		symlink("escape", "../../.."),
		file("lib/libc.so", "libc"),
		file("usr/docs/readme", "readme"),
		file("usr/lib/sibling/note", "note"),
		file("escape/top", "top"),
	))
	if err != nil {
		t.Fatal(err)
	}
	// What each path is: a directory, a link, or a regular file of
	// that many bytes.
	for path, want := range map[string]string{
		"usr/lib/libc.so":  "4 bytes",
		"usr/share/readme": "6 bytes",
		"usr/share/note":   "4 bytes",
		"top":              "3 bytes",
		"lib":              "link",
		"usr/docs":         "link",
		"usr/lib/sibling":  "link",
		"escape":           "link",
		"usr/share":        "directory",
		"usr/lib":          "directory",
		"lib/libc.so":      "missing",
		"escape/top":       "missing",
	} {
		got := "missing"
		switch n := tree.node(path); {
		case n == nil:
		case isDir(n):
			got = "directory"
		case n.Mode&erofs.ModeType == erofs.ModeSymlink:
			got = "link"
		case n.Mode&erofs.ModeType == erofs.ModeRegular:
			got = fmt.Sprintf("%d bytes", n.Content.Size())
		}
		if got != want {
			t.Errorf("%s is %s, want %s", path, got, want)
		}
	}
}

// Links that lead into each other end the layer with an error instead
// of an endless walk, both on an entry's path and on the target of a
// hard link.
func TestLinkLoopsAreRefused(t *testing.T) {
	for name, last := range map[string]entry{
		"an entry under the loop":    file("a/file", "x"),
		"a hard link into the loop":  hardlink("other", "a/file"),
		"a link through itself only": file("self/file", "x"),
	} {
		t.Run(name, func(t *testing.T) {
			tree := newTree(t)
			err := tree.Apply(layer(t, symlink("a", "b"), symlink("b", "/a"), symlink("self", "./self"), last))
			if !errors.Is(err, errLinkLoop) {
				t.Fatalf("Apply = %v, want an error about too many symbolic links", err)
			}
		})
	}
}

// An entry for the root itself gives the root the entry's owner and
// mode; one that is not a directory leaves the root as it is.
func TestRootEntryGivesTheRootItsMetadata(t *testing.T) {
	tree := newTree(t)
	root := dir("./")
	root.header.Mode, root.header.Uid, root.header.Gid = 0o700, 5, 6
	if err := tree.Apply(layer(t, root, symlink(".", "elsewhere"))); err != nil {
		t.Fatal(err)
	}
	if got := tree.root.Mode; got != erofs.ModeDirectory|0o700 || tree.root.Uid != 5 || tree.root.Gid != 6 {
		t.Errorf("root mode %o, owner %d:%d; want %o, 5:6", got, tree.root.Uid, tree.root.Gid, erofs.ModeDirectory|0o700)
	}
	if len(tree.root.Entries) != 0 {
		t.Errorf("the root has entries %v after a link named \".\"", tree.root.Entries)
	}
}

// A hard link is another name of a file the archive has already: the
// same node, under both names.
func TestHardLinkNamesTheSameFile(t *testing.T) {
	tree := newTree(t)
	if err := tree.Apply(layer(t, file("bin/busybox", "box"), hardlink("bin/sh", "/bin/busybox"))); err != nil {
		t.Fatal(err)
	}
	if first, second := tree.node("bin/busybox"), tree.node("bin/sh"); first == nil || first != second {
		t.Fatalf("bin/sh is %p, bin/busybox %p; want one file", second, first)
	}
}

// A hard link must name a file the archive has, inside the root: not
// the root, not a directory, not a missing file.
func TestHardLinkToNoFileIsRefused(t *testing.T) {
	for name, link := range map[string]entry{
		"outside the root": hardlink("x", "../etc/passwd"),
		"the root":         hardlink("x", "/"),
		"a directory":      hardlink("x", "etc"),
		"a missing file":   hardlink("x", "etc/missing"),
	} {
		t.Run(name, func(t *testing.T) {
			tree := newTree(t)
			if err := tree.Apply(layer(t, dir("etc/"), link)); err == nil {
				t.Fatal("Apply accepted the hard link")
			}
			if tree.node("x") != nil {
				t.Error("the refused link is in the tree")
			}
		})
	}
}

// An entry whose path climbs out of the root is refused.
func TestPathOutOfTheRootIsRefused(t *testing.T) {
	tree := newTree(t)
	if err := tree.Apply(layer(t, file("etc/../../passwd", "x"))); !errors.Is(err, errLeavesRoot) {
		t.Fatalf("Apply = %v, want an error about a path that leaves the root", err)
	}
}

// Device files keep their numbers, and a FIFO is a FIFO.
func TestDevicesAndFIFOsKeepTheirKind(t *testing.T) {
	tree := newTree(t)
	err := tree.Apply(layer(t,
		entry{header: tar.Header{Name: "dev/null", Typeflag: tar.TypeChar, Mode: 0o666, Devmajor: 1, Devminor: 3}},
		entry{header: tar.Header{Name: "dev/vda", Typeflag: tar.TypeBlock, Mode: 0o660, Devmajor: 254, Devminor: 0}},
		entry{header: tar.Header{Name: "run/fifo", Typeflag: tar.TypeFifo, Mode: 0o600}},
	))
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]struct{ mode, major, minor uint32 }{
		"dev/null": {erofs.ModeCharacter | 0o666, 1, 3},
		"dev/vda":  {erofs.ModeBlock | 0o660, 254, 0},
		"run/fifo": {erofs.ModeFIFO | 0o600, 0, 0},
	} {
		n := tree.node(path)
		if n == nil {
			t.Errorf("%s is missing", path)
			continue
		}
		if n.Mode != want.mode || n.Major != want.major || n.Minor != want.minor {
			t.Errorf("%s: mode %o, device %d,%d; want %o, %d,%d", path, n.Mode, n.Major, n.Minor, want.mode, want.major, want.minor)
		}
	}
}

// A global extended header holds no file: it is passed over. An entry
// of a type a root file system cannot hold fails the layer.
func TestEntriesThatAreNoFiles(t *testing.T) {
	tree := newTree(t)
	global := entry{header: tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "built"}}}
	if err := tree.Apply(layer(t, global, file("etc/hostname", "box"))); err != nil {
		t.Fatal(err)
	}
	if tree.node("etc/hostname") == nil {
		t.Error("the file after the global header is missing")
	}

	tree = newTree(t)
	sparse := entry{header: tar.Header{Name: "contiguous", Typeflag: tar.TypeCont, Mode: 0o644}}
	if err := tree.Apply(layer(t, sparse)); !errors.Is(err, errEntryType) {
		t.Fatalf("Apply = %v, want an error naming the entry's type", err)
	}
}

// A layer that is not a well-formed archive fails, whether its header
// is damaged or a file's content ends early.
func TestMalformedLayerIsRefused(t *testing.T) {
	damaged := layer(t, file("etc/hostname", "box")).Bytes()
	damaged[0] ^= 0xff // the name, which the header's checksum covers
	tree := newTree(t)
	if err := tree.Apply(bytes.NewReader(damaged)); err == nil {
		t.Error("Apply accepted an archive whose header's checksum does not match")
	}

	whole := layer(t, file("big", strings.Repeat("x", 3000))).Bytes()
	tree = newTree(t)
	if err := tree.Apply(bytes.NewReader(whole[:512+1000])); err == nil {
		t.Error("Apply accepted an archive whose file ends early")
	}
}

// An opaque mark empties a directory of what the layers below put
// there, down through the directories the current layer lists too, and
// spares what the current layer put there.
func TestOpaqueMarkSparesTheCurrentLayer(t *testing.T) {
	tree := newTree(t)
	if err := tree.Apply(layer(t, file("etc/old", "1"), file("etc/sub/old", "1"), file("etc/sub/kept", "1"))); err != nil {
		t.Fatal(err)
	}
	if err := tree.Apply(layer(t, dir("etc/sub/"), file("etc/sub/new", "2"), file("etc/.wh..wh..opq", ""))); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{
		"etc/old": false, "etc/sub/old": false, "etc/sub/kept": false,
		"etc/sub": true, "etc/sub/new": true,
	} {
		if got := tree.node(path) != nil; got != want {
			t.Errorf("%s present: %v, want %v", path, got, want)
		}
	}
}

// A tree cannot start where no temporary file can be made for the
// content of its small files.
func TestNewFailsWithoutRoomForItsFiles(t *testing.T) {
	base := t.TempDir()
	t.Setenv("TMPDIR", filepath.Join(base, "missing"))
	out, err := os.Create(filepath.Join(base, "image.erofs"))
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, out)
	if tree, err := New(out); err == nil {
		closeAtEnd(t, tree)
		t.Fatal("New succeeded without a directory for temporary files")
	}
}
