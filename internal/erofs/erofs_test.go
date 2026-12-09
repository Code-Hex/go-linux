package erofs_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/internal/erofs"
)

// tree is an image in the making and what the guest must say of it.
type tree struct {
	t       *testing.T
	builder *erofs.Builder
	root    *erofs.Node
	// want has a line for every file: its path and what the guest's
	// tools report of it.
	want []string
}

var mtime = time.Unix(1700000000, 0)

func (tr *tree) dir(path string) *erofs.Node {
	dir := tr.root
	for _, name := range strings.Split(strings.Trim(path, "/"), "/") {
		if name == "" {
			continue
		}
		next := dir.Entries[name]
		if next == nil {
			next = &erofs.Node{Mode: erofs.ModeDirectory | 0o755, Mtime: mtime, Entries: map[string]*erofs.Node{}}
			dir.Entries[name] = next
		}
		dir = next
	}
	return dir
}

// add puts a file in the tree; say is what `stat -c '%f %u:%g %s'` and
// the test's own additions report of it.
func (tr *tree) add(path string, n *erofs.Node, say string) {
	n.Mtime = mtime
	tr.dir(filepath.Dir(path)).Entries[filepath.Base(path)] = n
	tr.want = append(tr.want, path+" "+say)
}

func (tr *tree) file(path string, content []byte, mode, uid, gid uint32) *erofs.Node {
	return tr.regular(path, content, mode, uid, gid, nil)
}

// fileWith is a file with extended attributes.
func (tr *tree) fileWith(path string, content []byte, xattrs map[string][]byte) *erofs.Node {
	return tr.regular(path, content, 0o644, 0, 0, xattrs)
}

func (tr *tree) regular(path string, content []byte, mode, uid, gid uint32, xattrs map[string][]byte) *erofs.Node {
	stored, err := tr.builder.Content(bytes.NewReader(content), int64(len(content)), xattrs)
	if err != nil {
		tr.t.Fatal(err)
	}
	n := &erofs.Node{Mode: erofs.ModeRegular | mode, Uid: uid, Gid: gid, Content: stored, Xattrs: xattrs}
	tr.add(path, n, fmt.Sprintf("%x %d:%d %d %x", erofs.ModeRegular|mode, uid, gid, len(content), sha256.Sum256(content)))
	return n
}

func content(size int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(i*7 + size)
	}
	return b
}

func TestGuestReadsAnImage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "image.erofs")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, out)
	builder, err := erofs.NewBuilder(out)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, builder)
	tr := &tree{t: t, builder: builder, root: &erofs.Node{Mode: erofs.ModeDirectory | 0o755, Mtime: mtime, Entries: map[string]*erofs.Node{}}}

	// Files around the sizes where the content's place changes: with
	// the inode, in blocks, in both.
	for _, size := range []int{0, 1, 4031, 4032, 4033, 4095, 4096, 4097, 8192, 100000, 1 << 20} {
		tr.file(fmt.Sprintf("/sizes/%d", size), content(size), 0o644, 0, 0)
	}
	// Files with extended attributes, which take room beside the
	// inode from the content that lies there.
	for _, size := range []int{0, 100, 3900, 3990, 4000, 4032, 4096 + 3990, 4096 + 4000} {
		tr.fileWith(fmt.Sprintf("/attributes/%d", size), content(size), map[string][]byte{
			"user.note": []byte("a note"), "security.capability": make([]byte, 20), "other.dropped": []byte("x"),
		})
	}
	// Modes and owners.
	tr.file("/modes/setuid", []byte("x"), 0o4755, 1000, 100)
	tr.file("/modes/private", []byte("secret"), 0o600, 70000, 80000)
	sticky := tr.dir("/modes/sticky")
	sticky.Mode = erofs.ModeDirectory | 0o1777
	// A directory whose names take several blocks, and names on both
	// sides of "." and ".." in the order of bytes.
	for i := range 400 {
		tr.file(fmt.Sprintf("/many/%03d-%s", i, strings.Repeat("n", 40)), fmt.Appendf(nil, "file %d", i), 0o644, 0, 0)
	}
	for _, name := range []string{"!bang", "-dash", ".hidden", "..dots", "/slashless", "~tilde", "UPPER", "lower", "名前"} {
		name = strings.TrimPrefix(name, "/")
		tr.file("/names/"+name, []byte(name), 0o644, 0, 0)
	}
	// One file under two names.
	twice := tr.file("/links/first", []byte("shared"), 0o644, 0, 0)
	tr.dir("/links/elsewhere").Entries["second"] = twice
	// Links, short and as long as a path may be.
	long := strings.Repeat("d/", 2040) + "end"
	for name, target := range map[string]string{"short": "../sizes/1", "dangling": "/nowhere", "long": long} {
		tr.add("/symlinks/"+name, &erofs.Node{Mode: erofs.ModeSymlink | 0o777, Target: target},
			fmt.Sprintf("%x 0:0 %d %x", erofs.ModeSymlink|0o777, len(target), sha256.Sum256([]byte(target))))
	}
	// Devices, a FIFO and a socket.
	tr.add("/special/null", &erofs.Node{Mode: erofs.ModeCharacter | 0o666, Major: 1, Minor: 3}, "21b6 0:0 0 1,3")
	tr.add("/special/disk", &erofs.Node{Mode: erofs.ModeBlock | 0o660, Gid: 6, Major: 259, Minor: 70000}, "61b0 0:6 0 103,11170")
	tr.add("/special/fifo", &erofs.Node{Mode: erofs.ModeFIFO | 0o644}, "11a4 0:0 0 fifo")
	tr.add("/special/socket", &erofs.Node{Mode: erofs.ModeSocket | 0o755}, "c1ed 0:0 0 socket")
	// An empty directory, and one deep down.
	tr.dir("/empty")
	tr.file("/a/b/c/d/e/f/deep", []byte("deep"), 0o644, 0, 0)

	size, err := builder.Finish(tr.root, "test-image", mtime)
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Truncate(size); err != nil {
		t.Fatal(err)
	}
	image, err := linux.OpenImageFile(path)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, image)
	vm, err := linux.New(linux.Config{Image: image, Limits: linux.Limits{MemoryBytes: 128 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, vm)

	// What the guest's kernel makes of the image, a line a file in the
	// form of tr.want.
	const script = `mkdir /image && mount -t erofs -o ro /dev/wda /image && cd /image || exit 1
find . -mindepth 1 | while IFS= read -r f; do
	p=${f#.}
	if [ -L "$f" ]; then echo "$p $(stat -c '%f %u:%g %s' "$f") $(readlink -n "$f" | sha256sum | cut -d' ' -f1)"
	elif [ -f "$f" ]; then echo "$p $(stat -c '%f %u:%g %s' "$f") $(sha256sum < "$f" | cut -d' ' -f1)"
	elif [ -c "$f" ] || [ -b "$f" ]; then echo "$p $(stat -c '%f %u:%g %s %t,%T' "$f")"
	elif [ -p "$f" ]; then echo "$p $(stat -c '%f %u:%g %s' "$f") fifo"
	elif [ -S "$f" ]; then echo "$p $(stat -c '%f %u:%g %s' "$f") socket"
	fi
done
echo summary: $(stat -c '%h' . many links/first links/elsewhere/second empty) $(stat -c '%Y' sizes/1) $(stat -c '%f' modes/sticky) $(ls -a many | wc -l) $(cat links/elsewhere/second) $(ls empty | wc -l) $(cat a/b/c/d/e/f/deep) $(cd a/b/c/d/e/f/.. && pwd)
`
	res, err := vm.Exec(context.Background(), "sh", "-c", script)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("reading the image: %v, %+v", err, res)
	}
	got := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	summary := got[len(got)-1]
	got = got[:len(got)-1]
	slices.Sort(got)
	slices.Sort(tr.want)
	// The second name of the shared file reads like the first.
	for _, w := range tr.want {
		if rest, ok := strings.CutPrefix(w, "/links/first "); ok {
			tr.want = append(tr.want, "/links/elsewhere/second "+rest)
		}
	}
	slices.Sort(tr.want)
	if !slices.Equal(got, tr.want) {
		for _, line := range got {
			if !slices.Contains(tr.want, line) {
				t.Errorf("the guest has: %.200s", line)
			}
		}
		for _, line := range tr.want {
			if !slices.Contains(got, line) {
				t.Errorf("the guest lacks: %.200s", line)
			}
		}
	}
	// Link counts of the root (itself, ".", and the ".." of its eleven
	// directories), a directory without directories, the file with two
	// names (asked by each), an empty directory; then a time, a mode,
	// a count of names with "." and "..", and paths through "..".
	const wantSummary = "summary: 12 2 2 2 2 1700000000 43ff 402 shared 0 deep /image/a/b/c/d/e"
	if strings.Join(strings.Fields(summary), " ") != wantSummary {
		t.Errorf("summary:\n got %s\nwant %s", strings.Join(strings.Fields(summary), " "), wantSummary)
	}
}
