package zstd

import (
	"errors"
	"io"
	"strings"
	"testing"
)

// The sequences below use RLE mode tables of literal length code 0 (no
// literals), offset code 0 and match length code 0 (3 bytes), unless
// they say otherwise. With no literals before it, offset code 0 means
// the second repeated offset, which then swaps with the first: after a
// window of "abcd" the offsets 4 and 1 take turns, the first sequence
// copies "abc" and every later one "ccc". RFC 3.1.1.5.

// copies returns what n such sequences after "abcd" add to it.
func copies(n int) string {
	return "abc" + strings.Repeat("c", 3*(n-1))
}

// TestSequenceCounts pins that the number of sequences is read in each
// of the three sizes of its field.
func TestSequenceCounts(t *testing.T) {
	for _, n := range []int{1, 127, 128, 0x7eff, 0x7f00, 0x7f00 + 300} {
		input := frame(
			rawBlock(false, "abcd"),
			compressedBlock(true, rawLiterals(""), rleSequences(n, 0, 0, 0, []byte{0x01})),
		)
		got, err := decode(input)
		if want := "abcd" + copies(n); err != nil || got != want {
			t.Errorf("%d sequences: read %d bytes, %v; want %d", n, len(got), err, len(want))
		}
	}
}

// TestRepeatModeTables pins that a block may reuse the sequence code
// tables of the block before it in the frame, but not of a frame
// before.
func TestRepeatModeTables(t *testing.T) {
	reuse := compressedBlock(true, rawLiterals(""), sequencesHeader(1, repeatMode, repeatMode, repeatMode), []byte{0x01})
	input := frame(
		rawBlock(false, "abcd"),
		compressedBlock(false, rawLiterals(""), rleSequences(1, 0, 0, 0, []byte{0x01})),
		reuse,
	)
	if got, err := decode(input); err != nil || got != "abcd"+copies(2) {
		t.Errorf("read %q, %v; want %q", got, err, "abcd"+copies(2))
	}

	first := frame(
		rawBlock(false, "abcd"),
		compressedBlock(true, rawLiterals(""), rleSequences(1, 0, 0, 0, []byte{0x01})),
	)
	wantDefect(t, first+frame(reuse), malformedAt(len(first)+firstBlock+3))
}

// TestRepeatedOffsets pins how the offset values 1 to 3 pick a repeated
// offset, and how the repeated offsets move, with and without literals
// before the match. RFC 3.1.1.5.
func TestRepeatedOffsets(t *testing.T) {
	// The repeated offsets start as 1, 4 and 8. Offset code 1 reads one
	// bit: offset value 2 or 3.
	input := frame(
		rawBlock(false, "abcdefghijklmnop"),
		// One literal each. 'x', then value 3: the third offset, 8,
		// copies "jkl" and becomes the first (8, 1, 4). 'y', then
		// value 2: the second, 1, copies "yyy" and becomes the
		// first (1, 8, 4). "ZW" are left over.
		compressedBlock(false, rawLiterals("xyZW"), rleSequences(2, 1, 1, 0, reverseStream(field{1, 1}, field{0, 1}))),
		// No literals: the values mean one more. Value 2: the third
		// offset, 4, copies "yyZ" and becomes the first (4, 1, 8).
		// Value 3: the first less one, 3, copies "yyZ" and becomes
		// the first (3, 4, 1).
		compressedBlock(true, rawLiterals(""), rleSequences(2, 0, 1, 0, reverseStream(field{0, 1}, field{1, 1}))),
	)
	want := "abcdefghijklmnop" + "xjklyyyyZW" + "yyZyyZ"
	if got, err := decode(input); err != nil || got != want {
		t.Errorf("read %q, %v; want %q", got, err, want)
	}
}

// TestSequencesDefects pins how a Reader rejects a defective sequences
// section: what it names and where.
func TestSequencesDefects(t *testing.T) {
	// Where the sequences section starts after rawLiterals("").
	seqs := firstBlock + 1
	empty := rawLiterals("")
	predefined := sequencesHeader(1, predefinedMode, predefinedMode, predefinedMode)
	twoPredefined := sequencesHeader(2, predefinedMode, predefinedMode, predefinedMode)
	for _, test := range []struct {
		name  string
		input string
		want  defect
	}{
		{"a two-byte count cut short", inBlock(empty, []byte{0x80}), truncatedAt(seqs + 1)},
		{"no sequences section", inBlock(rawLiterals("abc")), truncatedAt(firstBlock + 4)},
		{"data after no sequences", inBlock(rawLiterals("abc"), noSequences, []byte{0xff}), malformedAt(firstBlock + 5)},
		{"a three-byte count cut short", inBlock(empty, []byte{0xff, 0x00}), truncatedAt(seqs + 1)},
		{"no compression modes", inBlock(empty, []byte{0x01}), truncatedAt(seqs + 1)},
		{"reserved mode bits set", inBlock(empty, []byte{0x01, 0x01}), malformedAt(seqs + 1)},
		{"no literal length RLE code", inBlock(empty, sequencesHeader(1, rleMode, predefinedMode, predefinedMode)), truncatedAt(seqs + 2)},
		{"no offset RLE code", inBlock(empty, sequencesHeader(1, predefinedMode, rleMode, predefinedMode)), truncatedAt(seqs + 2)},
		{"no match length RLE code", inBlock(empty, sequencesHeader(1, predefinedMode, predefinedMode, rleMode)), truncatedAt(seqs + 2)},
		// The codes go up to 35, 31 and 52.
		{"literal length code 36", inBlock(empty, sequencesHeader(1, rleMode, predefinedMode, predefinedMode), []byte{36}), malformedAt(seqs + 3)},
		{"offset code 32", inBlock(empty, sequencesHeader(1, predefinedMode, rleMode, predefinedMode), []byte{32}), malformedAt(seqs + 3)},
		{"match length code 53", inBlock(empty, sequencesHeader(1, predefinedMode, predefinedMode, rleMode), []byte{53}), malformedAt(seqs + 3)},
		{"repeat mode first in a frame", inBlock(empty, sequencesHeader(1, repeatMode, repeatMode, repeatMode), []byte{0x01}), malformedAt(seqs + 2)},
		{"a stream ending in a zero byte", inBlock(empty, rleSequences(1, 0, 0, 0, []byte{0x00})), malformedAt(seqs + 5)},
		// The predefined tables read states of 6, 5 and 6 bits.
		{"no literal length state", inBlock(empty, predefined, []byte{0x01}), truncatedAt(anywhere)},
		{"no offset state", inBlock(empty, predefined, reverseStream(field{0, 6})), truncatedAt(anywhere)},
		{"no match length state", inBlock(empty, predefined, reverseStream(field{0, 6}, field{0, 5})), truncatedAt(anywhere)},
		// Offset code 5, match length code 40 and literal length code
		// 20 read 5, 4 and 2 extra bits.
		{"no offset bits", inBlock(empty, rleSequences(1, 0, 5, 0, []byte{0x01})), truncatedAt(anywhere)},
		{"no match length bits", inBlock(empty, rleSequences(1, 0, 0, 40, []byte{0x01})), truncatedAt(anywhere)},
		{"no literal length bits", inBlock(empty, rleSequences(1, 20, 0, 0, []byte{0x01})), truncatedAt(anywhere)},
		// From states 0, the next states take 4, 6 and 5 bits.
		{"no next literal length state", inBlock(empty, twoPredefined, reverseStream(field{0, 6}, field{0, 5}, field{0, 6})), truncatedAt(anywhere)},
		{"no next match length state", inBlock(empty, twoPredefined, reverseStream(field{0, 6}, field{0, 5}, field{0, 6}, field{0, 4})), truncatedAt(anywhere)},
		{"no next offset state", inBlock(empty, twoPredefined, reverseStream(field{0, 6}, field{0, 5}, field{0, 6}, field{0, 4}, field{0, 6})), truncatedAt(anywhere)},
		{"more literals than the section holds", inBlock(rawLiterals("ab"), rleSequences(1, 5, 0, 0, []byte{0x01})), malformedAt(anywhere)},
		// One sequence that reads no bits, and a bit left after it.
		{"bits left after the sequences", inBlock(rawLiterals("a"), rleSequences(1, 1, 0, 0, reverseStream(field{0, 1}))), malformedAt(firstBlock + 7)},
		// Offset code 10: an offset of 1021 or more, with nothing
		// before it.
		{"an offset past the window", inBlock(empty, rleSequences(1, 0, 10, 0, reverseStream(field{0, 10}))), malformedAt(anywhere)},
		// A literal and a match of 65539 bytes each time (match length
		// code 52 with extra bits 0, offset code 2 with extra bits 0:
		// offset 1); the third would start past 128 KiB.
		{
			"a block over 128 KiB",
			inBlock(rawLiterals("xyz"), rleSequences(3, 1, 2, 52, reverseStream(field{0, 2}, field{0, 16}, field{0, 2}, field{0, 16}))),
			malformedAt(anywhere),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			wantDefect(t, test.input, test.want)
		})
	}
}

// TestFSEDescriptionDefects pins how a Reader rejects a defective FSE
// table description, here of the literal length codes, of which there
// are 36, in a table of at most 9 bits. RFC 4.1.1.
func TestFSEDescriptionDefects(t *testing.T) {
	fse := sequencesHeader(1, fseMode, predefinedMode, predefinedMode)
	for _, test := range []struct {
		name        string
		description []byte
		want        defect
	}{
		{"one byte", []byte{0x00}, truncatedAt(anywhere)},
		{"an accuracy log of 10", forwardStream(field{5, 4}, field{0, 12}), malformedAt(anywhere)},
		// An accuracy log of 5, and no probabilities.
		{"cut short in the probabilities", forwardStream(field{0, 4}, field{0, 12}), truncatedAt(anywhere)},
		// Probability 0 for code 0 (the value 1), then a run of zero
		// probabilities: 0xfff adds 18 codes, each 0b11 adds 3.
		{"cut short in a long run of zeros", forwardStream(field{0, 4}, field{1, 5}, field{0xfff, 12}, field{0, 11}), truncatedAt(anywhere)},
		{"cut short in a short run of zeros", forwardStream(field{0, 4}, field{1, 5}, field{0xff, 8}, field{0, 15}), truncatedAt(anywhere)},
		// 1 + 18 + 18 codes: past code 35.
		{"zeros past the last code", forwardStream(field{0, 4}, field{1, 5}, field{0xfff, 12}, field{0xfff, 12}, field{0, 23}), malformedAt(anywhere)},
		// Zeros for codes 1 to 34 (18 + 5*3 + 1), and code 35 gets 1
		// of the 32 states.
		{
			"probabilities short of the table",
			forwardStream(field{0, 4}, field{1, 5}, field{0xfff, 12}, field{0x3ff, 10}, field{1, 2}, field{2, 5}, field{0, 18}),
			malformedAt(anywhere),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			wantDefect(t, inBlock(rawLiterals(""), fse, test.description), test.want)
		})
	}
}

// TestBuildFSERejectsIncompleteDistribution pins that buildFSE rejects
// probabilities that do not fill the table.
func TestBuildFSERejectsIncompleteDistribution(t *testing.T) {
	var r Reader
	err := r.buildFSE(0, []int16{1, 1}, make([]fseEntry, 4), 2)
	var ze *zstdError
	if !errors.As(err, &ze) || errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("two states of a table of four: %v, want a decompression error", err)
	}
}
