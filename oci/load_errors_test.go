package oci_test

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/goccy/go-linux/internal/ocitest"
	"github.com/goccy/go-linux/oci"
)

// plainImage is an image of one file, /content, and no programs: an
// image to convert, not to run. Its configuration's Cmd is the content,
// which tells the images apart.
func plainImage(t *testing.T, config ocitest.Config, content string) *built {
	t.Helper()
	config.Config.Cmd = []string{content}
	return ocitest.Build(t, config, ocitest.Layer(t, ocitest.File("content", content, 0o644)))
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// directoryOf writes files, by their slash-separated paths, in a
// directory of the test's.
func directoryOf(t *testing.T, files map[string][]byte) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// layoutOf writes an OCI image layout as it is given: an index, and
// blobs by their digests whatever they hold.
func layoutOf(t *testing.T, index []byte, blobs map[string][]byte) string {
	t.Helper()
	files := map[string][]byte{"oci-layout": []byte(`{"imageLayoutVersion":"1.0.0"}`), "index.json": index}
	for d, blob := range blobs {
		files["blobs/sha256/"+strings.TrimPrefix(d, "sha256:")] = blob
	}
	return directoryOf(t, files)
}

// descriptorOf points to a manifest or an index, for a platform
// ("linux/arm64") or, with "", for none.
func descriptorOf(digest string, platform string) map[string]any {
	d := map[string]any{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": digest, "size": 0}
	if system, architecture, ok := strings.Cut(platform, "/"); ok {
		d["platform"] = map[string]string{"os": system, "architecture": architecture}
	}
	return d
}

// indexOf is an index of the descriptors.
func indexOf(t *testing.T, manifests ...map[string]any) []byte {
	t.Helper()
	return mustJSON(t, map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json", "manifests": manifests})
}

// manifestOf is an image manifest of a configuration and layers, by
// their digests.
func manifestOf(t *testing.T, config string, layers ...string) []byte {
	t.Helper()
	descriptors := []map[string]any{}
	for _, layer := range layers {
		descriptors = append(descriptors, map[string]any{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": layer, "size": 0})
	}
	return mustJSON(t, map[string]any{
		"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": config, "size": 0},
		"layers": descriptors,
	})
}

// partsOf are the digests of an image's configuration and its one
// layer.
func partsOf(t *testing.T, image *built) (config, layer string) {
	t.Helper()
	var m struct {
		Config struct{ Digest string }
		Layers []struct{ Digest string }
	}
	if err := json.Unmarshal(image.Blobs[image.Manifest], &m); err != nil || len(m.Layers) != 1 {
		t.Fatalf("the manifest of a plain image: %s, %v", image.Blobs[image.Manifest], err)
	}
	return m.Config.Digest, m.Layers[0].Digest
}

// cacheIsEmpty fails the test if the cache directory holds anything
// but its directory of references: an image that failed leaves no
// file, whole or in part.
func cacheIsEmpty(t *testing.T, opts oci.Options, what string) {
	t.Helper()
	entries, err := os.ReadDir(opts.CacheDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "references" {
			t.Errorf("%s: the cache has %s", what, e.Name())
		}
	}
}

// An index whose manifests name no platform has one image, which is
// the one taken; of two such images there is none to choose.
func TestLoadTakesTheOnlyImageOfAnIndexWithoutPlatforms(t *testing.T) {
	image := plainImage(t, ocitest.ARM64, "unnamed")
	loaded := load(t, layoutOf(t, indexOf(t, descriptorOf(image.Manifest, "")), image.Blobs), options(t))
	if got := loaded.Config().Cmd; !slices.Equal(got, []string{"unnamed"}) {
		t.Errorf("the image of an index without platforms: Cmd %q", got)
	}

	other := plainImage(t, ocitest.ARM64, "another")
	blobs := maps.Clone(image.Blobs)
	maps.Copy(blobs, other.Blobs)
	opts := options(t)
	two := layoutOf(t, indexOf(t, descriptorOf(image.Manifest, ""), descriptorOf(other.Manifest, "")), blobs)
	if image, err := oci.Load(two, opts); !errors.Is(err, oci.ErrPlatform) {
		if err == nil {
			closeNow(t, image)
		}
		t.Errorf("two images without platforms: %v, want ErrPlatform", err)
	}
	cacheIsEmpty(t, opts, "two images without platforms")
}

// An index may name another index for a platform, as tools that build
// for several platforms write one: Load follows it to the image. A
// chain of indexes deeper than any tool writes is refused.
func TestLoadFollowsAnIndexOfIndexes(t *testing.T) {
	image := plainImage(t, ocitest.ARM64, "nested")
	inner, blobs := ocitest.Index(t, map[string]*built{"linux/arm64": image})
	blobs[ocitest.DigestOf(inner)] = inner
	loaded := load(t, layoutOf(t, indexOf(t, descriptorOf(ocitest.DigestOf(inner), "linux/arm64")), blobs), options(t))
	if got := loaded.Config().Cmd; !slices.Equal(got, []string{"nested"}) {
		t.Errorf("the image of an index of an index: Cmd %q", got)
	}

	// Each index of the chain names the one before.
	next := ocitest.DigestOf(inner)
	for range 10 {
		index := indexOf(t, descriptorOf(next, "linux/arm64"))
		next = ocitest.DigestOf(index)
		blobs[next] = index
	}
	opts := options(t)
	if image, err := oci.Load(layoutOf(t, indexOf(t, descriptorOf(next, "linux/arm64")), blobs), opts); err == nil {
		closeNow(t, image)
		t.Error("a chain of eleven indexes: loaded")
	}
	cacheIsEmpty(t, opts, "a chain of eleven indexes")
}

// Load refuses an OCI image layout whose documents or blobs are not
// what they have to be, and says why; the cache is left without a file
// of it.
func TestLoadRefusesABrokenLayout(t *testing.T) {
	image := plainImage(t, ocitest.ARM64, "broken")
	config, layer := partsOf(t, image)
	index := func(manifest string) []byte { return indexOf(t, descriptorOf(manifest, "linux/arm64")) }
	// withManifest is the image's layout with another manifest and more
	// blobs.
	withManifest := func(manifest []byte, more map[string][]byte) string {
		blobs := maps.Clone(image.Blobs)
		maps.Copy(blobs, more)
		blobs[ocitest.DigestOf(manifest)] = manifest
		return layoutOf(t, index(ocitest.DigestOf(manifest)), blobs)
	}
	indexIsADirectory := layoutOf(t, nil, image.Blobs)
	if err := os.Remove(filepath.Join(indexIsADirectory, "index.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(indexIsADirectory, "index.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A layer that starts as gzip's do, with a header that is not one.
	notGzip := []byte{0x1f, 0x8b, 0xff, 0xff, 0, 0, 0, 0, 0, 0, 0, 0}
	amd64 := mustJSON(t, ocitest.Config{Architecture: "amd64", OS: "linux"})
	other := ocitest.DigestOf([]byte("other content"))

	// The failures without a kind are those the package gives no
	// structure to tell apart.
	for name, c := range map[string]struct {
		path string
		kind errorKind
	}{
		"an index.json that is a directory":                         {indexIsADirectory, is(syscall.EISDIR)},
		"an index.json larger than an image's documents are":        {layoutOf(t, padded(t, index(image.Manifest)), image.Blobs), nil},
		"an index.json that is not JSON":                            {layoutOf(t, []byte("not JSON"), image.Blobs), as[*json.SyntaxError]()},
		"a manifest named by a digest that is not SHA-256's":        {layoutOf(t, index("sha256:abc"), image.Blobs), nil},
		"a missing manifest":                                        {layoutOf(t, index(image.Manifest), nil), is(fs.ErrNotExist)},
		"a manifest that is not the content of its digest":          {layoutOf(t, index(image.Manifest), map[string][]byte{image.Manifest: []byte("{}")}), nil},
		"a layer named by a digest that is not SHA-256's":           {withManifest(manifestOf(t, config, "md5:abc"), nil), nil},
		"a missing layer":                                           {withManifest(manifestOf(t, config, other), nil), is(fs.ErrNotExist)},
		"a layer shorter than a header that is not its digest's":    {withManifest(manifestOf(t, config, other), map[string][]byte{other: []byte("ab")}), nil},
		"a layer that starts as gzip's do and is not gzip":          {withManifest(manifestOf(t, config, ocitest.DigestOf(notGzip)), map[string][]byte{ocitest.DigestOf(notGzip): notGzip}), is(gzip.ErrHeader)},
		"a configuration for another processor than the index says": {withManifest(manifestOf(t, ocitest.DigestOf(amd64), layer), map[string][]byte{ocitest.DigestOf(amd64): amd64}), is(oci.ErrPlatform)},
	} {
		opts := options(t)
		image, err := oci.Load(c.path, opts)
		if err == nil {
			closeNow(t, image)
			t.Errorf("%s: loaded", name)
		} else if !c.kind.matches(err) {
			t.Errorf("%s: %v, an error of another kind", name, err)
		}
		cacheIsEmpty(t, opts, name)
	}
}

// Load refuses an archive in Docker's older format, here as a
// directory, whose manifest.json does not lead to an image for a
// machine.
func TestLoadRefusesABrokenDockerArchive(t *testing.T) {
	arm64 := mustJSON(t, ocitest.ARM64)
	amd64 := mustJSON(t, ocitest.Config{Architecture: "amd64", OS: "linux"})
	layer := ocitest.Layer(t, ocitest.File("content", "x", 0o644))
	manifest := func(config string, layers ...string) []byte {
		return mustJSON(t, []map[string]any{{"Config": config, "Layers": layers}})
	}
	// The failures without a kind are those the package gives no
	// structure to tell apart.
	for name, c := range map[string]struct {
		files map[string][]byte
		kind  errorKind
	}{
		"a manifest.json that is not JSON": {map[string][]byte{"manifest.json": []byte("[")}, as[*json.SyntaxError]()},
		"a manifest.json without images":   {map[string][]byte{"manifest.json": []byte("[]")}, nil},
		"a missing configuration":          {map[string][]byte{"manifest.json": manifest("config.json", "layer.tar")}, is(fs.ErrNotExist)},
		"an image for another processor only": {map[string][]byte{
			"manifest.json": manifest("config.json", "layer.tar"), "config.json": amd64, "layer.tar": layer,
		}, is(oci.ErrPlatform)},
		"a missing layer": {map[string][]byte{
			"manifest.json": manifest("config.json", "layer.tar"), "config.json": arm64,
		}, is(fs.ErrNotExist)},
		"a layer that is a directory": {map[string][]byte{
			"manifest.json": manifest("config.json", "layer"), "config.json": arm64, "layer/file": layer,
		}, is(syscall.EISDIR)},
	} {
		opts := options(t)
		image, err := oci.Load(directoryOf(t, c.files), opts)
		if err == nil {
			closeNow(t, image)
			t.Errorf("%s: loaded", name)
		} else if !c.kind.matches(err) {
			t.Errorf("%s: %v, an error of another kind", name, err)
		}
		cacheIsEmpty(t, opts, name)
	}
}
