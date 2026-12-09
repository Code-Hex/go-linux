package oci

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// The registry and the name space a reference without one means, as
// docker pull has them.
const (
	defaultRegistry  = "registry-1.docker.io"
	dockerHub        = "docker.io"
	defaultNamespace = "library"
	defaultTag       = "latest"
)

// reference is an image of a registry: REGISTRY/REPOSITORY:TAG or
// REGISTRY/REPOSITORY@DIGEST.
type reference struct {
	registry, repository string
	// tag is the tag or the digest.
	tag string
}

// parseReference reads a reference as docker pull does: without a
// registry it is Docker Hub's, there without a name space "library",
// and without a tag "latest".
func parseReference(ref string) (reference, error) {
	bad := fmt.Errorf("oci: %q is not an image reference", ref)
	r := reference{registry: defaultRegistry, tag: defaultTag}
	name := ref
	if at := strings.IndexByte(name, '@'); at >= 0 {
		if _, err := digest(name[at+1:]).hex(); err != nil {
			return r, bad
		}
		name, r.tag = name[:at], name[at+1:]
	} else if colon := strings.LastIndexByte(name, ':'); colon > strings.LastIndexByte(name, '/') {
		name, r.tag = name[:colon], name[colon+1:]
	}
	// The first part is a registry when it looks like a host: it has a
	// dot or a port, or is localhost.
	first, rest, more := strings.Cut(name, "/")
	if more && (strings.ContainsAny(first, ".:") || first == "localhost") {
		r.registry, name = first, rest
		if first == dockerHub {
			r.registry = defaultRegistry
		}
	}
	if r.registry == defaultRegistry && !strings.Contains(name, "/") {
		name = defaultNamespace + "/" + name
	}
	r.repository = name
	if name == "" || r.tag == "" || strings.ContainsAny(name+r.tag, " \t\n?#") {
		return r, bad
	}
	return r, nil
}

// The kinds of manifests asked for: indexes and image manifests, in the
// OCI's and in Docker's form.
var manifestTypes = []string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}

// registry is one repository of a registry, over HTTP (OCI distribution
// specification).
type registry struct {
	ctx    context.Context
	client *http.Client
	ref    reference
	opts   Options
	// scheme is https, but http for a registry of the machine itself.
	scheme string
	// token is what the registry's token service gave for the
	// repository.
	token string
}

// Pull makes the image of a registry: "alpine:3.22",
// "ghcr.io/owner/name:tag", "registry.example.com:5000/name@sha256:...".
// A reference is read as docker pull reads it. The registry is asked
// which image the reference names each time; the image itself is
// downloaded only when the cache does not have it.
func Pull(ctx context.Context, ref string, opts Options) (*Image, error) {
	parsed, err := parseReference(ref)
	if err != nil {
		return nil, err
	}
	r := &registry{ctx: ctx, client: http.DefaultClient, ref: parsed, opts: opts, scheme: "https"}
	if host, _, _ := strings.Cut(parsed.registry, ":"); host == "localhost" || host == "127.0.0.1" {
		r.scheme = "http"
	}
	m, key, err := r.manifest(parsed.tag, 0)
	if err != nil {
		return nil, fmt.Errorf("oci: %s: %w", ref, err)
	}
	image, err := cached(key, opts, func() (*source, error) {
		body, err := r.blob(m.Config.Digest)
		if err != nil {
			return nil, err
		}
		config, err := io.ReadAll(io.LimitReader(body, maxDocument+1))
		if err := errors.Join(err, body.Close()); err != nil {
			return nil, err
		}
		if len(config) > maxDocument {
			return nil, errors.New("the image's configuration is larger than an image's documents are")
		}
		src := &source{config: config}
		for _, layer := range m.Layers {
			src.layers = append(src.layers, func() (io.ReadCloser, error) { return r.blob(layer.Digest) })
		}
		return src, nil
	})
	if err != nil {
		return nil, fmt.Errorf("oci: %s: %w", ref, err)
	}
	// The cache remembers which image the reference named, for List.
	if err := remember(opts, parsed, ref, key); err != nil {
		return nil, errors.Join(err, image.Close())
	}
	return image, nil
}

// String is the reference in full: registry, repository, and tag or
// digest.
func (r reference) String() string {
	separator := ":"
	if _, err := digest(r.tag).hex(); err == nil {
		separator = "@"
	}
	return r.registry + "/" + r.repository + separator + r.tag
}

// manifest is the image manifest a tag or digest leads to, through the
// index of an image with several variants, with the manifest's digest.
func (r *registry) manifest(tag string, depth int) (*manifest, digest, error) {
	if depth > maxIndexDepth {
		return nil, "", errors.New("indexes nested too deeply")
	}
	response, err := r.get("manifests/"+tag, manifestTypes)
	if err != nil {
		return nil, "", err
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxDocument+1))
	if err := errors.Join(err, response.Body.Close()); err != nil {
		return nil, "", err
	}
	if len(raw) > maxDocument {
		return nil, "", errors.New("the manifest is larger than an image's documents are")
	}
	// A manifest asked for by its digest is the content of that digest.
	if _, err := digest(tag).hex(); err == nil && digestOf(raw) != digest(tag) {
		return nil, "", fmt.Errorf("the registry's manifest is not the content of %s", tag)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, "", fmt.Errorf("the manifest: %w", err)
	}
	if len(m.Manifests) == 0 {
		return &m, digestOf(raw), nil
	}
	chosen, err := platformOf(&m)
	if err != nil {
		return nil, "", err
	}
	if _, err := chosen.Digest.hex(); err != nil {
		return nil, "", err
	}
	return r.manifest(string(chosen.Digest), depth+1)
}

// blob opens a blob of the repository. Reading it to its end checks
// that it is the content of its digest.
func (r *registry) blob(d digest) (io.ReadCloser, error) {
	want, err := d.hex()
	if err != nil {
		return nil, err
	}
	response, err := r.get("blobs/"+string(d), nil)
	if err != nil {
		return nil, err
	}
	return &verified{body: response.Body, hash: sha256.New(), want: want}, nil
}

// verifiedBlob is a blob read from r, checked against its digest when
// read to its end.
func verifiedBlob(r io.ReadCloser, d digest) (io.ReadCloser, error) {
	want, err := d.hex()
	if err != nil {
		return nil, errors.Join(err, r.Close())
	}
	return &verified{body: r, hash: sha256.New(), want: want}, nil
}

// verified is a blob on its way in: its end is an error unless what
// came is the content of the blob's digest.
type verified struct {
	body io.ReadCloser
	hash hash.Hash
	want string
}

func (v *verified) Read(p []byte) (int, error) {
	n, err := v.body.Read(p)
	v.hash.Write(p[:n])
	if err == io.EOF && hex.EncodeToString(v.hash.Sum(nil)) != v.want {
		return n, fmt.Errorf("a blob is not the content of its digest sha256:%s", v.want)
	}
	return n, err
}

func (v *verified) Close() error { return v.body.Close() }

// get requests a path of the repository, with a token of the registry's
// token service once the registry asks for one.
func (r *registry) get(what string, accept []string) (*http.Response, error) {
	address := fmt.Sprintf("%s://%s/v2/%s/%s", r.scheme, r.ref.registry, r.ref.repository, what)
	for attempt := 0; ; attempt++ {
		request, err := http.NewRequestWithContext(r.ctx, http.MethodGet, address, nil)
		if err != nil {
			return nil, err
		}
		for _, kind := range accept {
			request.Header.Add("Accept", kind)
		}
		if r.token != "" {
			request.Header.Set("Authorization", "Bearer "+r.token)
		}
		response, err := r.client.Do(request)
		if err != nil {
			return nil, err
		}
		if response.StatusCode == http.StatusOK {
			return response, nil
		}
		challenge := response.Header.Get("WWW-Authenticate")
		response.Body.Close() //nolint:errcheck // an answer that is not used: its body is dropped unread
		if response.StatusCode != http.StatusUnauthorized || attempt > 0 {
			return nil, fmt.Errorf("the registry answered %s for %s", response.Status, what)
		}
		if err := r.authorize(challenge); err != nil {
			return nil, err
		}
	}
}

// authorize gets a token from the token service a registry's challenge
// names (Bearer realm="URL",service="NAME",scope="SCOPE").
func (r *registry) authorize(challenge string) (err error) {
	scheme, params, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return fmt.Errorf("the registry wants authorization of a kind that is not known: %q", challenge)
	}
	fields := challengeFields(params)
	realm, err := url.Parse(fields["realm"])
	if err != nil || (realm.Scheme != "https" && realm.Scheme != r.scheme) || realm.Host == "" {
		return fmt.Errorf("the registry names no token service: %q", challenge)
	}
	query := realm.Query()
	for _, key := range []string{"service", "scope"} {
		if fields[key] != "" {
			query.Set(key, fields[key])
		}
	}
	realm.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(r.ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return err
	}
	if r.opts.Username != "" {
		request.SetBasicAuth(r.opts.Username, r.opts.Password)
	}
	response, err := r.client.Do(request)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, response.Body.Close()) }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("the registry's token service answered %s", response.Status)
	}
	var answer struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, maxDocument)).Decode(&answer); err != nil {
		return fmt.Errorf("the registry's token service: %w", err)
	}
	if r.token = answer.Token; r.token == "" {
		r.token = answer.AccessToken
	}
	if r.token == "" {
		return errors.New("the registry's token service gave no token")
	}
	return nil
}

// challengeFields reads the parameters of an authentication challenge
// (RFC 9110, auth-param): NAME="VALUE" or NAME=VALUE, separated by
// commas, with \ before a quote or backslash inside quotes.
func challengeFields(params string) map[string]string {
	fields := map[string]string{}
	for params != "" {
		params = strings.TrimLeft(params, " \t,")
		name, rest, ok := strings.Cut(params, "=")
		if !ok {
			break
		}
		var value strings.Builder
		if strings.HasPrefix(rest, `"`) {
			i := 1
			for ; i < len(rest) && rest[i] != '"'; i++ {
				if rest[i] == '\\' && i+1 < len(rest) {
					i++
				}
				value.WriteByte(rest[i])
			}
			rest = rest[min(i+1, len(rest)):]
		} else {
			end := strings.IndexByte(rest, ',')
			if end < 0 {
				end = len(rest)
			}
			value.WriteString(strings.TrimSpace(rest[:end]))
			rest = rest[end:]
		}
		fields[strings.ToLower(strings.TrimSpace(name))] = value.String()
		params = rest
	}
	return fields
}
