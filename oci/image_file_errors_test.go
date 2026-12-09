package oci_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/goccy/go-linux/internal/ocitest"
	"github.com/goccy/go-linux/oci"
)

// errFull is the error of a writer that has no room left.
var errFull = errors.New("no room left")

// roomFor is a writer of room bytes, which fails once they are taken.
type roomFor struct {
	room    int
	written bytes.Buffer
}

func (w *roomFor) Write(p []byte) (int, error) {
	n := min(len(p), w.room)
	w.room -= n
	w.written.Write(p[:n])
	if n < len(p) {
		return n, errFull
	}
	return n, nil
}

// WriteTo passes on the error of a writer that fails, in the file
// system or in what follows it, and counts what the writer took.
func TestImageWriteToReportsAWriterThatFails(t *testing.T) {
	image := load(t, layoutOfImage(t, plainImage(t, ocitest.ARM64, "written out")), options(t))
	for name, room := range map[string]int{
		"no room":                   0,
		"room for the file system":  int(image.Size()),
		"room for part of the rest": int(image.Size()) + 3,
	} {
		w := &roomFor{room: room}
		n, err := image.WriteTo(w)
		if !errors.Is(err, errFull) || n != int64(room) || w.written.Len() != room {
			t.Errorf("%s: WriteTo wrote %d bytes (the writer took %d of %d), %v", name, n, w.written.Len(), room, err)
		}
	}
}

// Read refuses a converted image's file whose end is not what WriteTo
// writes: a size larger than what the reader holds, a configuration
// longer than the file, and one that is not JSON.
func TestReadRefusesABrokenTrailer(t *testing.T) {
	image := load(t, layoutOfImage(t, plainImage(t, ocitest.ARM64, "read back")), options(t))
	var file bytes.Buffer
	if _, err := image.WriteTo(&file); err != nil {
		t.Fatal(err)
	}
	// The file ends with the configuration, its length (u64), the
	// conversion (u64) and a line of 15 bytes.
	end := file.Len() - 15 - 16
	length := int(binary.LittleEndian.Uint64(file.Bytes()[end:]))
	if start := end - length; file.Bytes()[start] != '{' {
		t.Fatalf("the configuration does not end the file: %q", file.Bytes()[start:end])
	}
	longer := bytes.Clone(file.Bytes())
	binary.LittleEndian.PutUint64(longer[end:], uint64(len(longer)))
	notJSON := bytes.Clone(file.Bytes())
	notJSON[end-length] = '['

	for name, c := range map[string]struct {
		data []byte
		size int64
	}{
		"a size beyond the reader's bytes":        {file.Bytes(), int64(file.Len()) + 100},
		"a configuration longer than the file":    {longer, int64(len(longer))},
		"a configuration that is not JSON":        {notJSON, int64(len(notJSON))},
		"the file without its configuration line": {file.Bytes()[:file.Len()-1], int64(file.Len() - 1)},
	} {
		if read, err := oci.Read(bytes.NewReader(c.data), c.size); err == nil {
			t.Errorf("%s: Read made an image of %d bytes, %+v", name, read.Size(), read.Config())
		}
	}
	// The file as it was written is an image.
	if _, err := oci.Read(bytes.NewReader(file.Bytes()), int64(file.Len())); err != nil {
		t.Errorf("the file as written: %v", err)
	}
}
