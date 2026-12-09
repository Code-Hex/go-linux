package oci_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/goccy/go-linux/internal/ocitest"
	"github.com/goccy/go-linux/oci"
)

// serveContent serves the content of each path below /v2/
// ("team/app/manifests/v1"), to anyone; other paths are not found. It
// returns the registry's host.
func serveContent(t *testing.T, content map[string][]byte) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := content[strings.TrimPrefix(r.URL.Path, "/v2/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if _, err := w.Write(body); err != nil {
			t.Errorf("serve %s: %v", r.URL.Path, err)
		}
	}))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

// repositoryOf is the content of the repository team/app with the
// image's blobs and its manifest, by its digest and by the tag v1.
func repositoryOf(image *built) map[string][]byte {
	content := map[string][]byte{"team/app/manifests/v1": image.Blobs[image.Manifest]}
	for d, blob := range image.Blobs {
		content["team/app/blobs/"+d] = blob
		content["team/app/manifests/"+d] = blob
	}
	return content
}

// tagged is the repository's content with the tag v1 naming manifest,
// and manifest's blob there by its digest.
func tagged(content map[string][]byte, manifest []byte) map[string][]byte {
	content = maps.Clone(content)
	content["team/app/manifests/v1"] = manifest
	content["team/app/manifests/"+ocitest.DigestOf(manifest)] = manifest
	return content
}

// Pull refuses an image whose manifests or blobs a registry gives are
// not what they have to be, and says why; the cache is left without a
// file of it.
func TestPullRefusesABrokenImage(t *testing.T) {
	image := plainImage(t, ocitest.ARM64, "pulled")
	config, layer := partsOf(t, image)
	whole := repositoryOf(image)
	without := func(name string) map[string][]byte {
		content := maps.Clone(whole)
		delete(content, name)
		return content
	}
	blob := func(content []byte) map[string][]byte {
		return map[string][]byte{"team/app/blobs/" + ocitest.DigestOf(content): content}
	}
	large := padded(t, mustJSON(t, ocitest.ARM64))
	amd64 := mustJSON(t, ocitest.Config{Architecture: "amd64", OS: "linux"})
	notJSON := []byte("not JSON")
	// A chain of indexes, each naming the one before for the machine.
	chain := maps.Clone(whole)
	next := image.Manifest
	for range 10 {
		index := indexOf(t, descriptorOf(next, "linux/arm64"))
		next = ocitest.DigestOf(index)
		chain["team/app/manifests/"+next] = index
	}
	chain["team/app/manifests/v1"] = chain["team/app/manifests/"+next]
	with := func(content, more map[string][]byte) map[string][]byte {
		content = maps.Clone(content)
		maps.Copy(content, more)
		return content
	}

	// The failures without a kind are those the package gives no
	// structure to tell apart.
	for name, c := range map[string]struct {
		content map[string][]byte
		kind    errorKind
	}{
		"a missing configuration":                       {without("team/app/blobs/" + config), nil},
		"a missing layer":                               {without("team/app/blobs/" + layer), nil},
		"a manifest larger than a document may be":      {tagged(whole, padded(t, manifestOf(t, config, layer))), nil},
		"a manifest that is not JSON":                   {tagged(whole, notJSON), as[*json.SyntaxError]()},
		"an index without a variant for the machine":    {tagged(whole, indexOf(t, descriptorOf(image.Manifest, "linux/amd64"))), is(oci.ErrPlatform)},
		"an index naming a variant by another digest":   {tagged(whole, indexOf(t, descriptorOf("md5:abc", "linux/arm64"))), nil},
		"indexes nested deeper than any tool writes":    {chain, nil},
		"a configuration named by another digest":       {tagged(whole, manifestOf(t, "md5:abc", layer)), nil},
		"a configuration larger than a document may be": {with(tagged(whole, manifestOf(t, ocitest.DigestOf(large), layer)), blob(large)), nil},
		"a configuration that is not JSON":              {with(tagged(whole, manifestOf(t, ocitest.DigestOf(notJSON), layer)), blob(notJSON)), as[*json.SyntaxError]()},
		"a configuration for another processor":         {with(tagged(whole, manifestOf(t, ocitest.DigestOf(amd64), layer)), blob(amd64)), is(oci.ErrPlatform)},
	} {
		opts := options(t)
		pulled, err := oci.Pull(context.Background(), serveContent(t, c.content)+"/team/app:v1", opts)
		if err == nil {
			closeNow(t, pulled)
			t.Errorf("%s: pulled", name)
		} else if !c.kind.matches(err) {
			t.Errorf("%s: %v, an error of another kind", name, err)
		}
		cacheIsEmpty(t, opts, name)
	}
}

// A manifest that the registry breaks off is an error, not a shorter
// manifest.
func TestPullRefusesAManifestCutShort(t *testing.T) {
	image := plainImage(t, ocitest.ARM64, "cut short")
	manifest := image.Blobs[image.Manifest]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// The length said is the whole manifest's; half of it comes.
		w.Header().Set("Content-Length", fmt.Sprint(len(manifest)))
		if _, err := w.Write(manifest[:len(manifest)/2]); err != nil {
			t.Errorf("serve: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	opts := options(t)
	if pulled, err := oci.Pull(context.Background(), strings.TrimPrefix(server.URL, "http://")+"/team/app:v1", opts); err == nil {
		closeNow(t, pulled)
		t.Error("a manifest cut short: pulled")
	} else if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a manifest cut short: %v, want io.ErrUnexpectedEOF", err)
	}
	cacheIsEmpty(t, opts, "a manifest cut short")
}

// closedPort is an address of the host's loopback where nothing
// listens.
//
// A port of 20000 to 29999 is no listener's of port 0: those are given
// from 32768 up on Linux and 49152 up on macOS. One that is free now
// stays free, unless something asks for it by its number: this
// package's tests take 25000 to 29999, and cmd/golinux's, which run
// beside these, 20000 to 24999.
func closedPort(t *testing.T) string {
	t.Helper()
	for port := 25000 + rand.IntN(5000); ; port = 25000 + (port-25000+1)%5000 {
		address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		l, err := net.Listen("tcp", address)
		if err != nil {
			continue
		}
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		return address
	}
}

// Pull reports a registry it cannot reach: one whose address is not
// one, and one that takes no connection.
func TestPullReportsARegistryItCannotReach(t *testing.T) {
	for name, c := range map[string]struct {
		ref  string
		kind errorKind
	}{
		"a port that is not a number": {"localhost:port/team/app:v1", as[*url.Error]()},
		"nothing listening":           {closedPort(t) + "/team/app:v1", is(syscall.ECONNREFUSED)},
	} {
		opts := options(t)
		if pulled, err := oci.Pull(context.Background(), c.ref, opts); err == nil {
			closeNow(t, pulled)
			t.Errorf("%s: pulled", name)
		} else if !c.kind.matches(err) {
			t.Errorf("%s: %v, an error of another kind", name, err)
		}
		cacheIsEmpty(t, opts, name)
	}
}

// serveBehindToken serves image as the repository team/app, its tag
// v1, to clients that send the token "a-token". Others get the
// challenge, in which %s is the registry's own address; the token
// service at /token answers with token.
func serveBehindToken(t *testing.T, image *built, challenge string, token http.HandlerFunc) string {
	t.Helper()
	content := repositoryOf(image)
	mux := http.NewServeMux()
	mux.HandleFunc("/token", token)
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer a-token" {
			w.Header().Set("WWW-Authenticate", strings.ReplaceAll(challenge, "%s", r.Host))
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, ok := content[strings.TrimPrefix(r.URL.Path, "/v2/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if _, err := w.Write(body); err != nil {
			t.Errorf("serve %s: %v", r.URL.Path, err)
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

// answer is a token service that answers with body.
func answer(t *testing.T, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("token service: %v", err)
		}
	}
}

// Pull refuses a registry whose challenge or token service does not
// lead to a token.
func TestPullRefusesAChallengeWithoutAToken(t *testing.T) {
	image := plainImage(t, ocitest.ARM64, "behind a token")
	refused := closedPort(t)
	// The failures without a kind are those the package gives no
	// structure to tell apart.
	for name, c := range map[string]struct {
		challenge string
		token     http.HandlerFunc
		kind      errorKind
	}{
		"a challenge of another scheme":       {`Basic realm="registry"`, answer(t, `{"token":"a-token"}`), nil},
		"a challenge without a token service": {`Bearer service="registry"`, answer(t, `{"token":"a-token"}`), nil},
		"a token service of another scheme":   {`Bearer realm=ftp://%s/token`, answer(t, `{"token":"a-token"}`), nil},
		"a token service that is not there":   {`Bearer realm="http://` + refused + `/token"`, answer(t, `{"token":"a-token"}`), is(syscall.ECONNREFUSED)},
		"a token service answering no JSON":   {`Bearer realm="http://%s/token"`, answer(t, "not JSON"), as[*json.SyntaxError]()},
		"a token service giving no token":     {`Bearer realm="http://%s/token"`, answer(t, `{}`), nil},
	} {
		opts := options(t)
		if pulled, err := oci.Pull(context.Background(), serveBehindToken(t, image, c.challenge, c.token)+"/team/app:v1", opts); err == nil {
			closeNow(t, pulled)
			t.Errorf("%s: pulled", name)
		} else if !c.kind.matches(err) {
			t.Errorf("%s: %v, an error of another kind", name, err)
		}
		cacheIsEmpty(t, opts, name)
	}
}

// A challenge's parameters may be quoted, with a backslash before a
// quote inside, or not, and be followed by one without a value; a token
// service may give its token as access_token, as OAuth 2 does.
func TestPullReadsAChallengeAsRegistriesWriteThem(t *testing.T) {
	image := plainImage(t, ocitest.ARM64, "behind a token")
	var mu sync.Mutex
	var asked []string
	host := serveBehindToken(t, image, `Bearer realm=http://%s/token,service="the \"test\" registry",scope=repository:team/app:pull,flag`,
		func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			asked = append(asked, r.URL.Query().Get("service")+" "+r.URL.Query().Get("scope"))
			mu.Unlock()
			answer(t, `{"access_token":"a-token"}`)(w, r)
		})
	pulled, err := oci.Pull(context.Background(), host+"/team/app:v1", options(t))
	if err != nil {
		t.Fatal(err)
	}
	closeNow(t, pulled)
	if got := pulled.Config().Cmd; !slices.Equal(got, []string{"behind a token"}) {
		t.Errorf("the image pulled: Cmd %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) == 0 || asked[0] != `the "test" registry repository:team/app:pull` {
		t.Errorf("the token service was asked for %q", asked)
	}
}

// rerouted carries the requests of this process's default HTTP client
// to a test server, whatever their host, and keeps the URLs they were
// for.
type rerouted struct {
	to    string
	mu    sync.Mutex
	asked []string
}

func (r *rerouted) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.asked = append(r.asked, req.URL.String())
	r.mu.Unlock()
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host, out.Host = "http", r.to, ""
	return http.DefaultTransport.RoundTrip(out)
}

// A reference without a registry is Docker Hub's, without a name space
// its library's, and without a tag "latest", as docker pull reads one:
// Pull asks registry-1.docker.io over HTTPS, and the cache knows the
// image by each spelling of the reference.
func TestPullReadsAReferenceAsDockerPullDoes(t *testing.T) {
	image := plainImage(t, ocitest.ARM64, "from Docker Hub")
	content := map[string][]byte{"library/alpine/manifests/latest": image.Blobs[image.Manifest]}
	for d, blob := range image.Blobs {
		content["library/alpine/blobs/"+d] = blob
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/token", answer(t, `{"token":"a-token"}`))
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer a-token" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="https://auth.docker.io/token",service="registry.docker.io",scope="repository:library/alpine:pull"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, ok := content[strings.TrimPrefix(r.URL.Path, "/v2/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if _, err := w.Write(body); err != nil {
			t.Errorf("serve %s: %v", r.URL.Path, err)
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	route := &rerouted{to: strings.TrimPrefix(server.URL, "http://")}
	saved := http.DefaultClient.Transport
	http.DefaultClient.Transport = route
	t.Cleanup(func() { http.DefaultClient.Transport = saved })

	opts := options(t)
	for _, ref := range []string{"alpine", "docker.io/library/alpine:latest"} {
		pulled, err := oci.Pull(context.Background(), ref, opts)
		if err != nil {
			t.Fatalf("%s: %v", ref, err)
		}
		closeNow(t, pulled)
	}
	route.mu.Lock()
	asked := slices.Clone(route.asked)
	route.mu.Unlock()
	const manifest = "https://registry-1.docker.io/v2/library/alpine/manifests/latest"
	if len(asked) < 3 || asked[0] != manifest || !strings.HasPrefix(asked[1], "https://auth.docker.io/token?") || asked[2] != manifest {
		t.Errorf("asked for %q", asked)
	}
	for _, name := range []string{"alpine", "alpine:latest", "library/alpine", "docker.io/library/alpine:latest"} {
		found, err := oci.Find(name, opts)
		if err != nil || !slices.Equal(found.References, []string{"docker.io/library/alpine:latest"}) {
			t.Errorf("Find(%q): %+v, %v", name, found, err)
		}
	}
}
