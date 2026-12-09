package linux_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
)

// Every method of an FS takes io/fs names only: a rooted name, or one
// with "..", is fs.ErrInvalid, and the guest is not asked.
func TestFSRefusesWhatIsNoIOFSName(t *testing.T) {
	fsys := openFS(t, boot(t, linux.Config{}))
	now := time.Now()
	for _, bad := range []string{"/etc/passwd", "tmp/../etc/passwd"} {
		for name, err := range map[string]error{
			"Stat":             errorOf(fsys.Stat(bad)),
			"Lstat":            errorOf(fsys.Lstat(bad)),
			"ReadLink":         errorOf(fsys.ReadLink(bad)),
			"ReadDir":          errorOf(fsys.ReadDir(bad)),
			"ReadFile":         errorOf(fsys.ReadFile(bad)),
			"WriteFile":        fsys.WriteFile(bad, nil, 0o644),
			"Mkdir":            fsys.Mkdir(bad, 0o755),
			"Remove":           fsys.Remove(bad),
			"Rename from":      fsys.Rename(bad, "tmp/to"),
			"Rename to":        fsys.Rename("tmp", bad),
			"Symlink at":       fsys.Symlink("tmp", bad),
			"Link from":        fsys.Link(bad, "tmp/to"),
			"Link to":          fsys.Link("etc/passwd", bad),
			"Chmod":            fsys.Chmod(bad, 0o644),
			"Chtimes":          fsys.Chtimes(bad, now, now),
			"Open (for scale)": errorOf(fsys.Open(bad)),
		} {
			if !errors.Is(err, fs.ErrInvalid) {
				t.Errorf("%s of %q: %v, want fs.ErrInvalid", name, bad, err)
			}
		}
	}
}

// An FS makes symbolic and hard links and changes modes and times, as
// a Mount takes them from a file system; the guest sees each change.
// A change the guest's kernel refuses is its error, under the io/fs
// name.
func TestFSMakesLinksAndChangesModesAndTimes(t *testing.T) {
	// The machine also serves a host program: the FS's process and the
	// program's are served side by side.
	vm := boot(t, program(func(_ context.Context, p *linux.Process) int { return 3 }))
	fsys := openFS(t, vm)
	if err := fsys.WriteFile("tmp/file", []byte("content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Mkdir("tmp/dir", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile("tmp/dir/entry", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Symlink("file", "tmp/link"); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Symlink("absent", "tmp/dangling"); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Link("tmp/file", "tmp/second"); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Chmod("tmp/file", 0o600); err != nil {
		t.Fatal(err)
	}
	atime, mtime := time.Unix(1_000_000_000, 0), time.Unix(1_200_000_000, 500)
	if err := fsys.Chtimes("tmp/second", atime, mtime); err != nil {
		t.Fatal(err)
	}
	// (The times before the file is read: a read moves its access time
	// on.)
	got := output(t, vm, "stat -c '%h %a %X %Y' /tmp/file; readlink /tmp/link; cat /tmp/link; hosted; echo $?")
	if want := "2 600 1000000000 1200000000\nfile\ncontent\n3\n"; got != want {
		t.Errorf("the guest sees:\n got %q\nwant %q", got, want)
	}
	if info, err := fsys.Stat("tmp/link"); err != nil || info.ModTime() != mtime || info.Mode() != 0o600 {
		t.Errorf("Stat of the link: %v, %v", info, err)
	}

	for name, c := range map[string]struct {
		err  error
		want error
	}{
		"Symlink where a file is":            {fsys.Symlink("file", "tmp/second"), fs.ErrExist},
		"Link of a missing file":             {fsys.Link("tmp/absent", "tmp/third"), fs.ErrNotExist},
		"Chmod of a missing file":            {fsys.Chmod("tmp/absent", 0o644), fs.ErrNotExist},
		"Chtimes of a missing file":          {fsys.Chtimes("tmp/absent", atime, mtime), fs.ErrNotExist},
		"ReadDir of a missing dir":           {errorOf(fsys.ReadDir("tmp/absent")), fs.ErrNotExist},
		"WriteFile in a missing dir":         {fsys.WriteFile("tmp/absent/file", nil, 0o644), fs.ErrNotExist},
		"Mkdir where a directory is":         {fsys.Mkdir("tmp", 0o755), fs.ErrExist},
		"Rename of a missing file":           {fsys.Rename("tmp/absent", "tmp/other"), fs.ErrNotExist},
		"Remove of a directory with entries": {fsys.Remove("tmp/dir"), linux.ENOTEMPTY},
		"Lstat of a missing file":            {errorOf(fsys.Lstat("tmp/absent")), fs.ErrNotExist},
		"ReadLink of what is no link":        {errorOf(fsys.ReadLink("tmp/file")), linux.EINVAL},
		"ReadFile of a missing file":         {errorOf(fsys.ReadFile("tmp/absent")), fs.ErrNotExist},
		"Remove of a missing file":           {fsys.Remove("tmp/absent"), fs.ErrNotExist},
		"Link where a file is":               {fsys.Link("tmp/file", "tmp/second"), fs.ErrExist},
		"Stat through a link to absent":      {errorOf(fsys.Stat("tmp/dangling")), fs.ErrNotExist},
	} {
		if !errors.Is(c.err, c.want) {
			t.Errorf("%s: %v, want %v", name, c.err, c.want)
		}
	}
	var pe *fs.PathError
	if err := fsys.Chmod("tmp/absent", 0o644); !errors.As(err, &pe) || pe.Path != "tmp/absent" {
		t.Errorf("the error of Chmod names %v", err)
	}
}

// The entries ReadDir gives describe their own files after the
// directory was closed, whatever its descriptor has become since.
func TestFSDirEntriesOutliveTheirDirectory(t *testing.T) {
	vm := boot(t, linux.Config{})
	fsys := openFS(t, vm)
	for name, content := range map[string]string{"tmp/d/f": "abc", "tmp/e/f": "abcdef"} {
		if err := fsys.Mkdir(path.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := fsys.WriteFile(name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := fsys.ReadDir("tmp/d")
	if err != nil || len(entries) != 1 {
		t.Fatalf("tmp/d: %v, %v", entries, err)
	}
	// Another directory may take the closed one's descriptor.
	other, err := fsys.Open("tmp/e")
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, other)
	if info, err := entries[0].Info(); err != nil || info.Name() != "f" || info.Size() != 3 {
		t.Errorf("tmp/d/f described after its directory was closed: %v, %v", info, err)
	}
}

// The entries of a directory opened by a path through a link and ".."
// describe the files of the directory the guest's kernel opened: the
// path is resolved there, link first, not cleaned by its text.
func TestHostProgramDirEntriesOfAPathThroughALink(t *testing.T) {
	got := hosted(t, func(p *linux.Process) error {
		for _, dir := range []string{"/tmp/a", "/tmp/a/real", "/tmp/a/real/sub", "/tmp/b"} {
			if err := p.Mkdir(dir, 0o755); err != nil {
				return err
			}
		}
		file, err := p.OpenFile("/tmp/a/real/file", linux.O_WRONLY|linux.O_CREATE, 0o644)
		if err != nil {
			return err
		}
		if _, err := file.Write([]byte("sixsix")); err != nil {
			return errors.Join(err, file.Close())
		}
		if err := file.Close(); err != nil {
			return err
		}
		if err := p.Symlink("/tmp/a/real/sub", "/tmp/b/link"); err != nil {
			return err
		}
		dir, err := p.Open("/tmp/b/link/..")
		if err != nil {
			return err
		}
		entries, err := dir.ReadDir(-1)
		if err := errors.Join(err, dir.Close()); err != nil {
			return err
		}
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			// A directory's size is its file system's; a file's is its
			// content's.
			size := info.Size()
			if info.IsDir() {
				size = 0
			}
			if _, err := fmt.Fprintf(p.Stdout(), "%s %v %d\n", info.Name(), info.IsDir(), size); err != nil {
				return err
			}
		}
		return nil
	})
	lines := strings.Split(strings.TrimSpace(got), "\n")
	slices.Sort(lines)
	if !slices.Equal(lines, []string{"file false 6", "sub true 0"}) {
		t.Errorf("the entries of /tmp/b/link/..: %q", got)
	}
}

// A host program's file that was closed is refused what is asked of it,
// as an os.File is: its descriptor is the guest's to give another file.
// The entries of a directory that is open are described through it,
// whatever the working directory has become since it was opened.
func TestHostProgramClosedFileAndOpenDirectory(t *testing.T) {
	got := hosted(t, func(p *linux.Process) error {
		for _, dir := range []string{"/tmp/a", "/tmp/a/sub"} {
			if err := p.Mkdir(dir, 0o755); err != nil {
				return err
			}
		}
		file, err := p.OpenFile("/tmp/a/sub/f", linux.O_WRONLY|linux.O_CREATE, 0o644)
		if err != nil {
			return err
		}
		if _, err := file.Write([]byte("five!")); err != nil {
			return errors.Join(err, file.Close())
		}
		if err := file.Close(); err != nil {
			return err
		}
		if _, err := file.Write([]byte("x")); !errors.Is(err, fs.ErrClosed) {
			return fmt.Errorf("a write to a closed file: %w", err)
		}
		if err := file.Close(); !errors.Is(err, fs.ErrClosed) {
			return fmt.Errorf("a second close: %w", err)
		}
		if err := p.Chdir("/tmp/a"); err != nil {
			return err
		}
		dir, err := p.Open("sub")
		if err != nil {
			return err
		}
		if err := p.Chdir("/"); err != nil {
			return errors.Join(err, dir.Close())
		}
		entries, err := dir.ReadDir(-1)
		if err != nil {
			return errors.Join(err, dir.Close())
		}
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil {
				return errors.Join(err, dir.Close())
			}
			if _, err := fmt.Fprintf(p.Stdout(), "%s %d\n", info.Name(), info.Size()); err != nil {
				return errors.Join(err, dir.Close())
			}
		}
		return dir.Close()
	})
	if got != "f 5\n" {
		t.Errorf("the entries of a directory opened by a relative name: %q", got)
	}
}

// A name that starts with a dot is a name under the root, as any other:
// ".dotted" is /.dotted, not /dotted.
func TestFSNameThatStartsWithADot(t *testing.T) {
	vm := boot(t, linux.Config{})
	fsys := openFS(t, vm)
	if err := fsys.WriteFile(".dotted", []byte("dot\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := sh(t, vm, "cat /.dotted; if [ -e /dotted ]; then echo wrong; fi"); got != "dot\n" {
		t.Errorf("what the guest has at /.dotted: %q", got)
	}
	if got, err := fsys.ReadFile(".dotted"); err != nil || string(got) != "dot\n" {
		t.Errorf("a read of .dotted: %q, %v", got, err)
	}
}

// A standard file a host program closed is closed for good: what is
// written to it later is refused, not written to the file the guest
// gave its descriptor next. A directory closed gives no entries more.
func TestHostProgramClosedStandardFile(t *testing.T) {
	got := hosted(t, func(p *linux.Process) error {
		if err := p.Mkdir("/tmp/dir", 0o755); err != nil {
			return err
		}
		for _, name := range []string{"/tmp/dir/a", "/tmp/dir/b"} {
			f, err := p.OpenFile(name, linux.O_WRONLY|linux.O_CREATE, 0o644)
			if err != nil {
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		}
		dir, err := p.Open("/tmp/dir")
		if err != nil {
			return err
		}
		if _, err := dir.ReadDir(1); err != nil {
			return errors.Join(err, dir.Close())
		}
		if err := dir.Close(); err != nil {
			return err
		}
		if _, err := dir.ReadDir(1); !errors.Is(err, fs.ErrClosed) {
			return fmt.Errorf("entries of a closed directory: %w", err)
		}
		if err := p.Stderr().Close(); err != nil {
			return err
		}
		other, err := p.OpenFile("/tmp/other", linux.O_WRONLY|linux.O_CREATE, 0o644)
		if err != nil {
			return err
		}
		if _, err := p.Stderr().Write([]byte("to stderr\n")); !errors.Is(err, fs.ErrClosed) {
			return errors.Join(fmt.Errorf("a write to a closed standard error: %w", err), other.Close())
		}
		if err := other.Close(); err != nil {
			return err
		}
		read, err := p.Open("/tmp/other")
		if err != nil {
			return err
		}
		content, err := io.ReadAll(read)
		if err := errors.Join(err, read.Close()); err != nil {
			return err
		}
		_, err = fmt.Fprintf(p.Stdout(), "%q\n", content)
		return err
	})
	if got != "\"\"\n" {
		t.Errorf("the file that took the closed standard error's descriptor: %s", got)
	}
}
