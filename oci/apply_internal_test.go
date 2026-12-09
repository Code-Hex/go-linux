package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/goccy/go-linux/internal/rootfs"
)

// A gzip layer is read to its end, after the archive in it: its
// checksum is held against what it gave, so a layer whose archive reads
// well and whose checksum is wrong is refused.
func TestApplyReadsAGzipLayerToItsEnd(t *testing.T) {
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	content := []byte("hello\n")
	if err := tw.WriteHeader(&tar.Header{Name: "a", Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var layer bytes.Buffer
	zw := gzip.NewWriter(&layer)
	if _, err := zw.Write(archive.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	// The trailer of gzip is the CRC-32 of the content and its size.
	wrong := bytes.Clone(layer.Bytes())
	wrong[len(wrong)-8] ^= 0xff
	for name, c := range map[string]struct {
		data []byte
		want error
	}{
		"a whole layer":          {layer.Bytes(), nil},
		"a layer's checksum off": {wrong, gzip.ErrChecksum},
	} {
		out, err := os.CreateTemp(t.TempDir(), "image")
		if err != nil {
			t.Fatal(err)
		}
		tree, err := rootfs.New(out)
		if err != nil {
			t.Fatal(err)
		}
		err = apply(tree, func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(c.data)), nil })
		if (c.want == nil && err != nil) || !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
		if err := errors.Join(tree.Close(), out.Close()); err != nil {
			t.Error(err)
		}
	}
}
