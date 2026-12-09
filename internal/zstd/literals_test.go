package zstd

import (
	"errors"
	"io"
	"strings"
	"testing"
)

// TestRawAndRLELiterals pins that raw and RLE literals sections are
// read in each of the three sizes of their header.
func TestRawAndRLELiterals(t *testing.T) {
	long := strings.Repeat("0123456789", 500)
	for _, test := range []struct {
		name     string
		literals []byte
		want     string
	}{
		{"raw, 5-bit size", rawLiterals("abc"), "abc"},
		{"raw, 12-bit size", rawLiterals(long[:40]), long[:40]},
		{"raw, 20-bit size", rawLiterals(long), long},
		{"RLE, 5-bit size", rleLiterals('x', 5), "xxxxx"},
		{"RLE, 12-bit size", rleLiterals('y', 300), strings.Repeat("y", 300)},
		{"RLE, 20-bit size", rleLiterals('z', 70000), strings.Repeat("z", 70000)},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := decode(frame(compressedBlock(true, test.literals, noSequences)))
			if err != nil || got != test.want {
				t.Errorf("read %d bytes, %v; want %d bytes", len(got), err, len(test.want))
			}
		})
	}
}

// abText is literals that abTree codes.
const abText = "abbaabbbaaabbaab"

// huffmanLiterals returns a compressed literals section of text, a
// string of 'a' and 'b', coded with abTree in the size format.
func huffmanLiterals(format int, text string) []byte {
	streams := fourStreams(text)
	if format == 0 {
		streams = abStream(text)
	}
	b := huffmanLiteralsHeader(compressedLiteralsType, format, len(text), len(abTree)+len(streams))
	return append(append(b, abTree...), streams...)
}

// TestHuffmanLiterals pins that Huffman coded literals are read as one
// stream and as four streams in each size of their header.
func TestHuffmanLiterals(t *testing.T) {
	for _, test := range []struct {
		name   string
		format int
		text   string
	}{
		{"one stream", 0, abText},
		{"four streams, 10-bit sizes", 1, abText},
		{"four streams, 14-bit sizes", 2, abText},
		{"four streams, 18-bit sizes", 3, abText},
		// The last of four streams holds fewer literals than the
		// others.
		{"four streams, the last shorter", 1, abText[:14]},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := decode(frame(compressedBlock(true, huffmanLiterals(test.format, test.text), noSequences)))
			if err != nil || got != test.text {
				t.Errorf("read %q, %v; want %q", got, err, test.text)
			}
		})
	}
}

// TestTreelessLiterals pins that treeless literals are coded with the
// Huffman tree of the block before them in the frame, and that a tree
// does not reach into the next frame.
func TestTreelessLiterals(t *testing.T) {
	const text = "bbabbaaa"
	streams := fourStreams(text)
	treeless := append(huffmanLiteralsHeader(treelessLiteralsType, 1, len(text), len(streams)), streams...)

	got, err := decode(frame(
		compressedBlock(false, huffmanLiterals(1, abText), noSequences),
		compressedBlock(true, treeless, noSequences),
	))
	if want := abText + text; err != nil || got != want {
		t.Errorf("read %q, %v; want %q", got, err, want)
	}

	first := frame(compressedBlock(true, huffmanLiterals(1, abText), noSequences))
	wantDefect(t, first+frame(compressedBlock(true, treeless, noSequences)),
		malformedAt(len(first)+firstBlock+3))
}

// inBlock returns a frame of one compressed block of the body.
func inBlock(body ...[]byte) string {
	return frame(compressedBlock(true, body...))
}

// fourStreamLiterals returns a compressed literals section of
// regenerated literals in the four streams, coded with abTree.
func fourStreamLiterals(regenerated int, streams [4][]byte) []byte {
	body := joinStreams(streams)
	b := huffmanLiteralsHeader(compressedLiteralsType, 1, regenerated, len(abTree)+len(body))
	return append(append(b, abTree...), body...)
}

// Where, in the input, the tree of a literals section with a 3-byte
// header in a frame's first block starts, where abTree ends there, and
// where the streams of four-stream literals start after the jump table.
var (
	treeAt    = firstBlock + 3
	afterTree = treeAt + len(abTree)
	streamsAt = afterTree + 6
)

// TestLiteralsDefects pins how a Reader rejects a defective literals
// section: what it names and where.
func TestLiteralsDefects(t *testing.T) {
	// withStream returns four-stream literals of abText, 4 to a
	// stream, with stream i replaced.
	withStream := func(i int, stream []byte) []byte {
		var s [4][]byte
		for j := range s {
			s[j] = abStream(abText[j*4 : j*4+4])
		}
		s[i] = stream
		return fourStreamLiterals(len(abText), s)
	}

	for _, test := range []struct {
		name  string
		input string
		want  defect
	}{
		{"no literals section", inBlock(), truncatedAt(firstBlock)},
		{"a 12-bit raw size cut short", inBlock([]byte{0x04}), truncatedAt(firstBlock + 1)},
		{"a 20-bit raw size cut short", inBlock([]byte{0x0c, 0x00}), truncatedAt(firstBlock + 1)},
		{"RLE literals over 128 KiB", inBlock(rleLiterals('x', 128<<10+1)), malformedAt(firstBlock + 3)},
		{"raw literals past the block", inBlock(literalsHeader(rawLiteralsType, 10), []byte("abc")), malformedAt(firstBlock + 1)},
		{"RLE literals without their byte", inBlock(literalsHeader(rleLiteralsType, 5)), malformedAt(firstBlock + 1)},
		{"a one-stream Huffman header cut short", inBlock(huffmanLiteralsHeader(compressedLiteralsType, 0, 4, 4)[:2]), truncatedAt(firstBlock + 1)},
		{"a 14-bit Huffman header cut short", inBlock(huffmanLiteralsHeader(compressedLiteralsType, 2, 4, 4)[:3]), truncatedAt(firstBlock + 1)},
		{"an 18-bit Huffman header cut short", inBlock(huffmanLiteralsHeader(compressedLiteralsType, 3, 4, 4)[:4]), truncatedAt(firstBlock + 1)},
		{"Huffman literals over 128 KiB", inBlock(huffmanLiteralsHeader(compressedLiteralsType, 3, 128<<10+1, 0)), malformedAt(firstBlock + 5)},
		{"Huffman literals past the block", inBlock(huffmanLiteralsHeader(compressedLiteralsType, 0, 4, 100)), truncatedAt(firstBlock + 3)},
		{
			"a Huffman tree larger than its literals",
			inBlock(huffmanLiteralsHeader(compressedLiteralsType, 0, 1, 1), directWeights(1), []byte{0x01}),
			malformedAt(treeAt),
		},
		{
			"treeless literals first in a frame",
			inBlock(huffmanLiteralsHeader(treelessLiteralsType, 0, 1, 1), []byte{0x01}),
			malformedAt(treeAt),
		},
		{
			"a one-stream Huffman stream ending in a zero byte",
			inBlock(huffmanLiteralsHeader(compressedLiteralsType, 0, 2, len(abTree)+1), abTree, []byte{0x00}),
			malformedAt(afterTree),
		},
		{
			// The bits of two literals, and of the two bytes
			// before the stream, which its reader may take too.
			"a one-stream Huffman stream out of bits",
			inBlock(huffmanLiteralsHeader(compressedLiteralsType, 0, 40, len(abTree)+1), abTree, abStream("ab")),
			malformedAt(anywhere),
		},
		{
			"a jump table cut short",
			inBlock(huffmanLiteralsHeader(compressedLiteralsType, 1, 8, len(abTree)+3), abTree, []byte{1, 0, 1}),
			truncatedAt(afterTree),
		},
		{
			"stream sizes past the literals",
			inBlock(huffmanLiteralsHeader(compressedLiteralsType, 1, 8, len(abTree)+10), abTree, []byte{0xff, 0, 1, 0, 1, 0, 1, 1, 1, 1}),
			truncatedAt(streamsAt),
		},
		// Each stream of abText is one byte.
		{"stream 1 ending in a zero byte", inBlock(withStream(0, []byte{0x00})), malformedAt(streamsAt)},
		{"stream 2 ending in a zero byte", inBlock(withStream(1, []byte{0x00})), malformedAt(streamsAt + 1)},
		{"stream 3 ending in a zero byte", inBlock(withStream(2, []byte{0x00})), malformedAt(streamsAt + 2)},
		{"stream 4 ending in a zero byte", inBlock(withStream(3, []byte{0x00})), malformedAt(streamsAt + 3)},
	} {
		t.Run(test.name, func(t *testing.T) {
			wantDefect(t, test.input, test.want)
		})
	}
}

// TestHuffmanStreamsOutOfBits pins that a Reader finds out which of
// four Huffman streams holds fewer bits than its literals. A stream's
// reader may also take the two bytes before the stream, as the tree
// ignores the bits it does not need, so it runs out there.
func TestHuffmanStreamsOutOfBits(t *testing.T) {
	// 80 'a's, 20 to a stream: the 3 bytes of a stream that holds its
	// 20 literals, and a stream of none, which ends at its 17th
	// literal, after the 16 bits of the bytes before it.
	as := make([]field, 20)
	for i := range as {
		as[i] = field{0, 1}
	}
	full := reverseStream(as...)
	empty := []byte{0x01}
	for i := range 4 {
		streams := [4][]byte{full, full, full, full}
		streams[i] = empty
		start := streamsAt + i*len(full)
		wantDefect(t, inBlock(fourStreamLiterals(80, streams)), malformedAt(start-2))
	}
}

// treeLiterals returns a compressed literals section of one literal
// whose tree description is tree, followed by after.
func treeLiterals(tree []byte, after ...byte) []byte {
	b := huffmanLiteralsHeader(compressedLiteralsType, 0, 1, len(tree)+len(after))
	return append(append(b, tree...), after...)
}

// FSE table descriptions of the Huffman weights. RFC 4.1.1.
var (
	// oneWeightFSE gives all 32 states of a 5-bit table to weight 0;
	// none of them reads a bit to go to the next state.
	oneWeightFSE = forwardStream(field{0, 4}, field{63, 6})
	// twoWeightsFSE gives 16 states each to weights 0 and 1; each
	// state reads one bit to go to the next.
	twoWeightsFSE = forwardStream(field{0, 4}, field{17, 5}, field{31, 5})
)

// fseWeights returns a Huffman tree description of weights coded with
// the FSE table description, in the bit stream. RFC 4.2.1.2.
func fseWeights(description, stream []byte) []byte {
	b := []byte{byte(len(description) + len(stream))}
	return append(append(b, description...), stream...)
}

// weightsStream returns a stream of FSE coded weights of a 5-bit table:
// the two initial states, then n one-bit steps.
func weightsStream(n int) []byte {
	fields := []field{{0, 5}, {0, 5}}
	for range n {
		fields = append(fields, field{0, 1})
	}
	return reverseStream(fields...)
}

// TestHuffmanTreeDefects pins how a Reader rejects a defective Huffman
// tree description: what it names and where.
func TestHuffmanTreeDefects(t *testing.T) {
	// The tree's first byte, and the byte after it.
	tree := treeAt
	for _, test := range []struct {
		name     string
		literals []byte
		want     defect
	}{
		{"no tree", huffmanLiteralsHeader(compressedLiteralsType, 0, 1, 0), truncatedAt(tree)},
		{"a weight over 12", treeLiterals(directWeights(13), 0), malformedAt(tree + 2)},
		{"no weight but zero", treeLiterals(directWeights(0), 0), malformedAt(tree + 2)},
		// Weight 12 takes a table of 12 bits; the most is 11.
		{"a tree deeper than 11 bits", treeLiterals(directWeights(12), 0), malformedAt(tree + 2)},
		// 2+2+1 leaves 3 of a table of 8: no weight fills it.
		{"weights no last weight completes", treeLiterals(directWeights(2, 2, 1), 0), malformedAt(tree + 3)},
		// Weight 2, and the implied last weight 2: no symbols of
		// weight 1, where a tree needs an even number of two or more.
		{"no symbols of weight 1", treeLiterals(directWeights(2), 0), malformedAt(tree + 2)},
		{
			"an FSE accuracy log over 6",
			treeLiterals(fseWeights(forwardStream(field{2, 4}, field{0, 12}), nil), 0),
			malformedAt(anywhere),
		},
		{"FSE coded weights past the block", treeLiterals([]byte{50}, oneWeightFSE[0], oneWeightFSE[1], 0), truncatedAt(tree + 1)},
		{
			"FSE coded weights ending in a zero byte",
			treeLiterals(fseWeights(oneWeightFSE, []byte{0x00})),
			malformedAt(tree + 1 + len(oneWeightFSE)),
		},
		{"FSE coded weights without a first state", treeLiterals(fseWeights(oneWeightFSE, []byte{0x01})), truncatedAt(anywhere)},
		{"FSE coded weights without a second state", treeLiterals(fseWeights(oneWeightFSE, reverseStream(field{0, 5}))), truncatedAt(anywhere)},
		// A tree has at most 255 coded weights. The streams end at the
		// first and at the second state of a step, and the states of
		// the one-weight table never run out of bits.
		{"254 FSE coded weights and more", treeLiterals(fseWeights(twoWeightsFSE, weightsStream(254))), malformedAt(anywhere)},
		{"255 FSE coded weights and more", treeLiterals(fseWeights(twoWeightsFSE, weightsStream(255))), malformedAt(anywhere)},
		{"endless FSE coded weights", treeLiterals(fseWeights(oneWeightFSE, weightsStream(0))), malformedAt(anywhere)},
	} {
		t.Run(test.name, func(t *testing.T) {
			wantDefect(t, inBlock(test.literals), test.want)
		})
	}

	// Weights given directly that the block cuts short are reported
	// as the input ending, with no offset.
	_, err := decode(inBlock(treeLiterals([]byte{0x82, 0x10})))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("direct weights cut short: %v, want an unexpected end", err)
	}
}
