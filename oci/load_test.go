package oci_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func TestLoadTakesTheVariantForTheMachine(t *testing.T) {
	path := ocitest.Layout(t, map[string]*built{
		"linux/amd64": ocitest.Small(t, ocitest.Config{Architecture: "amd64", OS: "linux"}, "for amd64\n"),
		"linux/arm64": ocitest.Small(t, ocitest.ARM64, "for arm64\n"),
	})
	vm := boot(t, load(t, path, options(t)), linux.Config{})
	if got := sh(t, vm, "cat /content"); got != "for arm64\n" {
		t.Errorf("the variant taken: %q", got)
	}

	// An image without a variant for a machine is refused, with the
	// reason.
	other := ocitest.Layout(t, map[string]*built{"linux/amd64": ocitest.Small(t, ocitest.Config{Architecture: "amd64", OS: "linux"}, "x")})
	if image, err := oci.Load(other, options(t)); !errors.Is(err, oci.ErrPlatform) {
		t.Errorf("an image for another processor: %v, %v", image, err)
	}
}

func TestLoadReadsADockerArchive(t *testing.T) {
	// The archive format of older Docker versions: manifest.json names
	// the configuration and the layers, which are not compressed.
	lower := ocitest.Layer(t, append(ocitest.Tools(t), ocitest.File("content", "lower\n", 0o644), ocitest.File("removed", "x", 0o644))...)
	upper := ocitest.Layer(t, ocitest.File("content", "upper\n", 0o644), ocitest.File(".wh.removed", "", 0o644))
	c := ocitest.ARM64
	c.Config.Cmd = []string{"/bin/cat", "/content"}
	rawConfig, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal([]map[string]any{{
		"Config": "config.json", "RepoTags": []string{"test:latest"}, "Layers": []string{"one/layer.tar", "two/layer.tar"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	for name, content := range map[string][]byte{"manifest.json": manifest, "config.json": rawConfig, "one/layer.tar": lower, "two/layer.tar": upper} {
		if err := w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "docker.tar")
	if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	vm := boot(t, load(t, path, options(t)), linux.Config{})
	var said bytes.Buffer
	cmd := vm.Entrypoint()
	cmd.Stdout = &said
	if err := cmd.Run(context.Background()); err != nil || said.String() != "upper\n" {
		t.Errorf("the image's program: %q, %v", said.String(), err)
	}
	if got := sh(t, vm, "ls /removed 2>&1 || true"); !strings.Contains(got, "No such file") {
		t.Errorf("a file the upper layer removes: %q", got)
	}
}

func TestLoadConvertsAnImageOnce(t *testing.T) {
	opts := options(t)
	path := ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.Small(t, ocitest.ARM64, "once\n")})
	first := load(t, path, opts)
	converted, err := filepath.Glob(filepath.Join(opts.CacheDir, "*.erofs"))
	if err != nil || len(converted) != 1 {
		t.Fatalf("the cache after one image: %v, %v", converted, err)
	}
	before, err := os.Stat(converted[0])
	if err != nil {
		t.Fatal(err)
	}
	// The same image again, from another place: the cache's file is
	// taken as it is.
	second := load(t, ocitest.Archived(t, path), opts)
	after, err := os.Stat(converted[0])
	if err != nil {
		t.Fatal(err)
	}
	if again, err := filepath.Glob(filepath.Join(opts.CacheDir, "*.erofs")); err != nil || len(again) != 1 || !after.ModTime().Equal(before.ModTime()) || first.Size() != second.Size() {
		t.Errorf("the cache after the same image again: %v (%v), written %v then %v", again, err, before.ModTime(), after.ModTime())
	}
	// Another image has a file of its own.
	load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.Small(t, ocitest.ARM64, "another\n")}), opts)
	if all, err := filepath.Glob(filepath.Join(opts.CacheDir, "*.erofs")); err != nil || len(all) != 2 {
		t.Errorf("the cache after two images: %v, %v", all, err)
	}
}

func TestLoadRefusesWhatIsNoImage(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	leaving := ocitest.Build(t, ocitest.ARM64, ocitest.Layer(t, ocitest.File("../outside", "x", 0o644)))
	zstd := ocitest.Build(t, ocitest.ARM64)
	for name, path := range map[string]string{
		"a file that is no archive":       write("text", "not an archive"),
		"an archive without an image":     ocitest.Archived(t, t.TempDir()),
		"a missing file":                  filepath.Join(dir, "absent"),
		"a layer with a path out of root": ocitest.Layout(t, map[string]*built{"linux/arm64": leaving}),
		"an image without layers' blobs":  ocitest.Layout(t, map[string]*built{"linux/arm64": {Blobs: map[string][]byte{zstd.Manifest: zstd.Blobs[zstd.Manifest]}, Manifest: zstd.Manifest}}),
	} {
		if image, err := oci.Load(path, options(t)); err == nil {
			closeNow(t, image)
			t.Errorf("%s: loaded", name)
		}
	}
}

// registry serves images as a registry does, to clients that got a
// token from its token service.
type registry struct {
	server *httptest.Server
	// tags are the manifests by tag, blobs everything by digest.
	tags  map[string][]byte
	blobs map[string][]byte
	// asked counts the requests by their paths.
	asked map[string]int
}

func serveRegistry(t *testing.T) *registry {
	r := &registry{tags: map[string][]byte{}, blobs: map[string][]byte{}, asked: map[string]int{}}
	const token = "a-token"
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, req *http.Request) {
		r.asked["token "+req.URL.Query().Get("scope")]++
		user, password, _ := req.BasicAuth()
		if req.URL.Query().Get("service") != "test registry" || (strings.Contains(req.URL.Query().Get("scope"), "private") && (user != "me" || password != "secret")) {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		if _, err := fmt.Fprintf(w, `{"token":%q}`, token); err != nil {
			t.Errorf("token service: %v", err)
		}
	})
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, req *http.Request) {
		parts := strings.Split(strings.TrimPrefix(req.URL.Path, "/v2/"), "/")
		if len(parts) < 3 {
			http.NotFound(w, req)
			return
		}
		repository, kind, name := strings.Join(parts[:len(parts)-2], "/"), parts[len(parts)-2], parts[len(parts)-1]
		if req.Header.Get("Authorization") != "Bearer "+token {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="test registry",scope="repository:%s:pull"`, r.server.URL, repository))
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		r.asked[kind+" "+name]++
		content, ok := r.blobs[name]
		if kind == "manifests" && !ok {
			content, ok = r.tags[repository+":"+name]
		}
		if !ok {
			http.NotFound(w, req)
			return
		}
		if _, err := w.Write(content); err != nil {
			t.Errorf("serve %s: %v", req.URL.Path, err)
		}
	})
	r.server = httptest.NewServer(mux)
	t.Cleanup(r.server.Close)
	return r
}

// host is the registry as a reference names it.
func (r *registry) host() string { return strings.TrimPrefix(r.server.URL, "http://") }

func TestPullGetsAnImageFromARegistry(t *testing.T) {
	r := serveRegistry(t)
	raw, blobs := ocitest.Index(t, map[string]*built{
		"linux/amd64": ocitest.Small(t, ocitest.Config{Architecture: "amd64", OS: "linux"}, "for amd64\n"),
		"linux/arm64": ocitest.Small(t, ocitest.ARM64, "pulled\n"),
	})
	r.blobs = blobs
	r.tags["team/app:v1"] = raw
	single := ocitest.Small(t, ocitest.ARM64, "private\n")
	for d, blob := range single.Blobs {
		r.blobs[d] = blob
	}
	r.tags["private/app:latest"] = single.Blobs[single.Manifest]
	ctx := context.Background()
	opts := options(t)

	image, err := oci.Pull(ctx, r.host()+"/team/app:v1", opts)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, image)
	vm := boot(t, image, linux.Config{})
	if got := sh(t, vm, "cat /content"); got != "pulled\n" {
		t.Errorf("the image pulled: %q", got)
	}
	// Pulled again, the registry is asked which image the tag names,
	// and no blob.
	clear(r.asked)
	again, err := oci.Pull(ctx, r.host()+"/team/app:v1", opts)
	if err != nil {
		t.Fatal(err)
	}
	closeNow(t, again)
	for what := range r.asked {
		if strings.HasPrefix(what, "blobs ") {
			t.Errorf("pulled again: asked for %s", what)
		}
	}

	// An image by its digest, a tag left out, and one that takes a
	// user's name and password.
	byDigest, err := oci.Pull(ctx, r.host()+"/private/app@"+single.Manifest, oci.Options{CacheDir: opts.CacheDir, Username: "me", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	closeNow(t, byDigest)
	latest, err := oci.Pull(ctx, r.host()+"/private/app", oci.Options{CacheDir: opts.CacheDir, Username: "me", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	closeNow(t, latest)
	if image, err := oci.Pull(ctx, r.host()+"/private/app", opts); err == nil {
		closeNow(t, image)
		t.Error("a private image pulled without a password")
	}
	if image, err := oci.Pull(ctx, r.host()+"/team/app:absent", opts); err == nil {
		closeNow(t, image)
		t.Error("a tag the registry does not have: pulled")
	}
}

func TestPullRefusesContentThatIsNotItsDigests(t *testing.T) {
	ctx := context.Background()
	image := ocitest.Small(t, ocitest.ARM64, "content\n")
	for name, change := range map[string]func(r *registry){
		"a layer": func(r *registry) {
			for d, blob := range r.blobs {
				if bytes.HasPrefix(blob, []byte{0x1f, 0x8b}) {
					r.blobs[d] = ocitest.Gzipped(t, ocitest.Layer(t, ocitest.File("content", "swapped\n", 0o644)))
				}
			}
		},
		"the configuration": func(r *registry) {
			for d, blob := range r.blobs {
				if bytes.Contains(blob, []byte(`"architecture"`)) {
					r.blobs[d] = bytes.Replace(blob, []byte("/bin"), []byte("/xyz"), 1)
				}
			}
		},
		"the manifest": func(r *registry) {
			r.blobs[image.Manifest] = append([]byte(" "), r.blobs[image.Manifest]...)
		},
	} {
		r := serveRegistry(t)
		for d, blob := range image.Blobs {
			r.blobs[d] = blob
		}
		change(r)
		opts := options(t)
		if pulled, err := oci.Pull(ctx, r.host()+"/team/app@"+image.Manifest, opts); err == nil {
			closeNow(t, pulled)
			t.Errorf("%s swapped: pulled", name)
		}
		if left, err := filepath.Glob(filepath.Join(opts.CacheDir, "*.erofs")); err != nil || len(left) != 0 {
			t.Errorf("%s swapped: the cache has %v, %v", name, left, err)
		}
	}
}

func TestPullRefusesWhatIsNoReference(t *testing.T) {
	for _, ref := range []string{"", ":tag", "name@sha256:short", "has space:tag", "name:"} {
		if image, err := oci.Pull(context.Background(), ref, options(t)); err == nil {
			closeNow(t, image)
			t.Errorf("%q: pulled", ref)
		}
	}
}

// TestPullOfPublicImages pulls the images that the environment variable
// GO_LINUX_TEST_PULL names (references, separated by spaces) from their
// registries and runs a program of each. Without the variable it does
// nothing: the test suite needs no network.
func TestPullOfPublicImages(t *testing.T) {
	refs := strings.Fields(os.Getenv("GO_LINUX_TEST_PULL"))
	if len(refs) == 0 {
		t.Skip("GO_LINUX_TEST_PULL names no images")
	}
	opts := oci.Options{CacheDir: os.Getenv("GO_LINUX_TEST_CACHE")}
	if opts.CacheDir == "" {
		opts.CacheDir = t.TempDir()
	}
	for _, ref := range refs {
		t.Run(ref, func(t *testing.T) {
			image, err := oci.Pull(context.Background(), ref, opts)
			if err != nil {
				t.Fatal(err)
			}
			closeAtEnd(t, image)
			t.Logf("%d MiB, configuration %+v", image.Size()>>20, image.Config())
			vm := boot(t, image, linux.Config{Limits: linux.Limits{MemoryBytes: 512 << 20}})
			res, err := vm.Exec(context.Background(), "sh", "-c", "cat /etc/os-release; id; pwd; ls / | tr '\\n' ' '")
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("%+v, %v", res, err)
			}
			t.Log(res.Stdout)
		})
	}
}

func TestLoadReadsLayersCompressedWithZstd(t *testing.T) {
	// The layers of ocitest are gzip's; these were compressed with the
	// zstd command (testdata/layer.tar.zst: one file, hello.txt).
	compressed, err := os.ReadFile("testdata/layer.tar.zst")
	if err != nil {
		t.Fatal(err)
	}
	image := ocitest.Build(t, ocitest.ARM64, ocitest.Layer(t, ocitest.Tools(t)...))
	// The second layer of the manifest is the compressed one.
	var manifest map[string]any
	if err := json.Unmarshal(image.Blobs[image.Manifest], &manifest); err != nil {
		t.Fatal(err)
	}
	delete(image.Blobs, image.Manifest)
	image.Blobs[ocitest.DigestOf(compressed)] = compressed
	manifest["layers"] = append(manifest["layers"].([]any), map[string]any{
		"mediaType": "application/vnd.oci.image.layer.v1.tar+zstd", "digest": ocitest.DigestOf(compressed), "size": len(compressed),
	})
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	image.Manifest = ocitest.DigestOf(raw)
	image.Blobs[image.Manifest] = raw
	vm := boot(t, load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": image}), options(t)), linux.Config{})
	const want = "ef2dc74aef928ca1d2bac28e9ee173d14b099eceb14acf820ac9e927464ceed3"
	if got := sh(t, vm, "/bin/busybox sha256sum < /hello.txt"); !strings.HasPrefix(got, want) {
		t.Errorf("the file of the compressed layer: sha256 %s, want %s", got, want)
	}
}

func TestCacheListsAndRemovesImages(t *testing.T) {
	r := serveRegistry(t)
	one, two := ocitest.Small(t, ocitest.ARM64, "one\n"), ocitest.Small(t, ocitest.ARM64, "two\n")
	for _, image := range []*built{one, two} {
		for d, blob := range image.Blobs {
			r.blobs[d] = blob
		}
	}
	r.tags["team/app:v1"] = one.Blobs[one.Manifest]
	r.tags["team/app:stable"] = one.Blobs[one.Manifest]
	r.tags["team/other:latest"] = two.Blobs[two.Manifest]
	ctx := context.Background()
	opts := options(t)
	for _, ref := range []string{"/team/app:v1", "/team/app:stable", "/team/other"} {
		image, err := oci.Pull(ctx, r.host()+ref, opts)
		if err != nil {
			t.Fatal(err)
		}
		closeNow(t, image)
	}
	// And one that no reference names.
	load(t, ocitest.Layout(t, map[string]*built{"linux/arm64": ocitest.Small(t, ocitest.ARM64, "loaded\n")}), opts)

	listed := func() map[string][]string {
		t.Helper()
		images, err := oci.List(opts)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string][]string{}
		for _, image := range images {
			if image.Size == 0 || image.Converted.IsZero() || len(image.ID) != 64 {
				t.Errorf("a listed image: %+v", image)
			}
			out[strings.Join(image.References, " ")] = append(out[strings.Join(image.References, " ")], image.ID)
		}
		return out
	}
	app := r.host() + "/team/app:stable " + r.host() + "/team/app:v1"
	other := r.host() + "/team/other"
	got := listed()
	if len(got) != 3 || len(got[app]) != 1 || len(got[other]) != 1 || len(got[""]) != 1 {
		t.Fatalf("the cache: %v", got)
	}
	// One of an image's two references is removed and the image stays;
	// the other takes the image with it.
	if err := oci.Remove(r.host()+"/team/app:v1", opts); err != nil {
		t.Fatal(err)
	}
	if got := listed(); len(got[r.host()+"/team/app:stable"]) != 1 || len(got) != 3 {
		t.Errorf("after one of two references was removed: %v", got)
	}
	if err := oci.Remove(r.host()+"/team/app:stable", opts); err != nil {
		t.Fatal(err)
	}
	// By the start of its ID, and with its reference.
	loaded, pulled := got[""][0], got[other][0]
	if err := oci.Remove(loaded[:12], opts); err != nil {
		t.Fatal(err)
	}
	if err := oci.Remove(pulled, opts); err != nil {
		t.Fatal(err)
	}
	if got := listed(); len(got) != 0 {
		t.Errorf("after every image was removed: %v", got)
	}
	if err := oci.Remove(r.host()+"/team/app:v1", opts); !errors.Is(err, oci.ErrNotCached) {
		t.Errorf("removing what is not there: %v", err)
	}
	// Pulled again, an image is converted again.
	again, err := oci.Pull(ctx, r.host()+"/team/other", opts)
	if err != nil {
		t.Fatal(err)
	}
	closeNow(t, again)
	if got := listed(); len(got[other]) != 1 {
		t.Errorf("after pulling again: %v", got)
	}
}
