package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/internal/ocitest"
	"github.com/goccy/go-linux/oci"
)

// serveRegistry serves images as a registry does: the manifests by
// "repository:tag" and every blob by its digest. It returns the
// registry's host, as a reference names it.
func serveRegistry(t *testing.T, tags map[string][]byte, blobs map[string][]byte) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v2/"), "/")
		if len(parts) < 3 {
			http.NotFound(w, r)
			return
		}
		repository, kind, name := strings.Join(parts[:len(parts)-2], "/"), parts[len(parts)-2], parts[len(parts)-1]
		content, ok := blobs[name]
		if kind == "manifests" && !ok {
			content, ok = tags[repository+":"+name]
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		if _, err := w.Write(content); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

// cachedImages are the images of the user's cache.
func cachedImages(t *testing.T) []oci.Cached {
	t.Helper()
	cached, err := oci.List(oci.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return cached
}

// pull puts images into the user's cache, from a registry or from an
// archive or layout; images lists them by ID, size, the time they were
// converted and their references; rmi takes them out again, by
// reference or ID.
func TestPullImagesAndRemoveThem(t *testing.T) {
	useTestCache(t)
	pushed := ocitest.Small(t, ocitest.ARM64, "pulled\n")
	host := serveRegistry(t, map[string][]byte{"team/app:v1": pushed.Blobs[pushed.Manifest]}, pushed.Blobs)
	reference, layout := host+"/team/app:v1", testImage(t)

	code, stdout, stderr := call(t, "", func() int { return pull([]string{reference, layout}) })
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if code != 0 || stderr != "" || len(lines) != 2 || !strings.HasPrefix(lines[0], reference+": ") || !strings.HasPrefix(lines[1], layout+": ") {
		t.Fatalf("pull: exit code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	for _, line := range lines {
		if !strings.HasSuffix(line, " MiB") {
			t.Errorf("a pulled image's line: %q", line)
		}
	}
	cached := cachedImages(t)
	if len(cached) != 2 {
		t.Fatalf("the cache after the pull: %+v", cached)
	}
	pulledID := strings.TrimPrefix(pushed.Manifest, "sha256:")
	var loadedID string
	for _, image := range cached {
		if image.ID != pulledID {
			loadedID = image.ID
		}
	}

	code, stdout, stderr = call(t, "", images)
	rows := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if code != 0 || stderr != "" || len(rows) != 3 || strings.Join(strings.Fields(rows[0]), " ") != "ID SIZE CONVERTED REFERENCES" {
		t.Fatalf("images: exit code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	for _, row := range rows[1:] {
		fields := strings.Fields(row)
		switch fields[0] {
		case pulledID[:12]:
			if fields[len(fields)-1] != reference {
				t.Errorf("the pulled image listed: %q", row)
			}
		case loadedID[:12]:
			if len(fields) != 5 {
				t.Errorf("the loaded image, which has no reference, listed: %q", row)
			}
		default:
			t.Errorf("an image listed that is not in the cache: %q", row)
		}
	}

	if code, _, stderr := call(t, "", func() int { return remove([]string{reference, loadedID[:12]}) }); code != 0 || stderr != "" {
		t.Errorf("rmi: exit code %d, stderr %q", code, stderr)
	}
	if cached := cachedImages(t); len(cached) != 0 {
		t.Errorf("the cache after rmi: %+v", cached)
	}
	// What is not there is an error, also among what is.
	if code, _, stderr := call(t, "", func() int { return remove([]string{"no-such-image:latest"}) }); code != 1 || stderr == "" {
		t.Errorf("rmi of an image that is not there: exit code %d, stderr %q", code, stderr)
	}
	if code, stdout, stderr := call(t, "", func() int { return pull([]string{host + "/team/app:v2"}) }); code != 1 || stdout != "" || stderr == "" {
		t.Errorf("pull of a tag the registry does not have: exit code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// save writes an image to one file, which oci.Read makes a runnable
// image of again; it needs the file's name, an image there is, and a
// file it can make.
func TestSaveWritesAnImageThatReadOpens(t *testing.T) {
	useTestCache(t)
	layout := testImage(t)
	saved := filepath.Join(t.TempDir(), "image.erofs")
	if code, stdout, stderr := call(t, "", func() int { return save([]string{"-o", saved, layout}) }); code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("save: exit code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	content, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	image, err := oci.Read(bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := image.Close(); err != nil {
			t.Error(err)
		}
	})
	if config := image.Config(); config.User != "app" || config.WorkingDir != "/work/made" {
		t.Errorf("the saved image's configuration: %+v", config)
	}
	vm, err := linux.New(linux.Config{Image: image, Limits: linux.Limits{MemoryBytes: 128 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := vm.Close(); err != nil {
			t.Error(err)
		}
	})
	if result, err := vm.Exec(context.Background(), "cat", "/data/keep"); err != nil || result.Stdout != "from the first layer\n" {
		t.Errorf("a file of the saved image: %+v, %v", result, err)
	}

	missing := filepath.Join(t.TempDir(), "missing", "image.erofs")
	for _, c := range []struct {
		args []string
		code int
	}{
		{[]string{layout}, 2},
		{[]string{"-o", saved}, 2},
		{[]string{"-o", saved, filepath.Join(t.TempDir(), "no-such-layout")}, 1},
		{[]string{"-o", missing, layout}, 1},
	} {
		if code, _, stderr := call(t, "", func() int { return save(c.args) }); code != c.code || stderr == "" {
			t.Errorf("save %q: exit code %d, stderr %q", c.args, code, stderr)
		}
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file of a save that failed: %v", err)
	}
}

// Without a cache directory it can make, the command has no images to
// list, pull or remove.
func TestImagesNeedACacheDirectory(t *testing.T) {
	home := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(home, []byte("in the way\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	layout := testImage(t)
	for name, subcommand := range map[string]func() int{
		"images": images,
		"pull":   func() int { return pull([]string{layout}) },
		"rmi":    func() int { return remove([]string{"alpine"}) },
	} {
		if code, stdout, stderr := call(t, "", subcommand); code != 1 || stdout != "" || stderr == "" {
			t.Errorf("%s: exit code %d, stdout %q, stderr %q", name, code, stdout, stderr)
		}
	}
}
