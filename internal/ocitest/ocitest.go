// Package ocitest makes container images for tests: layers, images,
// indexes, and the layouts and archives they come in.
package ocitest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	linux "github.com/goccy/go-linux"
)

// busybox is the base system's BusyBox, a program for the guest's
// processor that needs no other file: what the test images have for
// their programs.
var busybox = sync.OnceValues(func() ([]byte, error) {
	vm, err := linux.New(linux.Config{Limits: linux.Limits{MemoryBytes: 128 << 20}})
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	cmd := vm.Command("cat", "/bin/busybox")
	cmd.Stdout = &out
	if err := errors.Join(cmd.Run(context.Background()), vm.Close()); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
})

// Busybox is the content of a program for the guest's processor that
// needs no other file: BusyBox, which is every tool by its first
// argument or by the name it is called by.
func Busybox(t testing.TB) string {
	t.Helper()
	program, err := busybox()
	if err != nil {
		t.Fatal(err)
	}
	return string(program)
}

// Entry is one entry of a layer's archive.
type Entry struct {
	Header  tar.Header
	Content string
}

// File is a regular file.
func File(name, content string, mode int64) Entry {
	return Entry{tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: mode, Size: int64(len(content))}, content}
}

// Dir is a directory.
func Dir(name string, mode int64) Entry {
	return Entry{Header: tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: mode}}
}

// Symlink is a symbolic link.
func Symlink(name, target string) Entry {
	return Entry{Header: tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target, Mode: 0o777}}
}

// Hardlink is another name of a file the archive has.
func Hardlink(name, target string) Entry {
	return Entry{Header: tar.Header{Typeflag: tar.TypeLink, Name: name, Linkname: target, Mode: 0o644}}
}

// Owned is an entry with its owner set.
func Owned(e Entry, uid, gid int) Entry {
	e.Header.Uid, e.Header.Gid = uid, gid
	return e
}

// Xattr is an entry with an extended attribute set.
func Xattr(e Entry, name, value string) Entry {
	records := map[string]string{}
	for k, v := range e.Header.PAXRecords {
		records[k] = v
	}
	records["SCHILY.xattr."+name] = value
	e.Header.PAXRecords = records
	e.Header.Format = tar.FormatPAX
	return e
}

// Tools are the programs of the test images: BusyBox under the names
// the tests call.
func Tools(t testing.TB) []Entry {
	t.Helper()
	entries := []Entry{Dir("bin/", 0o755), File("bin/busybox", Busybox(t), 0o755)}
	for _, name := range []string{"sh", "cat", "ls", "id", "env", "pwd", "echo", "stat", "readlink", "sleep", "true", "touch", "nc", "tr", "stty", "nslookup", "hostname", "mkdir", "rm", "wget", "sort"} {
		entries = append(entries, Symlink("bin/"+name, "busybox"))
	}
	return entries
}

// Layer is the archive of a layer.
func Layer(t testing.TB, entries ...Entry) []byte {
	t.Helper()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	for _, e := range entries {
		if err := w.WriteHeader(&e.Header); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.Content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// Gzipped is content compressed with gzip.
func Gzipped(t testing.TB, content []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	if _, err := w.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// DigestOf is the digest that names content.
func DigestOf(content []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(content)) }

// Config is an image's configuration document.
type Config struct {
	Architecture string       `json:"architecture"`
	OS           string       `json:"os"`
	Config       ImageSection `json:"config"`
}

// ImageSection is what a configuration says about an image's programs.
type ImageSection struct {
	User       string   `json:",omitempty"`
	Env        []string `json:",omitempty"`
	Entrypoint []string `json:",omitempty"`
	Cmd        []string `json:",omitempty"`
	WorkingDir string   `json:",omitempty"`
	// ExposedPorts and Volumes are named by the members.
	ExposedPorts map[string]struct{} `json:",omitempty"`
	Volumes      map[string]struct{} `json:",omitempty"`
	StopSignal   string              `json:",omitempty"`
	Healthcheck  *Healthcheck        `json:",omitempty"`
}

// Healthcheck is an image's health check; the times are nanoseconds.
type Healthcheck struct {
	Test        []string
	Interval    int64 `json:",omitempty"`
	Timeout     int64 `json:",omitempty"`
	StartPeriod int64 `json:",omitempty"`
	Retries     int   `json:",omitempty"`
}

// ARM64 is the configuration of an image for a machine, with nothing
// said about its programs.
var ARM64 = Config{Architecture: "arm64", OS: "linux"}

// Image is an image as its blobs, by their digests, with the digest of
// its manifest.
type Image struct {
	Blobs    map[string][]byte
	Manifest string
}

type descriptor struct {
	MediaType string            `json:"mediaType"`
	Digest    string            `json:"digest"`
	Size      int               `json:"size"`
	Platform  map[string]string `json:"platform,omitempty"`
}

// Build makes an image of a configuration and layers, which it
// compresses with gzip.
func Build(t testing.TB, config Config, layers ...[]byte) *Image {
	t.Helper()
	image := &Image{Blobs: map[string][]byte{}}
	put := func(kind string, blob []byte) descriptor {
		image.Blobs[DigestOf(blob)] = blob
		return descriptor{MediaType: kind, Digest: DigestOf(blob), Size: len(blob)}
	}
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json"}
	manifest["config"] = put("application/vnd.oci.image.config.v1+json", raw)
	descriptors := []descriptor{}
	for _, l := range layers {
		descriptors = append(descriptors, put("application/vnd.oci.image.layer.v1.tar+gzip", Gzipped(t, l)))
	}
	manifest["layers"] = descriptors
	raw, err = json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	image.Manifest = put("application/vnd.oci.image.manifest.v1+json", raw).Digest
	return image
}

// Index is an index of images, each for a platform ("linux/arm64"),
// with the blobs of all of them.
func Index(t testing.TB, images map[string]*Image) (index []byte, blobs map[string][]byte) {
	t.Helper()
	blobs = map[string][]byte{}
	var manifests []descriptor
	for platform, image := range images {
		for d, blob := range image.Blobs {
			blobs[d] = blob
		}
		system, architecture, _ := strings.Cut(platform, "/")
		manifests = append(manifests, descriptor{
			MediaType: "application/vnd.oci.image.manifest.v1+json", Digest: image.Manifest, Size: len(image.Blobs[image.Manifest]),
			Platform: map[string]string{"os": system, "architecture": architecture},
		})
	}
	index, err := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json", "manifests": manifests})
	if err != nil {
		t.Fatal(err)
	}
	return index, blobs
}

// Layout writes images as an OCI image layout, in a directory of the
// test's.
func Layout(t testing.TB, images map[string]*Image) string {
	t.Helper()
	root := t.TempDir()
	index, blobs := Index(t, images)
	write := func(name string, content []byte) {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`))
	write("index.json", index)
	for d, blob := range blobs {
		write("blobs/sha256/"+strings.TrimPrefix(d, "sha256:"), blob)
	}
	return root
}

// Archived is a directory as a tar file, as docker save writes an
// image layout.
func Archived(t testing.TB, root string) string {
	t.Helper()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	if err := w.AddFS(os.DirFS(root)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "image.tar")
	if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestImage is the image most tests run: programs, users, and files
// that its second layer changes. Its configuration names a user, an
// environment, a working directory that the image does not have, and a
// program.
func TestImage(t testing.TB) *Image {
	lower := append(Tools(t),
		Dir("etc/", 0o755),
		File("etc/passwd", "root:x:0:0:root:/root:/bin/sh\napp:x:1000:1000:app:/home/app:/bin/sh\n4242:x:7:7:named like a number:/:/bin/sh\n", 0o644),
		File("etc/group", "root:x:0:\napp:x:1000:\nextra:x:2000:app,other\nstaff:x:50:\n", 0o644),
		Owned(Dir("home/app/", 0o750), 1000, 1000),
		File("data/keep", "from the first layer\n", 0o644),
		File("data/replaced", "old\n", 0o644),
		File("data/removed", "gone\n", 0o644),
		File("data/dir/inside", "x\n", 0o644),
		File("emptied/old1", "x\n", 0o644),
		File("emptied/sub/old2", "x\n", 0o644),
		Symlink("link", "data"),
		Hardlink("data/second-name", "data/keep"),
		File("secret", "for root\n", 0o600),
	)
	upper := []Entry{
		File("data/replaced", "new\n", 0o644),
		File("data/.wh.removed", "", 0o644),
		// Through the link of the layer below.
		File("link/added-through-link", "y\n", 0o644),
		// A directory that hides what was in it, and what it has now.
		Dir("emptied/", 0o755),
		File("emptied/new", "z\n", 0o644),
		File("emptied/.wh..wh..opq", "", 0o644),
		// A directory where a file was.
		File("data/dir/inside/deeper", "now a directory\n", 0o644),
	}
	config := ARM64
	config.Config = ImageSection{
		User:       "app",
		Env:        []string{"GREETING=hello", "PATH=/bin", "SHARED=image"},
		Entrypoint: []string{"/bin/sh", "-c"},
		Cmd:        []string{"echo default arguments"},
		WorkingDir: "/work/made",
	}
	return Build(t, config, Layer(t, lower...), Layer(t, upper...))
}

// Small is an image with its programs and one file of its own,
// /content.
func Small(t testing.TB, platform Config, content string) *Image {
	platform.Config.Env = []string{"PATH=/bin"}
	return Build(t, platform, Layer(t, append(Tools(t), File("content", content, 0o644))...))
}
