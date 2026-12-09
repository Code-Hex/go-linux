package oci_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/internal/ocitest"
	"github.com/goccy/go-linux/oci"
)

// An image WriteTo writes to one file is the same image again through
// Read, from bytes in memory as a program embeds them: its files and
// its configuration, with nothing converted and no cache.
func TestImageWrittenOutIsReadFromMemory(t *testing.T) {
	opts := options(t)
	image := load(t, ocitest.Archived(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.TestImage(t)})), opts)
	var file bytes.Buffer
	n, err := image.WriteTo(&file)
	if err != nil || n != int64(file.Len()) {
		t.Fatalf("WriteTo: %d bytes of %d, %v", n, file.Len(), err)
	}
	// The file is the cache's file of the image.
	cached, err := oci.List(opts)
	if err != nil || len(cached) != 1 {
		t.Fatalf("the cache: %v, %v", cached, err)
	}
	matches, err := filepath.Glob(filepath.Join(opts.CacheDir, cached[0].ID+".*"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the cache's file: %v, %v", matches, err)
	}
	if kept, err := os.ReadFile(matches[0]); err != nil || !bytes.Equal(kept, file.Bytes()) {
		t.Fatalf("WriteTo wrote %d bytes, not the cache's file (%d bytes, %v)", file.Len(), len(kept), err)
	}

	data := file.Bytes()
	read, err := oci.Read(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if read.Size() != image.Size() || !reflect.DeepEqual(read.Config(), image.Config()) {
		t.Errorf("read: size %d, config %+v; written: size %d, config %+v", read.Size(), read.Config(), image.Size(), image.Config())
	}
	vm := boot(t, read, linux.Config{})
	if got := sh(t, vm, `echo "$(id -u) $GREETING $(pwd)"; cat /data/keep`); got != "1000 hello /work/made\nfrom the first layer\n" {
		t.Errorf("a program of the image read from memory: %q", got)
	}
	if err := read.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
}

// Read refuses what is no converted image, and the file of an image
// another version of go-linux converted another way.
func TestReadRefusesWhatIsNoConvertedImage(t *testing.T) {
	image := load(t, ocitest.Archived(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.TestImage(t)})), options(t))
	var file bytes.Buffer
	if _, err := image.WriteTo(&file); err != nil {
		t.Fatal(err)
	}
	// The conversion is the u64 before the trailer's last 15 bytes.
	other := bytes.Clone(file.Bytes())
	at := len(other) - len("go-linux image\n") - 8
	binary.LittleEndian.PutUint64(other[at:], binary.LittleEndian.Uint64(other[at:])+1)

	for name, data := range map[string][]byte{
		"empty":            nil,
		"no image":         []byte(strings.Repeat("not an image ", 100)),
		"file system only": file.Bytes()[:image.Size()],
		"other conversion": other,
	} {
		if _, err := oci.Read(bytes.NewReader(data), int64(len(data))); err == nil {
			t.Errorf("%s: Read succeeded", name)
		} else if name == "other conversion" && !errors.Is(err, oci.ErrConversion) {
			t.Errorf("%s: %v, want the conversion named", name, err)
		}
	}
}
