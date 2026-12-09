package oci_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/goccy/go-linux/internal/ocitest"
	"github.com/goccy/go-linux/oci"
)

// layoutOfImage is the layout of one image, for the machine.
func layoutOfImage(t *testing.T, image *built) string {
	t.Helper()
	return ocitest.Layout(t, map[string]*built{"linux/arm64": image})
}

// cachedFile is the file of the cache that holds the image of an ID.
func cachedFile(t *testing.T, opts oci.Options, id string) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(opts.CacheDir, id+".*"))
	if err != nil || len(files) != 1 {
		t.Fatalf("the cache's file of %s: %v, %v", id, files, err)
	}
	return files[0]
}

// Without a directory of its own the cache is in the user's cache
// directory; a user without one has no cache.
func TestCacheIsInTheUsersCacheDirectory(t *testing.T) {
	home := t.TempDir()
	// The user's cache directory is $HOME/Library/Caches on macOS and
	// $XDG_CACHE_HOME, or else $HOME/.cache, on Linux.
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	user, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	load(t, layoutOfImage(t, plainImage(t, ocitest.ARM64, "default cache")), oci.Options{})
	images, err := oci.List(oci.Options{})
	if err != nil || len(images) != 1 {
		t.Fatalf("the cache of the user: %+v, %v", images, err)
	}
	cachedFile(t, oci.Options{CacheDir: filepath.Join(user, "go-linux", "images")}, images[0].ID)

	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	if images, err := oci.List(oci.Options{}); err == nil {
		t.Errorf("the cache of a user without a cache directory: %+v", images)
	}
}

// A cache directory that cannot be made fails each use of the cache,
// with the reason: a directory cannot be made below a file.
func TestCacheDirectoryThatCannotBeMade(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	opts := oci.Options{CacheDir: filepath.Join(file, "cache")}
	image := plainImage(t, ocitest.ARM64, "nowhere to keep")
	host := serveContent(t, repositoryOf(image))
	uses := map[string]func() error{
		"Load": func() error {
			image, err := oci.Load(layoutOfImage(t, image), opts)
			if err == nil {
				closeNow(t, image)
			}
			return err
		},
		"Pull": func() error {
			image, err := oci.Pull(context.Background(), host+"/team/app:v1", opts)
			if err == nil {
				closeNow(t, image)
			}
			return err
		},
		"List": func() error { _, err := oci.List(opts); return err },
		"Find": func() error { _, err := oci.Find("team/app", opts); return err },
		"Open": func() error {
			image, err := oci.Open("team/app", opts)
			if err == nil {
				closeNow(t, image)
			}
			return err
		},
		"Remove": func() error { return oci.Remove("team/app", opts) },
	}
	for name, use := range uses {
		if err := use(); !errors.Is(err, syscall.ENOTDIR) {
			t.Errorf("%s with a cache directory below a file: %v, want ENOTDIR", name, err)
		}
	}
}

// Open and Find take an image by a reference Pull was given for it, by
// its ID, by the start of its ID, and by its ID named as docker names
// one; what the cache does not have is ErrNotCached.
func TestOpenAndFindAnImageOfTheCache(t *testing.T) {
	image := plainImage(t, ocitest.ARM64, "cached")
	ref := serveContent(t, repositoryOf(image)) + "/team/app:v1"
	// The cache's directory is any path, one that would be a pattern
	// too.
	for _, dir := range []string{"cache", "cache[1]", "cache[", "*?"} {
		t.Run(dir, func(t *testing.T) {
			opts := oci.Options{CacheDir: filepath.Join(t.TempDir(), dir)}
			pulled, err := oci.Pull(context.Background(), ref, opts)
			if err != nil {
				t.Fatal(err)
			}
			closeAtEnd(t, pulled)
			images, err := oci.List(opts)
			if err != nil || len(images) != 1 {
				t.Fatalf("the cache: %+v, %v", images, err)
			}
			id := images[0].ID
			for _, name := range []string{ref, id, id[:7], "sha256:" + id} {
				opened, err := oci.Open(name, opts)
				if err != nil {
					t.Errorf("Open(%q): %v", name, err)
					continue
				}
				if opened.Size() != pulled.Size() || !slices.Equal(opened.Config().Cmd, []string{"cached"}) {
					t.Errorf("Open(%q): size %d, config %+v", name, opened.Size(), opened.Config())
				}
				closeNow(t, opened)
				found, err := oci.Find(name, opts)
				if err != nil || found.ID != id || !slices.Equal(found.References, []string{ref}) {
					t.Errorf("Find(%q): %+v, %v", name, found, err)
				}
				// FindReference takes a reference, never an ID's start.
				found, err = oci.FindReference(name, opts)
				if name == ref {
					if err != nil || found.ID != id {
						t.Errorf("FindReference(%q): %+v, %v", name, found, err)
					}
				} else if err == nil {
					t.Errorf("FindReference(%q) of an ID: %+v", name, found)
				}
			}
			for _, name := range []string{"team/other:v1", "sha256:", "0123456789abcdef"} {
				if opened, err := oci.Open(name, opts); !errors.Is(err, oci.ErrNotCached) {
					if err == nil {
						closeNow(t, opened)
					}
					t.Errorf("Open(%q): %v, want ErrNotCached", name, err)
				}
				if found, err := oci.Find(name, opts); !errors.Is(err, oci.ErrNotCached) {
					t.Errorf("Find(%q): %+v, %v, want ErrNotCached", name, found, err)
				}
			}
			if err := oci.Remove(ref, opts); err != nil {
				t.Fatal(err)
			}
			if images, err := oci.List(opts); err != nil || len(images) != 0 {
				t.Errorf("the cache after Remove: %+v, %v", images, err)
			}
		})
	}
}

// A reference whose image's file has gone from the cache names no image
// there.
func TestReferenceOfARemovedFileIsNotCached(t *testing.T) {
	image := plainImage(t, ocitest.ARM64, "removed behind the cache's back")
	ref := serveContent(t, repositoryOf(image)) + "/team/app:v1"
	opts := options(t)
	pulled, err := oci.Pull(context.Background(), ref, opts)
	if err != nil {
		t.Fatal(err)
	}
	closeNow(t, pulled)
	found, err := oci.Find(ref, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cachedFile(t, opts, found.ID)); err != nil {
		t.Fatal(err)
	}
	if opened, err := oci.Open(ref, opts); !errors.Is(err, oci.ErrNotCached) {
		if err == nil {
			closeNow(t, opened)
		}
		t.Errorf("Open of the reference: %v, want ErrNotCached", err)
	}
	if found, err := oci.Find(ref, opts); !errors.Is(err, oci.ErrNotCached) {
		t.Errorf("Find of the reference: %+v, %v, want ErrNotCached", found, err)
	}
}

// The start of an ID that several images' IDs start with names none of
// them: Find, Open and Remove refuse it, and remove nothing.
func TestStartOfSeveralIDsIsRefused(t *testing.T) {
	opts := options(t)
	// Of 17 images, two have IDs that start with the same hexadecimal
	// digit.
	for i := range 17 {
		load(t, layoutOfImage(t, plainImage(t, ocitest.ARM64, fmt.Sprint("image ", i))), opts)
	}
	images, err := oci.List(opts)
	if err != nil || len(images) != 17 {
		t.Fatalf("the cache: %d images, %v", len(images), err)
	}
	byStart := map[string]int{}
	shared := ""
	for _, image := range images {
		if byStart[image.ID[:1]]++; byStart[image.ID[:1]] > 1 {
			shared = image.ID[:1]
		}
	}
	if found, err := oci.Find(shared, opts); err == nil || errors.Is(err, oci.ErrNotCached) {
		t.Errorf("Find(%q): %+v, %v", shared, found, err)
	}
	// As a reference (a pull's of an image named in hexadecimal digits)
	// it is one the cache holds nothing for.
	if found, err := oci.FindReference(shared, opts); !errors.Is(err, oci.ErrNotCached) {
		t.Errorf("FindReference(%q): %+v, %v, want ErrNotCached", shared, found, err)
	}
	if opened, err := oci.Open(shared, opts); err == nil {
		closeNow(t, opened)
		t.Errorf("Open(%q) opened an image", shared)
	}
	if err := oci.Remove(shared, opts); err == nil {
		t.Errorf("Remove(%q) succeeded", shared)
	}
	if after, err := oci.List(opts); err != nil || len(after) != 17 {
		t.Errorf("after the refusals the cache has %d images, %v", len(after), err)
	}
}

// A file of the cache that is not a converted image is reported, not
// taken for the image.
func TestDamagedFileOfTheCacheIsReported(t *testing.T) {
	opts := options(t)
	path := layoutOfImage(t, plainImage(t, ocitest.ARM64, "damaged"))
	load(t, path, opts)
	images, err := oci.List(opts)
	if err != nil || len(images) != 1 {
		t.Fatalf("the cache: %+v, %v", images, err)
	}
	if err := os.WriteFile(cachedFile(t, opts, images[0].ID), []byte("damaged"), 0o644); err != nil {
		t.Fatal(err)
	}
	if image, err := oci.Load(path, opts); err == nil {
		closeNow(t, image)
		t.Error("Load of an image whose file is damaged: loaded")
	}
	if image, err := oci.Open(images[0].ID, opts); err == nil || errors.Is(err, oci.ErrNotCached) {
		if err == nil {
			closeNow(t, image)
		}
		t.Errorf("Open of a damaged file: %v", err)
	}
}
