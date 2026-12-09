//go:build linux || darwin

package hostfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/goccy/go-linux/internal/p9"
)

// TestDirRefusesAFIFOWithoutBlocking pins that a FIFO is not opened as
// a file, and that trying does not wait for its other end.
func TestDirRefusesAFIFOWithoutBlocking(t *testing.T) {
	dir, root := openTestDir(t)
	if err := syscall.Mkfifo(filepath.Join(root, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := dir.Open("/fifo", p9.OpenFlags{Read: true})
	wantErrno(t, "open of a FIFO for reading", err, p9.EPERM)
	// With no reader, opening it for writing fails at once.
	if f, err := dir.Open("/fifo", p9.OpenFlags{Write: true}); err == nil {
		closeNow(t, f)
		t.Error("a FIFO opened for writing")
	}
}

// TestDirStatFS pins that the directory reports the space of the host
// file system it is on, and fails once the directory is gone.
func TestDirStatFS(t *testing.T) {
	dir, root := openTestDir(t)
	got, err := dir.StatFS()
	if err != nil {
		t.Fatal(err)
	}
	var want syscall.Statfs_t
	if err := syscall.Statfs(root, &want); err != nil {
		t.Fatal(err)
	}
	// The count of files is not compared: APFS makes it of the free
	// space, which any write between the two calls changes.
	if got.BlockSize != uint32(want.Bsize) || got.Blocks != uint64(want.Blocks) || got.Files == 0 {
		t.Errorf("got %+v, want block size %d, %d blocks, and files", got, want.Bsize, want.Blocks)
	}
	if got.BlocksAvailable > got.BlocksFree || got.BlocksFree > got.Blocks {
		t.Errorf("free blocks out of order: %+v", got)
	}

	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.StatFS(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the space of a removed directory: %v", err)
	}
}

// A change of one of a file's times leaves the other as it is: the
// access time stays through a change of the modification time alone
// (touch -m), and the modification time through one of the access time
// alone (touch -a).
func TestDirChangesOneTimeOnly(t *testing.T) {
	dir, root := openTestDir(t)
	writeHostFile(t, root, "f", "x", 0o644)
	atime := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	mtime := time.Date(2002, 2, 2, 0, 0, 0, 0, time.UTC)
	if err := dir.SetAttr("/f", p9.SetAttr{ATime: &atime, MTime: &mtime}); err != nil {
		t.Fatal(err)
	}
	laterM := time.Date(2003, 3, 3, 0, 0, 0, 0, time.UTC)
	if err := dir.SetAttr("/f", p9.SetAttr{MTime: &laterM}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(root, "f"))
	if err != nil {
		t.Fatal(err)
	}
	if !accessTime(fi).Equal(atime) || !fi.ModTime().Equal(laterM) {
		t.Errorf("after a change of the modification time: atime %v, mtime %v", accessTime(fi), fi.ModTime())
	}
	laterA := time.Date(2004, 4, 4, 0, 0, 0, 0, time.UTC)
	if err := dir.SetAttr("/f", p9.SetAttr{ATime: &laterA}); err != nil {
		t.Fatal(err)
	}
	if fi, err = os.Stat(filepath.Join(root, "f")); err != nil {
		t.Fatal(err)
	}
	if !accessTime(fi).Equal(laterA) || !fi.ModTime().Equal(laterM) {
		t.Errorf("after a change of the access time: atime %v, mtime %v", accessTime(fi), fi.ModTime())
	}
}
