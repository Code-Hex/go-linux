package kernel

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// blockRequest lays out a request of the kernel's block driver (struct
// kwblk_req) and returns its address: its segments are {address,
// length} pairs.
func (s *scratch) blockRequest(dev, op uint32, sector, length uint64, segs ...uint64) uint32 {
	req := s.alloc(blockReqSegList + 8*len(segs))
	b := s.mem[req:]
	binary.LittleEndian.PutUint32(b[blockReqDev:], dev)
	binary.LittleEndian.PutUint32(b[blockReqOp:], op)
	binary.LittleEndian.PutUint64(b[blockReqSector:], sector)
	binary.LittleEndian.PutUint64(b[blockReqBytes:], length)
	binary.LittleEndian.PutUint32(b[blockReqSegs:], uint32(len(segs)/2))
	for i, v := range segs {
		binary.LittleEndian.PutUint64(b[blockReqSegList+8*i:], v)
	}
	return req
}

// diskFile is a file of size bytes for a disk, opened for reading and
// writing; it is closed when the test ends.
func diskFile(t *testing.T, size int, flag int) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "disk")
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i / blockSectorSize)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, flag, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	return f
}

// The kernel's probe learns each disk's size, whether it takes writes
// and its sector size, and no disk past the last.
func TestBlockProbeDescribesTheDisks(t *testing.T) {
	writable := diskFile(t, 8*blockSectorSize, os.O_RDWR)
	k := newKernel(t, Config{Disks: []Disk{
		{Reader: writable, Writer: writable, Size: 8 * blockSectorSize},
		{Reader: bytes.NewReader(make([]byte, 1024)), Size: 1024},
	}})
	d, s := &devices{k: k}, newScratch(k)
	info := s.alloc(16)
	for dev, want := range []struct{ size, flags uint64 }{{8 * blockSectorSize, 0}, {1024, blockFlagReadOnly}} {
		if got := d.Wasm_driver_block_info(k.mod, int32(dev), int64(info)); got != 0 {
			t.Fatalf("disk %d: %d", dev, got)
		}
		size, flags, sector := binary.LittleEndian.Uint64(s.mem[info:]), uint64(s.u32(info+8)), s.u32(info+12)
		if size != want.size || flags != want.flags || sector != blockSectorSize {
			t.Errorf("disk %d: size %d, flags %d, sector %d; want %d, %d, %d", dev, size, flags, sector, want.size, want.flags, blockSectorSize)
		}
	}
	if got := d.Wasm_driver_block_info(k.mod, 2, int64(info)); got != enodev {
		t.Errorf("disk 2 of 2: %d, want ENODEV", got)
	}
	if got := d.Wasm_driver_block_info(k.mod, 0, int64(len(s.mem)-8)); got != eio {
		t.Errorf("the description put outside the memory: %d, want EIO", got)
	}
}

// Reads and writes go between the guest's memory and the disk, through
// as many segments as the request has; a flush has nothing to wait for,
// and no request completes after its submit.
func TestBlockRequestsMoveDataBetweenMemoryAndDisk(t *testing.T) {
	disk := diskFile(t, 8*blockSectorSize, os.O_RDWR)
	k := newKernel(t, Config{Disks: []Disk{{Reader: disk, Writer: disk, Size: 8 * blockSectorSize}}})
	d, s := &devices{k: k}, newScratch(k)

	first, second := s.put(bytes.Repeat([]byte{0xaa}, 600)), s.put(bytes.Repeat([]byte{0xbb}, 424))
	write := s.blockRequest(0, blockOpWrite, 2, 1024, uint64(first), 600, uint64(second), 424)
	if got := d.Wasm_driver_block_submit(k.mod, int64(write)); got != 0 {
		t.Fatalf("write: %d", got)
	}
	written := make([]byte, 1024)
	if _, err := disk.ReadAt(written, 2*blockSectorSize); err != nil {
		t.Fatal(err)
	}
	if want := append(bytes.Repeat([]byte{0xaa}, 600), bytes.Repeat([]byte{0xbb}, 424)...); !bytes.Equal(written, want) {
		t.Error("the disk does not hold what the guest wrote")
	}

	into := s.alloc(2 * blockSectorSize)
	read := s.blockRequest(0, blockOpRead, 6, 2*blockSectorSize, uint64(into), 100, uint64(into)+100, 2*blockSectorSize-100)
	if got := d.Wasm_driver_block_submit(k.mod, int64(read)); got != 0 {
		t.Fatalf("read: %d", got)
	}
	want := append(bytes.Repeat([]byte{6}, blockSectorSize), bytes.Repeat([]byte{7}, blockSectorSize)...)
	if !bytes.Equal(s.mem[into:into+2*blockSectorSize], want) {
		t.Error("the guest's memory does not hold sectors 6 and 7")
	}

	if got := d.Wasm_driver_block_submit(k.mod, int64(s.blockRequest(0, blockOpFlush, 0, 0))); got != 0 {
		t.Errorf("flush: %d", got)
	}
	if got := d.Wasm_driver_block_reap(k.mod); got != 0 {
		t.Errorf("reap: %d, want none", got)
	}
}

// A request the disks cannot carry out fails with the errno that says
// why, and changes nothing.
func TestBlockRequestsThatFail(t *testing.T) {
	disk := diskFile(t, 8*blockSectorSize, os.O_RDWR)
	readOnly := diskFile(t, 8*blockSectorSize, os.O_RDONLY)
	k := newKernel(t, Config{Disks: []Disk{
		{Reader: disk, Writer: disk, Size: 8 * blockSectorSize},
		{Reader: disk, Size: 8 * blockSectorSize},
		// The reader holds less than the size says.
		{Reader: bytes.NewReader(make([]byte, blockSectorSize)), Size: 8 * blockSectorSize},
		// The writer fails every write.
		{Reader: readOnly, Writer: readOnly, Size: 8 * blockSectorSize},
	}})
	d, s := &devices{k: k}, newScratch(k)
	buf := uint64(s.alloc(blockSectorSize))
	end := uint64(len(s.mem))
	// A segment count whose list reaches past the memory.
	manySegments := s.blockRequest(0, blockOpRead, 0, blockSectorSize)
	binary.LittleEndian.PutUint32(s.mem[manySegments+blockReqSegs:], 1<<30)
	for _, c := range []struct {
		name string
		req  uint64
		want int32
	}{
		{"a request outside the memory", end - 8, eio},
		{"a disk past the last", uint64(s.blockRequest(4, blockOpRead, 0, blockSectorSize, buf, blockSectorSize)), enodev},
		{"an unknown operation", uint64(s.blockRequest(0, 9, 0, blockSectorSize, buf, blockSectorSize)), eopnotsupp},
		{"a write to a read-only disk", uint64(s.blockRequest(1, blockOpWrite, 0, blockSectorSize, buf, blockSectorSize)), erofs},
		{"a sector past the end", uint64(s.blockRequest(0, blockOpRead, 9, blockSectorSize, buf, blockSectorSize)), eio},
		{"bytes past the end", uint64(s.blockRequest(0, blockOpRead, 7, 2*blockSectorSize, buf, 2*blockSectorSize)), eio},
		{"segments past the memory", uint64(manySegments), eio},
		{"a segment outside the memory", uint64(s.blockRequest(0, blockOpRead, 0, blockSectorSize, end-100, blockSectorSize)), eio},
		{"a disk that cannot be read", uint64(s.blockRequest(2, blockOpRead, 4, blockSectorSize, buf, blockSectorSize)), eio},
		{"a disk that cannot be written", uint64(s.blockRequest(3, blockOpWrite, 0, blockSectorSize, buf, blockSectorSize)), eio},
	} {
		if got := d.Wasm_driver_block_submit(k.mod, int64(c.req)); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	content := make([]byte, 8*blockSectorSize)
	if _, err := disk.ReadAt(content, 0); err != nil {
		t.Fatal(err)
	}
	for i, b := range content {
		if b != byte(i/blockSectorSize) {
			t.Fatalf("byte %d of the disk changed", i)
		}
	}
}
