// Package erofs writes file system images in the EROFS format of the
// Linux kernel (Documentation/filesystems/erofs.rst, fs/erofs/erofs_fs.h):
// read-only, uncompressed, with 4096-byte blocks.
//
// An image is the superblock in its first block, then the content of
// files as it was handed in, then the directories and the inodes. A
// file's content is whole blocks in the data area; what is left of it
// behind the last whole block lies with its inode, so a small file
// takes no block of its own.
package erofs

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	blockBits = 12
	// BlockSize is the size of an image's blocks.
	BlockSize = 1 << blockBits

	superOffset = 1024
	superMagic  = 0xE0F5E1E2
	// LabelBytes is the room an image has for its label.
	LabelBytes = 16

	slotBytes  = 32 // inodes start at multiples of this
	inodeBytes = 64 // an inode in its extended form
	// maxInline is the most content that lies with an inode: it has to
	// end in the block the inode starts in.
	maxInline = BlockSize - inodeBytes

	// Where a file's content is (the data layout of an inode).
	layoutPlain  = 0 // all of it in blocks
	layoutInline = 2 // whole blocks, the rest with the inode

	direntBytes = 12
)

// The types of a file in its mode, as Linux has them (st_mode).
const (
	ModeType      = 0o170000
	ModeSocket    = 0o140000
	ModeSymlink   = 0o120000
	ModeRegular   = 0o100000
	ModeBlock     = 0o060000
	ModeDirectory = 0o040000
	ModeCharacter = 0o020000
	ModeFIFO      = 0o010000
)

// Node is one file of an image. A directory holds its entries; a file
// with several names is one Node in several directories.
type Node struct {
	// Mode is the file's type and permission bits, as Linux has them.
	Mode     uint32
	Uid, Gid uint32
	Mtime    time.Time
	// Content is a regular file's content, from Builder.Content.
	Content Content
	// Target is what a symbolic link points to.
	Target string
	// Major and Minor are the device of a device file.
	Major, Minor uint32
	// Entries are a directory's files by name.
	Entries map[string]*Node
	// Xattrs are the file's extended attributes by their full names
	// ("security.capability"). Those of a name space the format has no
	// number for are left out of the image (XattrKept tells).
	Xattrs map[string][]byte

	// What Finish works out: where the inode is, its number, the count
	// of its names, and its content if that is made here (a directory's
	// entries, a link's target).
	nid, ino, links uint32
	made            []byte
	blocks          uint32
	// parent is the directory a directory is in, the root's the root.
	parent *Node
}

// Content is the content of a regular file, stored in an image.
type Content struct {
	size int64
	// block is the first of the content's whole blocks, and tail where
	// the rest waits to be put with the inode.
	block uint32
	tail  int64
}

// Size is the content's size in bytes.
func (c Content) Size() int64 { return c.size }

// Builder writes one image.
type Builder struct {
	out io.WriterAt
	// next is the first block of the data area that is free.
	next uint32
	// tails holds the ends of files until their inodes are written.
	tails    *os.File
	tailSize int64
}

// NewBuilder starts an image in out. Close releases what it holds.
func NewBuilder(out io.WriterAt) (*Builder, error) {
	tails, err := os.CreateTemp("", "erofs-tails-*")
	if err != nil {
		return nil, err
	}
	// The file needs no name: it goes with its last descriptor.
	if err := os.Remove(tails.Name()); err != nil {
		return nil, errors.Join(err, tails.Close())
	}
	return &Builder{out: out, next: 1, tails: tails}, nil
}

// Close releases the builder.
func (b *Builder) Close() error { return b.tails.Close() }

// Content stores size bytes from r as the content of a regular file
// that has the extended attributes xattrs, which lie with the inode
// too and take room from the content there.
func (b *Builder) Content(r io.Reader, size int64, xattrs map[string][]byte) (Content, error) {
	if size < 0 {
		return Content{}, errors.New("erofs: a file of negative size")
	}
	c := Content{size: size, block: b.next}
	tail := inlineSize(size, xattrBytes(xattrs))
	// What does not lie with the inode is in blocks, a last one of its
	// own for what is left over.
	whole := size - tail
	blocks := (whole + BlockSize - 1) / BlockSize
	if int64(b.next)+blocks > 1<<32-1 {
		return Content{}, errors.New("erofs: the image is too large")
	}
	n, err := io.Copy(io.NewOffsetWriter(b.out, int64(b.next)<<blockBits), io.LimitReader(r, whole))
	if err == nil && n != whole {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		return Content{}, fmt.Errorf("erofs: %w", err)
	}
	b.next += uint32(blocks)
	c.tail = b.tailSize
	n, err = io.Copy(io.NewOffsetWriter(b.tails, b.tailSize), io.LimitReader(r, tail))
	if err == nil && n != tail {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		return Content{}, fmt.Errorf("erofs: %w", err)
	}
	b.tailSize += tail
	return c, nil
}

// inlineSize is how much of size bytes of content lies with an inode
// that has xattrs bytes of extended attributes: what is left behind the
// last whole block, if it fits into the inode's block with them.
func inlineSize(size, xattrs int64) int64 {
	if tail := size % BlockSize; tail <= maxInline-xattrs {
		return tail
	}
	return 0
}

// The name spaces of extended attributes the format has numbers for:
// an attribute is kept as the number of its name space and the rest of
// its name.
var xattrSpaces = []struct {
	prefix string
	index  byte
	// whole says that the prefix is an attribute's whole name.
	whole bool
}{
	{"user.", 1, false},
	{"system.posix_acl_access", 2, true},
	{"system.posix_acl_default", 3, true},
	{"trusted.", 4, false},
	{"security.", 6, false},
}

// xattrSpace is the number of an attribute's name space and the rest
// of its name, or false for a name the format cannot keep.
func xattrSpace(name string) (index byte, rest string, ok bool) {
	for _, space := range xattrSpaces {
		if rest, found := strings.CutPrefix(name, space.prefix); found && (rest == "") == space.whole {
			return space.index, rest, true
		}
	}
	return 0, "", false
}

// XattrKept reports whether an image keeps an extended attribute of
// the name.
func XattrKept(name string) bool {
	_, _, ok := xattrSpace(name)
	return ok
}

// The extended attributes of an inode follow it: a header of 12 bytes
// (unused here), then for each attribute a record (u8 length of the
// name's rest, u8 name space, u16 length of the value), the name's rest
// and the value, padded to a multiple of 4 bytes.
const xattrHeaderBytes = 12

// xattrArea is the extended attributes of a file as they follow its
// inode: nothing for a file without any the format keeps.
func xattrArea(xattrs map[string][]byte) []byte {
	names := make([]string, 0, len(xattrs))
	for name := range xattrs {
		if XattrKept(name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	slices.Sort(names)
	area := make([]byte, xattrHeaderBytes)
	for _, name := range names {
		index, rest, _ := xattrSpace(name)
		value := xattrs[name]
		area = append(area, byte(len(rest)), index, byte(len(value)), byte(len(value)>>8))
		area = append(append(area, rest...), value...)
		area = append(area, make([]byte, (4-len(area)%4)%4)...)
	}
	return area
}

func xattrBytes(xattrs map[string][]byte) int64 { return int64(len(xattrArea(xattrs))) }

// validXattrs reports why a file's extended attributes cannot be kept,
// if they cannot: a name or value too long for its record, or more of
// them than a block holds beside the inode.
func validXattrs(xattrs map[string][]byte) error {
	for name, value := range xattrs {
		if _, rest, ok := xattrSpace(name); ok && (len(rest) > 255 || len(value) > 0xffff) {
			return fmt.Errorf("%w: the extended attribute %q is too long", ErrUnrepresentable, name)
		}
	}
	if xattrBytes(xattrs) > maxInline {
		return fmt.Errorf("%w: a file has more extended attributes than its inode's block holds", ErrUnrepresentable)
	}
	return nil
}

// ErrUnrepresentable is a tree, a file's name or its extended
// attributes that the format cannot hold.
var ErrUnrepresentable = errors.New("erofs: not representable in the format")

// Finish writes the directories, the inodes and the superblock of an
// image whose root directory is root, and returns the image's size.
// label is the volume's name, at most LabelBytes long.
func (b *Builder) Finish(root *Node, label string, built time.Time) (int64, error) {
	if root.Mode&ModeType != ModeDirectory {
		return 0, fmt.Errorf("%w: the root is not a directory", ErrUnrepresentable)
	}
	if len(label) > LabelBytes {
		return 0, fmt.Errorf("%w: the label %q is longer than %d bytes", ErrUnrepresentable, label, LabelBytes)
	}
	// The files in the order of their inodes: a directory, then what is
	// in it. Each is counted once, however many names it has.
	var nodes []*Node
	var walk func(n, parent *Node) error
	walk = func(n, parent *Node) error {
		n.links++
		if n.ino != 0 {
			if n.Mode&ModeType == ModeDirectory {
				return fmt.Errorf("%w: a directory with two names", ErrUnrepresentable)
			}
			return nil
		}
		if err := validXattrs(n.Xattrs); err != nil {
			return err
		}
		n.parent = parent
		n.ino = uint32(len(nodes) + 1)
		nodes = append(nodes, n)
		if n.Mode&ModeType != ModeDirectory {
			return nil
		}
		// A directory has its own name, its "." and the ".." of each
		// directory in it.
		n.links++
		for _, name := range sortedNames(n.Entries) {
			if err := validName(name); err != nil {
				return err
			}
			child := n.Entries[name]
			if child.Mode&ModeType == ModeDirectory {
				n.links++
			}
			if err := walk(child, n); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root, root); err != nil {
		return 0, err
	}

	// Where each inode goes. An inode and the content that lies with
	// it stay within one block.
	meta := int64(slotBytes) // slot 0 stays empty: no file has number 0
	place := func(n *Node, size int64) {
		need := inodeBytes + xattrBytes(n.Xattrs) + inlineSize(size, xattrBytes(n.Xattrs))
		if meta%BlockSize+need > BlockSize {
			meta = (meta + BlockSize - 1) &^ (BlockSize - 1)
		}
		n.nid = uint32(meta / slotBytes)
		meta = (meta + need + slotBytes - 1) &^ (slotBytes - 1)
	}
	for _, n := range nodes {
		switch n.Mode & ModeType {
		case ModeDirectory:
			place(n, directorySize(n))
		case ModeSymlink:
			place(n, int64(len(n.Target)))
		case ModeRegular:
			place(n, n.Content.size)
		default:
			place(n, 0)
		}
	}
	if root.nid > 0xffff {
		return 0, errors.New("erofs: the root's inode is out of the superblock's reach")
	}

	// The content made here, now that every file has its inode: the
	// directories and the targets of links. Its whole blocks follow the
	// files' in the data area.
	for _, n := range nodes {
		switch n.Mode & ModeType {
		case ModeDirectory:
			n.made = directoryContent(n)
		case ModeSymlink:
			n.made = []byte(n.Target)
		default:
			continue
		}
		whole := n.made[:int64(len(n.made))-inlineSize(int64(len(n.made)), xattrBytes(n.Xattrs))]
		n.blocks = b.next
		if len(whole) > 0 {
			if _, err := b.out.WriteAt(whole, int64(b.next)<<blockBits); err != nil {
				return 0, fmt.Errorf("erofs: %w", err)
			}
			b.next += uint32((len(whole) + BlockSize - 1) / BlockSize)
		}
	}

	metaBlock := b.next
	w := bufio.NewWriterSize(io.NewOffsetWriter(b.out, int64(metaBlock)<<blockBits), 1<<20)
	written := int64(0)
	// A bufio.Writer keeps its first error, which the Flush below
	// returns: the writes need no error of their own.
	pad := func(to int64) {
		w.Write(make([]byte, to-written)) //nolint:errcheck // see above
		written = to
	}
	for _, n := range nodes {
		pad(int64(n.nid) * slotBytes)
		size, block, inline := int64(0), uint32(0), []byte(nil)
		xattrs := xattrArea(n.Xattrs)
		switch n.Mode & ModeType {
		case ModeDirectory, ModeSymlink:
			size, block = int64(len(n.made)), n.blocks
			inline = n.made[size-inlineSize(size, int64(len(xattrs))):]
		case ModeRegular:
			size, block = n.Content.size, n.Content.block
			inline = make([]byte, inlineSize(size, int64(len(xattrs))))
			if _, err := io.ReadFull(io.NewSectionReader(b.tails, n.Content.tail, int64(len(inline))), inline); err != nil {
				return 0, fmt.Errorf("erofs: %w", err)
			}
		case ModeCharacter, ModeBlock:
			// The device, as the kernel packs one into 32 bits.
			block = n.Minor&0xff | n.Major<<8 | n.Minor&^0xff<<12
		}
		layout := uint16(layoutPlain)
		if len(inline) > 0 {
			layout = layoutInline
		}
		var inode [inodeBytes]byte
		le := binary.LittleEndian
		le.PutUint16(inode[0:], 1|layout<<1) // the extended form
		if len(xattrs) > 0 {
			// The attributes' size, counted in units of 4 bytes behind
			// the header, and one more.
			le.PutUint16(inode[2:], uint16((len(xattrs)-xattrHeaderBytes)/4+1))
		}
		le.PutUint16(inode[4:], uint16(n.Mode))
		le.PutUint64(inode[8:], uint64(size))
		le.PutUint32(inode[16:], block)
		le.PutUint32(inode[20:], n.ino)
		le.PutUint32(inode[24:], n.Uid)
		le.PutUint32(inode[28:], n.Gid)
		le.PutUint64(inode[32:], uint64(n.Mtime.Unix()))
		le.PutUint32(inode[40:], uint32(n.Mtime.Nanosecond()))
		le.PutUint32(inode[44:], n.links)
		w.Write(inode[:]) //nolint:errcheck // as above
		w.Write(xattrs)   //nolint:errcheck // as above
		w.Write(inline)   //nolint:errcheck // as above
		written += inodeBytes + int64(len(xattrs)) + int64(len(inline))
	}
	pad((written + BlockSize - 1) &^ (BlockSize - 1))
	if err := w.Flush(); err != nil {
		return 0, fmt.Errorf("erofs: %w", err)
	}
	blocks := int64(metaBlock) + written>>blockBits
	if blocks > 1<<32-1 {
		return 0, errors.New("erofs: the image is too large")
	}

	var super [128]byte
	le := binary.LittleEndian
	le.PutUint32(super[0:], superMagic)
	super[12] = blockBits
	le.PutUint16(super[14:], uint16(root.nid))
	le.PutUint64(super[16:], uint64(len(nodes)))
	le.PutUint64(super[24:], uint64(built.Unix()))
	le.PutUint32(super[32:], uint32(built.Nanosecond()))
	le.PutUint32(super[36:], uint32(blocks))
	le.PutUint32(super[40:], metaBlock)
	copy(super[64:64+LabelBytes], label)
	first := make([]byte, BlockSize)
	copy(first[superOffset:], super[:])
	if _, err := b.out.WriteAt(first, 0); err != nil {
		return 0, fmt.Errorf("erofs: %w", err)
	}
	return blocks << blockBits, nil
}

func sortedNames(entries map[string]*Node) []string {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func validName(name string) error {
	if name == "" || name == "." || name == ".." || len(name) > 255 || bytes.ContainsAny([]byte(name), "/\x00") {
		return fmt.Errorf("%w: %q cannot be a file's name", ErrUnrepresentable, name)
	}
	return nil
}

// directoryBlocks splits a directory's names into its blocks: each
// block holds as many, in order, as fit with their records.
func directoryBlocks(names []string) [][]string {
	var blocks [][]string
	used := BlockSize
	for _, name := range names {
		if used+direntBytes+len(name) > BlockSize {
			blocks = append(blocks, nil)
			used = 0
		}
		blocks[len(blocks)-1] = append(blocks[len(blocks)-1], name)
		used += direntBytes + len(name)
	}
	return blocks
}

// directoryNames are a directory's names in the order the format wants
// them: by their bytes, "." and ".." among them.
func directoryNames(dir *Node) []string {
	names := []string{".", ".."}
	for name := range dir.Entries {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int { return bytes.Compare([]byte(a), []byte(b)) })
	return names
}

// directorySize is the size of a directory's content: its blocks, the
// last one only as far as it is used.
func directorySize(dir *Node) int64 {
	blocks := directoryBlocks(directoryNames(dir))
	last := 0
	for _, name := range blocks[len(blocks)-1] {
		last += direntBytes + len(name)
	}
	return int64(len(blocks)-1)*BlockSize + int64(last)
}

// The types of files in a directory's records.
func fileType(mode uint32) byte {
	switch mode & ModeType {
	case ModeRegular:
		return 1
	case ModeDirectory:
		return 2
	case ModeCharacter:
		return 3
	case ModeBlock:
		return 4
	case ModeFIFO:
		return 5
	case ModeSocket:
		return 6
	case ModeSymlink:
		return 7
	}
	return 0
}

// directoryContent is a directory's content: in each block a record for
// every name (u64 inode, u16 where the name starts in the block, u8
// type, u8 unused), then the names.
func directoryContent(dir *Node) []byte {
	var content []byte
	for _, block := range directoryBlocks(directoryNames(dir)) {
		// A block that is not the last is filled up to its size.
		content = append(content, make([]byte, (BlockSize-len(content)%BlockSize)%BlockSize)...)
		start := len(content)
		nameAt := direntBytes * len(block)
		content = append(content, make([]byte, nameAt)...)
		for i, name := range block {
			node := dir.Entries[name]
			switch name {
			case ".":
				node = dir
			case "..":
				node = dir.parent
			}
			record := content[start+direntBytes*i:]
			binary.LittleEndian.PutUint64(record, uint64(node.nid))
			binary.LittleEndian.PutUint16(record[8:], uint16(nameAt))
			record[10] = fileType(node.Mode)
			content = append(content, name...)
			nameAt += len(name)
		}
	}
	return content
}

// Size is the size of the image r holds from its start, as its
// superblock says (its blocks): what follows it in r is no part of it.
func Size(r io.ReaderAt) (int64, error) {
	var super [128]byte
	// A read that fills p may say io.EOF all the same, as io.ReaderAt
	// lets it.
	if n, err := r.ReadAt(super[:], superOffset); n < len(super) {
		if errors.Is(err, io.EOF) {
			return 0, errors.New("erofs: no superblock")
		}
		return 0, fmt.Errorf("erofs: %w", err)
	}
	le := binary.LittleEndian
	if le.Uint32(super[0:]) != superMagic {
		return 0, errors.New("erofs: no superblock")
	}
	if super[12] != blockBits {
		return 0, fmt.Errorf("erofs: blocks of 2^%d bytes, not of %d", super[12], BlockSize)
	}
	// The superblock lies in the first block: an image has that one.
	blocks := int64(le.Uint32(super[36:]))
	if blocks == 0 {
		return 0, errors.New("erofs: an image of no blocks")
	}
	return blocks << blockBits, nil
}
