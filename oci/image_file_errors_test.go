package oci_test

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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

// Read refuses a converted image's file whose rest is not what WriteTo
// writes after the file system: a configuration longer than the file or
// than any, one that is not JSON, and a file cut short. It takes a file
// with more after it, which is no part of it, and a file of the host.
func TestReadRefusesABrokenTrailer(t *testing.T) {
	image := load(t, layoutOfImage(t, plainImage(t, ocitest.ARM64, "read back")), options(t))
	var file bytes.Buffer
	if _, err := image.WriteTo(&file); err != nil {
		t.Fatal(err)
	}
	// The file system is followed by a line of 15 bytes, the conversion
	// (u64), the configuration's length (u64) and the configuration.
	lengthAt := int(image.Size()) + 15 + 8
	start := lengthAt + 8
	if length := int(binary.LittleEndian.Uint64(file.Bytes()[lengthAt:])); start+length != file.Len() || file.Bytes()[start] != '{' {
		t.Fatalf("the configuration does not end the file: %q", file.Bytes()[start:])
	}
	longer := bytes.Clone(file.Bytes())
	binary.LittleEndian.PutUint64(longer[lengthAt:], uint64(len(longer)))
	largest := bytes.Clone(file.Bytes())
	binary.LittleEndian.PutUint64(largest[lengthAt:], 1<<40)
	notJSON := bytes.Clone(file.Bytes())
	notJSON[start] = '['

	for name, data := range map[string][]byte{
		"a configuration longer than the file":  longer,
		"a configuration larger than any":       largest,
		"a configuration that is not JSON":      notJSON,
		"the file cut within its configuration": file.Bytes()[:file.Len()-1],
		"the file cut before its configuration": file.Bytes()[:start-1],
	} {
		if read, err := oci.Read(bytes.NewReader(data)); err == nil {
			t.Errorf("%s: Read made an image of %d bytes, %+v", name, read.Size(), read.Config())
		}
	}
	// The file as it was written is an image, with more after it too.
	for name, data := range map[string][]byte{
		"the file as written":      file.Bytes(),
		"the file with more after": append(bytes.Clone(file.Bytes()), "more"...),
	} {
		if read, err := oci.Read(bytes.NewReader(data)); err != nil || read.Size() != image.Size() {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A file of the host, as it is.
	name := filepath.Join(t.TempDir(), "image")
	if err := os.WriteFile(name, file.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // read only
	if read, err := oci.Read(f); err != nil || !reflect.DeepEqual(read.Config(), image.Config()) {
		t.Errorf("an *os.File: %v", err)
	}
}

// eofAtEnd is a reader that says io.EOF with every read that reaches its
// end, as io.ReaderAt lets one, filled or not.
type eofAtEnd struct{ data []byte }

func (r eofAtEnd) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[off:])
	if off+int64(n) == int64(len(r.data)) {
		return n, io.EOF
	}
	return n, nil
}

// Read takes a reader that says io.EOF with the read of the file's end;
// it names the file of an earlier go-linux (the configuration before
// its length, the conversion and the line that ended the file) by its
// conversion; and it refuses a file system of no blocks.
func TestReadTellsWhatItReads(t *testing.T) {
	image := load(t, layoutOfImage(t, plainImage(t, ocitest.ARM64, "told")), options(t))
	var file bytes.Buffer
	if _, err := image.WriteTo(&file); err != nil {
		t.Fatal(err)
	}
	if read, err := oci.Read(eofAtEnd{file.Bytes()}); err != nil || read.Size() != image.Size() {
		t.Errorf("a reader that says io.EOF at the end: %v", err)
	}

	raw, err := json.Marshal(image.Config())
	if err != nil {
		t.Fatal(err)
	}
	earlier := append(bytes.Clone(file.Bytes()[:image.Size()]), raw...)
	earlier = binary.LittleEndian.AppendUint64(earlier, uint64(len(raw)))
	earlier = binary.LittleEndian.AppendUint64(earlier, 5)
	earlier = append(earlier, "go-linux image\n"...)
	if _, err := oci.Read(bytes.NewReader(earlier)); !errors.Is(err, oci.ErrConversion) {
		t.Errorf("a file of conversion 5: %v, want ErrConversion", err)
	}

	// A superblock of no blocks would have what follows it read from the
	// file's start.
	noBlocks := bytes.Clone(file.Bytes())
	binary.LittleEndian.PutUint32(noBlocks[1024+36:], 0)
	if read, err := oci.Read(bytes.NewReader(noBlocks)); err == nil {
		t.Errorf("a file system of no blocks: an image of %d bytes", read.Size())
	}
	// The message is the subject here: it names the file system, not
	// what follows it.
	if _, err := oci.Read(bytes.NewReader(file.Bytes()[:image.Size()-1])); err == nil || !strings.Contains(err.Error(), "file system is cut short") {
		t.Errorf("a file system cut short: %v", err)
	}
}
