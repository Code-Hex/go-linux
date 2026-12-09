package zstd

import (
	"errors"
	"io"
	"strings"
	"testing"
)

// This file builds zstd streams piece by piece, as RFC 8878 lays them
// out, for the tests that need a stream no compressor makes: one with a
// rare but valid encoding, or one with a defect at a known place.

// header is a frame header: the magic number, a descriptor that gives
// no content size, no checksum and no dictionary, and a window
// descriptor of 1 MiB. RFC 3.1.1.1.
const header = "\x28\xb5\x2f\xfd\x00\x50"

// firstBlock is where the data of a frame's first block starts in the
// input: after the frame header and the block header.
const firstBlock = len(header) + 3

// Block types. RFC 3.1.1.2.2.
const (
	rawBlockType        = 0
	rleBlockType        = 1
	compressedBlockType = 2
	reservedBlockType   = 3
)

// frame returns a frame of header and the blocks.
func frame(blocks ...[]byte) string {
	b := []byte(header)
	for _, blk := range blocks {
		b = append(b, blk...)
	}
	return string(b)
}

// blockHeader returns the header of a block. RFC 3.1.1.2.
func blockHeader(last bool, typ, size int) []byte {
	h := size<<3 | typ<<1
	if last {
		h |= 1
	}
	return []byte{byte(h), byte(h >> 8), byte(h >> 16)}
}

// rawBlock returns a block that holds data as it is.
func rawBlock(last bool, data string) []byte {
	return append(blockHeader(last, rawBlockType, len(data)), data...)
}

// compressedBlock returns a compressed block of the sections, which
// are a literals section and a sequences section when well formed.
// RFC 3.1.1.3.
func compressedBlock(last bool, sections ...[]byte) []byte {
	var body []byte
	for _, s := range sections {
		body = append(body, s...)
	}
	return append(blockHeader(last, compressedBlockType, len(body)), body...)
}

// Literals block types. RFC 3.1.1.3.1.1.
const (
	rawLiteralsType        = 0
	rleLiteralsType        = 1
	compressedLiteralsType = 2
	treelessLiteralsType   = 3
)

// literalsHeader returns the header of a raw or RLE literals section
// of size bytes, in the shortest of its three forms. RFC 3.1.1.3.1.1.
func literalsHeader(typ, size int) []byte {
	switch {
	case size < 1<<5:
		return []byte{byte(size<<3 | typ)}
	case size < 1<<12:
		return []byte{byte(size<<4 | 1<<2 | typ), byte(size >> 4)}
	default:
		return []byte{byte(size<<4 | 3<<2 | typ), byte(size >> 4), byte(size >> 12)}
	}
}

// rawLiterals returns a literals section that holds s as it is.
func rawLiterals(s string) []byte {
	return append(literalsHeader(rawLiteralsType, len(s)), s...)
}

// rleLiterals returns a literals section of c repeated n times.
func rleLiterals(c byte, n int) []byte {
	return append(literalsHeader(rleLiteralsType, n), c)
}

// huffmanLiteralsHeader returns the header of a compressed or treeless
// literals section in the size format: 0 for one Huffman stream, 1, 2
// or 3 for four streams with sizes of 10, 14 or 18 bits. compressed
// counts the Huffman tree description of a compressed section.
// RFC 3.1.1.3.1.1.
func huffmanLiteralsHeader(typ, format, regenerated, compressed int) []byte {
	first := byte(typ | format<<2 | (regenerated&0xf)<<4)
	switch format {
	case 0, 1:
		return []byte{first, byte(regenerated>>4&0x3f | compressed<<6), byte(compressed >> 2)}
	case 2:
		return []byte{first, byte(regenerated >> 4), byte(regenerated>>12&3 | compressed<<2), byte(compressed >> 6)}
	default:
		return []byte{first, byte(regenerated >> 4), byte(regenerated>>12&0x3f | compressed<<6), byte(compressed >> 2), byte(compressed >> 10)}
	}
}

// directWeights returns a Huffman tree description that gives the
// weights of the symbols from 0 directly, 4 bits each; the weight of
// the symbol after the last is implied. RFC 4.2.1.1.
func directWeights(weights ...uint8) []byte {
	b := []byte{byte(127 + len(weights))}
	for i := 0; i < len(weights); i += 2 {
		w := weights[i] << 4
		if i+1 < len(weights) {
			w |= weights[i+1]
		}
		b = append(b, w)
	}
	return b
}

// abTree is a Huffman tree description of two symbols, 'a' and 'b',
// each coded in one bit: 'a' as 0, 'b' as 1.
var abTree = func() []byte {
	weights := make([]uint8, 'a'+1)
	weights['a'] = 1
	return directWeights(weights...)
}()

// abStream returns a Huffman stream of s, a string of 'a' and 'b',
// coded with abTree.
func abStream(s string) []byte {
	fields := make([]field, len(s))
	for i := range s {
		fields[i] = field{uint64(s[i] - 'a'), 1}
	}
	return reverseStream(fields...)
}

// fourStreams returns the jump table and the four Huffman streams of
// literals made of 'a' and 'b', coded with abTree. RFC 3.1.1.3.1.6.
func fourStreams(s string) []byte {
	n := (len(s) + 3) / 4
	var streams [4][]byte
	for i := range streams {
		streams[i] = abStream(s[min(i*n, len(s)):min((i+1)*n, len(s))])
	}
	return joinStreams(streams)
}

// joinStreams returns the jump table and the streams after it.
func joinStreams(streams [4][]byte) []byte {
	var b []byte
	for _, s := range streams[:3] {
		b = append(b, byte(len(s)), byte(len(s)>>8))
	}
	for _, s := range streams {
		b = append(b, s...)
	}
	return b
}

// Compression modes of the sequence code tables. RFC 3.1.1.3.2.1.1.
const (
	predefinedMode = 0
	rleMode        = 1
	fseMode        = 2
	repeatMode     = 3
)

// sequencesHeader returns the number of sequences and the compression
// modes of the literal length, offset and match length tables.
// RFC 3.1.1.3.2.1.
func sequencesHeader(n int, literalMode, offsetMode, matchMode byte) []byte {
	var b []byte
	switch {
	case n < 128:
		b = []byte{byte(n)}
	case n < 0x7f00:
		b = []byte{byte(n>>8 + 128), byte(n)}
	default:
		b = []byte{255, byte(n - 0x7f00), byte((n - 0x7f00) >> 8)}
	}
	return append(b, literalMode<<6|offsetMode<<4|matchMode<<2)
}

// rleSequences returns a sequences section of n sequences whose codes
// are all the same: a literal length, an offset and a match length
// code, each table in RLE mode, so that a sequence reads only the
// extra bits of its codes from the stream. RFC 3.1.1.3.2.1.
func rleSequences(n int, literalCode, offsetCode, matchCode byte, stream []byte) []byte {
	b := sequencesHeader(n, rleMode, rleMode, rleMode)
	b = append(b, literalCode, offsetCode, matchCode)
	return append(b, stream...)
}

// noSequences is a sequences section of no sequences.
var noSequences = []byte{0}

// field is a value of width bits in a bit stream.
type field struct {
	value uint64
	width int
}

// reverseStream returns a bit stream that a reader going backward from
// its last byte reads the fields from, in order: the highest set bit of
// the last byte marks the start, and each field follows from its
// highest bit on. FSE and Huffman coded streams are read so.
// RFC 4.1 and 4.2.2.
func reverseStream(fields ...field) []byte {
	bits := []byte{1}
	for _, f := range fields {
		for i := f.width - 1; i >= 0; i-- {
			bits = append(bits, byte(f.value>>i&1))
		}
	}
	bits = append(make([]byte, (8-len(bits)%8)%8), bits...)
	out := make([]byte, len(bits)/8)
	for i := range out {
		var b byte
		for _, bit := range bits[i*8 : i*8+8] {
			b = b<<1 | bit
		}
		out[len(out)-1-i] = b
	}
	return out
}

// forwardStream returns a bit stream that a reader going forward reads
// the fields from, in order, each from its lowest bit; the stream is
// padded with zero bits to whole bytes. RFC 4.1.1.
func forwardStream(fields ...field) []byte {
	var out []byte
	n := 0
	for _, f := range fields {
		for i := 0; i < f.width; i++ {
			if n%8 == 0 {
				out = append(out, 0)
			}
			out[n/8] |= byte(f.value>>i&1) << (n % 8)
			n++
		}
	}
	return out
}

// decode returns what a Reader decompresses from input, and its error.
func decode(input string) (string, error) {
	got, err := io.ReadAll(NewReader(strings.NewReader(input)))
	return string(got), err
}

// anywhere stands for an offset a test does not pin: where a bit
// reader had got to when it found a stream exhausted, which depends on
// how far it reads ahead.
const anywhere = -1

// defect is how a Reader should fail: on an input that ends too early,
// or on a malformed input, reported at an offset in the input.
//
// A Reader's error tells only by its text which defect it found, so
// the tests tell defects apart by the offsets, and name the defect in
// their own names.
type defect struct {
	truncated bool
	at        int
}

// truncatedAt is the failure on an input that ends too early, reported
// at at.
func truncatedAt(at int) defect { return defect{truncated: true, at: at} }

// malformedAt is the failure on a malformed input, reported at at.
func malformedAt(at int) defect { return defect{at: at} }

// wantDefect decompresses input and reports when the Reader does not
// fail with the defect.
func wantDefect(t *testing.T, input string, want defect) {
	t.Helper()
	wantDefectFrom(t, strings.NewReader(input), want)
}

// wantDefectFrom is wantDefect for an input read from r.
func wantDefectFrom(t *testing.T, r io.Reader, want defect) {
	t.Helper()
	_, err := io.ReadAll(NewReader(r))
	var ze *zstdError
	if !errors.As(err, &ze) {
		t.Fatalf("error %v, want a decompression error", err)
	}
	if truncated := errors.Is(err, io.ErrUnexpectedEOF); truncated != want.truncated {
		t.Errorf("error %v: an unexpected end of the input is %v, want %v", err, truncated, want.truncated)
	}
	if want.at != anywhere && ze.offset != int64(want.at) {
		t.Errorf("error %v at %d, want at %d", err, ze.offset, want.at)
	}
}
