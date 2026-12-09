package linux_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/fstest"

	linux "github.com/goccy/go-linux"
)

// snapshotMagic starts a snapshot file; the length of its header (u32)
// and the header, as JSON, follow it.
const snapshotMagic = "go-linux snapshot\n"

// snapshotFile is the file of a snapshot of a machine of the base
// system.
func snapshotFile(t *testing.T, config linux.Config) []byte {
	t.Helper()
	var file bytes.Buffer
	if _, err := snapshot(t, boot(t, config)).WriteTo(&file); err != nil {
		t.Fatal(err)
	}
	return file.Bytes()
}

// headerOf splits a snapshot file into its header, decoded, and the
// memory that follows it.
func headerOf(t *testing.T, file []byte) (map[string]any, []byte) {
	t.Helper()
	if !bytes.HasPrefix(file, []byte(snapshotMagic)) {
		t.Fatalf("a snapshot file starts with %q", file[:min(len(file), 32)])
	}
	rest := file[len(snapshotMagic):]
	size := binary.LittleEndian.Uint32(rest)
	decoder := json.NewDecoder(bytes.NewReader(rest[4 : 4+size]))
	decoder.UseNumber()
	var header map[string]any
	if err := decoder.Decode(&header); err != nil {
		t.Fatal(err)
	}
	return header, rest[4+size:]
}

// withHeader is a snapshot file of a header and the memory that
// follows it.
func withHeader(t *testing.T, header []byte, memory []byte) []byte {
	t.Helper()
	file := append([]byte(snapshotMagic), binary.LittleEndian.AppendUint32(nil, uint32(len(header)))...)
	return append(append(file, header...), memory...)
}

// errFull is the error of a writer that has no room left.
var errFull = errors.New("no room left")

// roomFor is a writer of room bytes, which fails once they are taken.
type roomFor struct{ room int }

func (w *roomFor) Write(p []byte) (int, error) {
	n := min(len(p), w.room)
	w.room -= n
	if n < len(p) {
		return n, errFull
	}
	return n, nil
}

// WriteTo passes on the error of a writer that fails, in the header or
// in the memory, and counts what the writer took.
func TestSnapshotWriteToReportsAWriterThatFails(t *testing.T) {
	snap := snapshot(t, boot(t, linux.Config{}))
	var file bytes.Buffer
	if _, err := snap.WriteTo(&file); err != nil {
		t.Fatal(err)
	}
	header := len(snapshotMagic) + 4 + int(binary.LittleEndian.Uint32(file.Bytes()[len(snapshotMagic):]))
	for name, room := range map[string]int{
		"no room":                               0,
		"room for the header":                   header,
		"room for the header and a run's start": header + 16,
		"room for all but a byte":               file.Len() - 1,
	} {
		n, err := snap.WriteTo(&roomFor{room: room})
		if !errors.Is(err, errFull) || n != int64(room) {
			t.Errorf("%s: WriteTo wrote %d bytes of %d, %v", name, n, room, err)
		}
	}
}

// ReadSnapshot refuses a file whose header is not one WriteTo writes.
// A file that ends early is io.ErrUnexpectedEOF in a part and io.EOF
// between two, and JSON that is broken a *json.SyntaxError; the others
// (nil kind) the package gives no structure to tell apart.
func TestReadSnapshotRefusesABrokenHeader(t *testing.T) {
	good := snapshotFile(t, linux.Config{})
	header, memory := headerOf(t, good)
	changed := func(key string, value any) []byte {
		h := map[string]any{}
		for k, v := range header {
			h[k] = v
		}
		h[key] = value
		raw, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		return withHeader(t, raw, memory)
	}
	runs, err := header["runs"].(json.Number).Int64()
	if err != nil {
		t.Fatal(err)
	}
	is := func(target error) func(error) bool { return func(err error) bool { return errors.Is(err, target) } }
	notJSON := func(err error) bool {
		var syntax *json.SyntaxError
		return errors.As(err, &syntax)
	}
	for name, c := range map[string]struct {
		file []byte
		kind func(error) bool
	}{
		// A header that would be read well but for its size.
		"a header larger than a megabyte":   {changed("padding", strings.Repeat("a", 2<<20)), nil},
		"a header longer than the file":     {withHeader(t, []byte(`{"version":1}`), nil)[:len(snapshotMagic)+10], is(io.ErrUnexpectedEOF)},
		"a header that is not JSON":         {withHeader(t, []byte(`{"version":`), memory), notJSON},
		"another version":                   {changed("version", 2), nil},
		"a negative number of runs":         {changed("runs", -1), nil},
		"more runs than the file has":       {changed("runs", runs+1), is(io.EOF)},
		"a mount path that is not absolute": {changed("mounts", []string{"mnt"}), nil},
		"a program path that is the root":   {changed("programs", []string{"/"}), nil},
	} {
		_, err := linux.ReadSnapshot(bytes.NewReader(c.file))
		if err == nil {
			t.Errorf("%s: ReadSnapshot accepted it", name)
		} else if c.kind != nil && !c.kind(err) {
			t.Errorf("%s: %v, an error of another kind", name, err)
		}
	}
	if _, err := linux.ReadSnapshot(bytes.NewReader(changed("version", 1))); err != nil {
		t.Errorf("the header written again as it was: %v", err)
	}
}

// A snapshot file keeps the paths of the machine's mounts and programs:
// a machine restored from it without them has the mounts detached and
// the programs' files removed, also a mount the guest had unmounted
// itself.
func TestSnapshotFileKeepsTheMachinesMountsAndPrograms(t *testing.T) {
	files := fstest.MapFS{"note": {Data: []byte("from the host\n")}}
	vm := boot(t, linux.Config{
		Mounts: []linux.Mount{{Path: "/mnt/kept", FS: files}, {Path: "/mnt/unmounted", FS: files}},
		Programs: []linux.Program{{Path: "/usr/bin/hosted", Run: func(context.Context, *linux.Process) int {
			return 0
		}}},
	})
	if got := output(t, vm, "umount /mnt/unmounted && cat /mnt/kept/note && hosted && echo ran"); got != "from the host\nran\n" {
		t.Fatalf("the saved machine: %q", got)
	}
	var file bytes.Buffer
	if _, err := snapshot(t, vm).WriteTo(&file); err != nil {
		t.Fatal(err)
	}
	read, err := linux.ReadSnapshot(&file)
	if err != nil {
		t.Fatal(err)
	}
	restored := restore(t, read, linux.Config{})
	got := output(t, restored, "cat /mnt/kept/note 2>/dev/null; mountpoint -q /mnt/kept || echo kept detached; mountpoint -q /mnt/unmounted || echo unmounted detached; ls /usr/bin/hosted 2>/dev/null || echo no program")
	if want := "kept detached\nunmounted detached\nno program\n"; got != want {
		t.Errorf("the restored machine:\n got %q\nwant %q", got, want)
	}
}
