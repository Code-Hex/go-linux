package kernel

import (
	"encoding/binary"
	"io"

	"github.com/goccy/linuxwasm2go/base"
)

// Disk is one block device of the guest (/dev/wda, /dev/wdb, ... in the
// order of Config.Disks).
type Disk struct {
	// Reader holds the disk's content.
	Reader io.ReaderAt
	// Writer takes the guest's writes. Nil makes the disk read-only:
	// the guest's writes fail.
	Writer io.WriterAt
	// Size is the disk's size in bytes, a multiple of 512.
	Size int64
}

const (
	blockSectorSize = 512
	maxDisks        = 16

	blockOpRead  = 0
	blockOpWrite = 1
	blockOpFlush = 2

	blockFlagReadOnly = 1

	// struct kwblk_req of the kernel's block driver: dev u32, op u32,
	// sector u64, bytes u64, nr_segs u32, status s32, then nr_segs of
	// {addr u64, len u64}.
	blockReqDev     = 0
	blockReqOp      = 4
	blockReqSector  = 8
	blockReqBytes   = 16
	blockReqSegs    = 24
	blockReqSegList = 32
	blockSegSize    = 16

	eio        = -5
	erofs      = -30
	eopnotsupp = -95
)

// guestBytes returns the n bytes of guest memory at addr, or false when
// the range is not inside the guest's memory.
func guestBytes(mem []byte, addr, n uint64) ([]byte, bool) {
	size := uint64(len(mem))
	if addr > size || n > size-addr {
		return nil, false
	}
	return mem[addr : addr+n], true
}

// Wasm_driver_block_info describes disk dev to the kernel's probe, which
// asks for indexes in turn until one is absent.
func (d *devices) Wasm_driver_block_info(m *base.Module, dev int32, info int64) int32 {
	if dev < 0 || int(dev) >= len(d.k.cfg.Disks) {
		return enodev
	}
	out, ok := guestBytes(m.Memory, uint64(info), 16)
	if !ok {
		return eio
	}
	disk := d.k.cfg.Disks[dev]
	var flags uint32
	if disk.Writer == nil {
		flags |= blockFlagReadOnly
	}
	binary.LittleEndian.PutUint64(out, uint64(disk.Size))
	binary.LittleEndian.PutUint32(out[8:], flags)
	binary.LittleEndian.PutUint32(out[12:], blockSectorSize)
	return 0
}

// Wasm_driver_block_submit runs one block request to its end and
// returns its status (0 or a negative errno): every request completes
// before the call returns, so the kernel has nothing to reap.
func (d *devices) Wasm_driver_block_submit(m *base.Module, reqPtr int64) int32 {
	mem := m.Memory
	req, ok := guestBytes(mem, uint64(reqPtr), blockReqSegList)
	if !ok {
		return eio
	}
	dev := binary.LittleEndian.Uint32(req[blockReqDev:])
	op := binary.LittleEndian.Uint32(req[blockReqOp:])
	sector := binary.LittleEndian.Uint64(req[blockReqSector:])
	length := binary.LittleEndian.Uint64(req[blockReqBytes:])
	segs := binary.LittleEndian.Uint32(req[blockReqSegs:])
	if uint64(dev) >= uint64(len(d.k.cfg.Disks)) {
		return enodev
	}
	disk := d.k.cfg.Disks[dev]
	if op == blockOpFlush {
		// Writes go straight to the Writer; there is no cache to flush.
		return 0
	}
	if op != blockOpRead && op != blockOpWrite {
		return eopnotsupp
	}
	if op == blockOpWrite && disk.Writer == nil {
		return erofs
	}
	size := uint64(disk.Size)
	if sector > size/blockSectorSize || length > size-sector*blockSectorSize {
		return eio
	}
	list, ok := guestBytes(mem, uint64(reqPtr)+blockReqSegList, uint64(segs)*blockSegSize)
	if !ok {
		return eio
	}
	offset := int64(sector * blockSectorSize)
	for i := uint32(0); i < segs; i++ {
		seg := list[i*blockSegSize:]
		buf, ok := guestBytes(mem, binary.LittleEndian.Uint64(seg), binary.LittleEndian.Uint64(seg[8:]))
		if !ok {
			return eio
		}
		var err error
		if op == blockOpRead {
			_, err = io.ReadFull(io.NewSectionReader(disk.Reader, offset, int64(len(buf))), buf)
		} else {
			_, err = disk.Writer.WriteAt(buf, offset)
		}
		if err != nil {
			return eio
		}
		offset += int64(len(buf))
	}
	return 0
}

// Wasm_driver_block_reap hands the kernel the next request that
// completed after its submit returned. None ever does.
func (d *devices) Wasm_driver_block_reap(*base.Module) int64 { return 0 }
