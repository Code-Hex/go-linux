package erofs_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-linux/internal/erofs"
)

// closeAtEnd closes c when the test ends.
func closeAtEnd(t *testing.T, c io.Closer) {
	t.Helper()
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
}

// builderTo is a builder of an image written to out; both are closed
// when the test ends.
func builderTo(t *testing.T, out *os.File) *erofs.Builder {
	t.Helper()
	closeAtEnd(t, out)
	b, err := erofs.NewBuilder(out)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, b)
	return b
}

// newBuilder is a builder whose image goes to a new file of the test.
func newBuilder(t *testing.T) (*erofs.Builder, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "image.erofs")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	return builderTo(t, out), path
}

func directory(entries map[string]*erofs.Node) *erofs.Node {
	if entries == nil {
		entries = map[string]*erofs.Node{}
	}
	return &erofs.Node{Mode: erofs.ModeDirectory | 0o755, Entries: entries}
}

// Content stores what it is handed and says how much; it refuses a
// size no file has, one the image cannot address, and a reader that
// ends before the size it was given, in the whole blocks or in the
// rest that lies with the inode.
func TestContentRefusesWhatCannotBeStored(t *testing.T) {
	b, _ := newBuilder(t)
	stored, err := b.Content(bytes.NewReader(make([]byte, 5000)), 5000, nil)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Size() != 5000 {
		t.Errorf("stored content has size %d, want 5000", stored.Size())
	}
	for name, c := range map[string]struct {
		r    io.Reader
		size int64
	}{
		"a negative size":                  {bytes.NewReader(nil), -1},
		"more blocks than an image has":    {bytes.NewReader(nil), 1 << 44},
		"a reader short of the blocks":     {bytes.NewReader(make([]byte, 100)), 2*erofs.BlockSize + 10},
		"a reader short of the inode part": {bytes.NewReader(make([]byte, erofs.BlockSize+5)), erofs.BlockSize + 10},
	} {
		if _, err := b.Content(c.r, c.size, nil); err == nil {
			t.Errorf("Content accepted %s", name)
		}
	}
}

// Finish refuses a tree the format cannot hold, and says so before it
// writes anything.
func TestFinishRefusesTreesTheFormatCannotHold(t *testing.T) {
	shared := directory(nil)
	for name, c := range map[string]struct {
		root  *erofs.Node
		label string
	}{
		"a root that is no directory": {root: &erofs.Node{Mode: erofs.ModeRegular | 0o644}},
		"a label too long":            {root: directory(nil), label: strings.Repeat("l", erofs.LabelBytes+1)},
		"a directory with two names": {
			root: directory(map[string]*erofs.Node{"a": shared, "b": shared}),
		},
		"an empty name":        {root: directory(map[string]*erofs.Node{"": directory(nil)})},
		"a name of dots":       {root: directory(map[string]*erofs.Node{"..": directory(nil)})},
		"a name with a slash":  {root: directory(map[string]*erofs.Node{"a/b": directory(nil)})},
		"a name with a NUL":    {root: directory(map[string]*erofs.Node{"a\x00": directory(nil)})},
		"a name of 256 bytes":  {root: directory(map[string]*erofs.Node{strings.Repeat("n", 256): directory(nil)})},
		"a bad name deep down": {root: directory(map[string]*erofs.Node{"a": directory(map[string]*erofs.Node{"b": directory(map[string]*erofs.Node{".": directory(nil)})})})},
		"an attribute's name of 256 bytes": {
			root: &erofs.Node{Mode: erofs.ModeDirectory | 0o755, Xattrs: map[string][]byte{"user." + strings.Repeat("x", 256): nil}},
		},
		"an attribute's value of 64 KiB": {
			root: &erofs.Node{Mode: erofs.ModeDirectory | 0o755, Xattrs: map[string][]byte{"user.big": make([]byte, 0x10000)}},
		},
		"more attributes than a block holds": {
			root: directory(map[string]*erofs.Node{"f": {Mode: erofs.ModeFIFO | 0o644, Xattrs: map[string][]byte{"user.a": make([]byte, 3000), "user.b": make([]byte, 3000)}}}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, path := newBuilder(t)
			_, err := b.Finish(c.root, c.label, mtime)
			if !errors.Is(err, erofs.ErrUnrepresentable) {
				t.Fatalf("Finish = %v, want ErrUnrepresentable", err)
			}
			st, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if st.Size() != 0 {
				t.Errorf("the refused image wrote %d bytes", st.Size())
			}
		})
	}
}

// An image that cannot be written fails Finish: the content of a large
// directory in the data area, and the inodes behind it.
func TestFinishReportsAnImageThatCannotBeWritten(t *testing.T) {
	many := map[string]*erofs.Node{}
	for i := range 400 {
		many[strings.Repeat("n", 40)+string(rune('a'+i%26))+strings.Repeat("x", i/26)] = &erofs.Node{Mode: erofs.ModeFIFO | 0o644}
	}
	for name, root := range map[string]*erofs.Node{
		"a directory of several blocks": directory(many),
		"an empty directory":            directory(nil),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "image.erofs")
			if err := os.WriteFile(path, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			readOnly, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			b := builderTo(t, readOnly)
			if _, err := b.Finish(root, "ro", mtime); err == nil {
				t.Fatal("Finish wrote an image to a file opened read-only")
			}
		})
	}
}

// A builder cannot start where it cannot make the temporary file that
// holds the small files' content.
func TestNewBuilderNeedsATemporaryFile(t *testing.T) {
	base := t.TempDir()
	t.Setenv("TMPDIR", filepath.Join(base, "missing"))
	out, err := os.Create(filepath.Join(base, "image.erofs"))
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, out)
	if b, err := erofs.NewBuilder(out); err == nil {
		closeAtEnd(t, b)
		t.Fatal("NewBuilder succeeded without a directory for temporary files")
	}
}

// Size is the size of an image as its superblock says, whatever follows
// it; what has no superblock of an image is refused.
func TestSizeIsWhatTheSuperblockSays(t *testing.T) {
	b, path := newBuilder(t)
	size, err := b.Finish(directory(nil), "sized", time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	image = image[:size]
	if got, err := erofs.Size(bytes.NewReader(append(bytes.Clone(image), "more after it"...))); err != nil || got != size {
		t.Errorf("Size: %d, %v; want %d", got, err, size)
	}
	otherBlocks := bytes.Clone(image)
	otherBlocks[1024+12] = 9
	for name, data := range map[string][]byte{
		"nothing":                nil,
		"no superblock":          bytes.Repeat([]byte("x"), 4096),
		"blocks of another size": otherBlocks,
	} {
		if got, err := erofs.Size(bytes.NewReader(data)); err == nil {
			t.Errorf("%s: Size %d", name, got)
		}
	}
}
