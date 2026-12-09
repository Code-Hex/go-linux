package zstd

import (
	"errors"
	"io"
	"strings"
	"syscall"
	"testing"
)

// TestReaderReadByte pins that ReadByte yields the decompressed bytes
// one at a time and then io.EOF, and that it reports a stream cut
// short.
func TestReaderReadByte(t *testing.T) {
	r := NewReader(strings.NewReader(tests[0].compressed))
	var got []byte
	for {
		c, err := r.ReadByte()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, c)
	}
	if string(got) != tests[0].uncompressed {
		t.Errorf("read %q, want %q", got, tests[0].uncompressed)
	}

	r.Reset(strings.NewReader(tests[0].compressed[:20]))
	if c, err := r.ReadByte(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a stream cut short: read %q, %v; want an unexpected end", c, err)
	}
}

// TestErrorWrapsTheDefect pins that a decompression error wraps the
// error of the defect it reports.
func TestErrorWrapsTheDefect(t *testing.T) {
	_, err := decode("\x28\xb5\x2f\xfd")
	if inner := errors.Unwrap(err); !errors.Is(inner, io.ErrUnexpectedEOF) {
		t.Errorf("a header cut short: %v wraps %v, want an unexpected end", err, inner)
	}
}

// skippable returns a skippable frame of the magic number's low four
// bits, holding data. RFC 3.1.2.
func skippable(magic byte, data string) string {
	n := len(data)
	return string([]byte{0x50 | magic, 0x2a, 0x4d, 0x18, byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24)}) + data
}

// readerKinds are the two ways the Reader skips a skippable frame: by
// seeking past it, or by reading through it when the input cannot seek.
var readerKinds = []struct {
	name string
	of   func(string) io.Reader
}{
	{"seekable", func(s string) io.Reader { return strings.NewReader(s) }},
	{"not seekable", func(s string) io.Reader { return struct{ io.Reader }{strings.NewReader(s)} }},
	{"a Seeker that cannot seek", func(s string) io.Reader { return unseekable{strings.NewReader(s)} }},
}

// unseekable is an io.Seeker that cannot seek, as an *os.File of a pipe
// is.
type unseekable struct{ io.Reader }

func (unseekable) Seek(int64, int) (int64, error) { return 0, syscall.ESPIPE }

// TestSkippableFrames pins that skippable frames of any of their
// sixteen magic numbers are passed over, whatever they hold, between
// and after the frames that hold data, whether the input can seek or
// not; and that the offsets of errors after them count their bytes.
func TestSkippableFrames(t *testing.T) {
	input := skippable(0, "abc") + tests[0].compressed + skippable(0xf, "z") + skippable(7, "")
	for _, kind := range readerKinds {
		t.Run(kind.name, func(t *testing.T) {
			got, err := io.ReadAll(NewReader(kind.of(input)))
			if err != nil || string(got) != tests[0].uncompressed {
				t.Errorf("read %q, %v; want %q", got, err, tests[0].uncompressed)
			}

			// The descriptor of the frame after the skippable one,
			// which sets a reserved bit, is at 8+3+4.
			bad := skippable(0, "abc") + "\x28\xb5\x2f\xfd\x08\x50"
			wantDefectFrom(t, kind.of(bad), malformedAt(15))
		})
	}
}

// TestSkippableFrameDefects pins that a skippable frame cut short is
// reported where the input ends, whether the input can seek or not.
func TestSkippableFrameDefects(t *testing.T) {
	for _, kind := range readerKinds {
		t.Run(kind.name, func(t *testing.T) {
			wantDefectFrom(t, kind.of("\x50\x2a\x4d\x18\x05"), truncatedAt(4))
			wantDefectFrom(t, kind.of("\x50\x2a\x4d\x18\x05\x00\x00\x00ab"), truncatedAt(10))
		})
	}
}

// TestFrameHeaderDefects pins how a Reader rejects a defective frame
// header: what it names and where.
func TestFrameHeaderDefects(t *testing.T) {
	for _, test := range []struct {
		name  string
		input string
		want  defect
	}{
		{"no frame at all", "", truncatedAt(0)},
		{"a wrong magic number", "\x28\xb5\x2f\xfe\x00\x50", malformedAt(0)},
		{"no descriptor", "\x28\xb5\x2f\xfd", truncatedAt(4)},
		{"a reserved descriptor bit set", "\x28\xb5\x2f\xfd\x08\x50", malformedAt(4)},
		{"no window descriptor", "\x28\xb5\x2f\xfd\x00", truncatedAt(5)},
		{"a dictionary", "\x28\xb5\x2f\xfd\x01\x50\x07" + string(rawBlock(true, "abc")), malformedAt(5)},
		{"a second frame cut short", tests[0].compressed + "\x28\xb5", truncatedAt(len(tests[0].compressed))},
	} {
		t.Run(test.name, func(t *testing.T) {
			wantDefect(t, test.input, test.want)
		})
	}
}

// TestBlockDefects pins how a Reader rejects a defective block header
// or a block cut short.
func TestBlockDefects(t *testing.T) {
	for _, test := range []struct {
		name  string
		input string
		want  defect
	}{
		{"the reserved block type", frame(blockHeader(true, reservedBlockType, 0)), malformedAt(firstBlock)},
		{"a raw block cut short", frame(append(blockHeader(true, rawBlockType, 5), "ab"...)), truncatedAt(firstBlock)},
		{"an RLE block without its byte", frame(blockHeader(true, rleBlockType, 4)), truncatedAt(firstBlock)},
		{"a compressed block cut short", frame(append(blockHeader(true, compressedBlockType, 10), "abc"...)), truncatedAt(firstBlock)},
		// The frame's content size is held against its blocks at the
		// end of the block that tells.
		{"less content than the frame's size", "\x28\xb5\x2f\xfd\x20\x05" + string(rawBlock(true, "abc")), malformedAt(12)},
		{"more content than the frame's size", "\x28\xb5\x2f\xfd\x80\x50\x02\x00\x00\x00" + string(rawBlock(true, "abc")), malformedAt(16)},
	} {
		t.Run(test.name, func(t *testing.T) {
			wantDefect(t, test.input, test.want)
		})
	}
}

// TestFrameChecksum pins that the checksum after the last block of a
// frame is verified: the low 32 bits of the XXH64 of the content.
func TestFrameChecksum(t *testing.T) {
	// A descriptor that asks for a checksum, and a window of 1 MiB.
	const checksummed = "\x28\xb5\x2f\xfd\x04\x50"
	content := checksummed + string(rawBlock(true, "abc"))
	end := len(content)

	// XXH64("abc") is 0x44bc2cf5ad770999.
	if got, err := decode(content + "\x99\x09\x77\xad"); err != nil || got != "abc" {
		t.Errorf("the right checksum: read %q, %v; want \"abc\"", got, err)
	}
	wantDefect(t, content+"\x99\x09", truncatedAt(end))
	wantDefect(t, content+"\x01\x02\x03\x04", malformedAt(end))
}
