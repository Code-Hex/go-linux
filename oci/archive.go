package oci

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
)

// Load makes the image of an archive: a tar file written by docker
// save, podman save or another tool (an OCI image layout, or the
// archive format of older Docker versions), or the directory of an OCI
// image layout. An archive of several images or variants gives the one
// for linux/arm64.
func Load(name string, opts Options) (*Image, error) {
	files, err := openFiles(name)
	if err != nil {
		return nil, fmt.Errorf("oci: %w", err)
	}
	defer files.Close() //nolint:errcheck // only read, and the image is made: its close has nothing to lose
	src, key, err := archiveSource(files)
	if err != nil {
		return nil, fmt.Errorf("oci: %s: %w", name, err)
	}
	image, err := cached(key, opts, func() (*source, error) { return src, nil })
	if err != nil {
		return nil, fmt.Errorf("oci: %s: %w", name, err)
	}
	return image, nil
}

// files are the files of an archive or a directory, by their paths.
type files interface {
	// open opens a file; fs.ErrNotExist says there is none.
	open(name string) (io.ReadCloser, error)
	Close() error
}

func openFiles(name string) (files, error) {
	info, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		root, err := os.OpenRoot(name)
		if err != nil {
			return nil, err
		}
		return directory{root}, nil
	}
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	// Where each file of the archive is: tar keeps them one after
	// another, and the image's documents name the ones to read.
	a := &archive{file: file, at: map[string]*io.SectionReader{}}
	r := tar.NewReader(file)
	for {
		header, err := r.Next()
		if errors.Is(err, io.EOF) {
			return a, nil
		}
		if err != nil {
			return nil, errors.Join(fmt.Errorf("%s: %w", name, err), file.Close())
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		// The archive reader has read the entry's header and nothing
		// behind it: the file's position is where its content starts.
		start, err := file.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, errors.Join(err, file.Close())
		}
		a.at[path.Clean(header.Name)] = io.NewSectionReader(file, start, header.Size)
	}
}

type directory struct{ root *os.Root }

func (d directory) open(name string) (io.ReadCloser, error) {
	return d.root.Open(filepath.FromSlash(name))
}

func (d directory) Close() error { return d.root.Close() }

type archive struct {
	file *os.File
	at   map[string]*io.SectionReader
}

func (a *archive) open(name string) (io.ReadCloser, error) {
	section, ok := a.at[path.Clean(name)]
	if !ok {
		return nil, &os.PathError{Op: "open", Path: name, Err: os.ErrNotExist}
	}
	return io.NopCloser(io.NewSectionReader(section, 0, section.Size())), nil
}

func (a *archive) Close() error { return a.file.Close() }

// document reads a JSON document of the files.
func document(f files, name string, into any) ([]byte, error) {
	r, err := f.open(name)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(r, maxDocument+1))
	if err := errors.Join(err, r.Close()); err != nil {
		return nil, err
	}
	if len(raw) > maxDocument {
		return nil, fmt.Errorf("%s is larger than an image's documents are", name)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return raw, nil
}

// blobPath is the path of a blob in an OCI image layout.
func blobPath(d digest) (string, error) {
	h, err := d.hex()
	if err != nil {
		return "", err
	}
	return "blobs/sha256/" + h, nil
}

// archiveSource finds the image in the files: by the index of an OCI
// image layout, or else by the manifest.json of Docker's older archive
// format. With the image comes the key that names it in the cache.
func archiveSource(f files) (*source, digest, error) {
	var index manifest
	if _, err := document(f, "index.json", &index); err == nil {
		return layoutSource(f, &index, 0)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}
	var images []struct {
		Config string
		Layers []string
	}
	if _, err := document(f, "manifest.json", &images); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", errors.New("neither an OCI image layout (index.json) nor a Docker archive (manifest.json)")
		}
		return nil, "", err
	}
	// The variants of the archive: the one for a machine is taken.
	var mismatch error
	for _, image := range images {
		var config imageConfig
		raw, err := document(f, image.Config, &config)
		if err != nil {
			return nil, "", err
		}
		if config.OS != system || config.Architecture != architecture {
			mismatch = fmt.Errorf("%w: it is for %s/%s", ErrPlatform, config.OS, config.Architecture)
			continue
		}
		// This format names its files by paths, not by their content:
		// the image's key is made of the content itself.
		key := sha256.New()
		key.Write(fmt.Appendf(nil, "%d\n", len(raw)))
		key.Write(raw)
		src := &source{config: raw}
		for _, layer := range image.Layers {
			content, err := f.open(layer)
			if err != nil {
				return nil, "", err
			}
			size, err := io.Copy(key, content)
			if err := errors.Join(err, content.Close()); err != nil {
				return nil, "", err
			}
			key.Write(fmt.Appendf(nil, "\n%d\n", size))
			src.layers = append(src.layers, func() (io.ReadCloser, error) { return f.open(layer) })
		}
		return src, digest("sha256:" + hex.EncodeToString(key.Sum(nil))), nil
	}
	if mismatch != nil {
		return nil, "", mismatch
	}
	return nil, "", errors.New("the archive has no image")
}

// maxIndexDepth is how deep indexes of indexes are followed.
const maxIndexDepth = 8

// layoutSource follows an index of an OCI image layout to the image
// for a machine. The image's key is the digest of its manifest, and
// every blob is checked against the digest that names it.
func layoutSource(f files, index *manifest, depth int) (*source, digest, error) {
	if depth > maxIndexDepth {
		return nil, "", errors.New("indexes nested too deeply")
	}
	chosen, err := platformOf(index)
	if err != nil {
		return nil, "", err
	}
	var m manifest
	if _, err := blobDocument(f, chosen.Digest, &m); err != nil {
		return nil, "", err
	}
	if len(m.Manifests) > 0 {
		return layoutSource(f, &m, depth+1)
	}
	var config imageConfig
	raw, err := blobDocument(f, m.Config.Digest, &config)
	if err != nil {
		return nil, "", err
	}
	src := &source{config: raw}
	for _, layer := range m.Layers {
		layerPath, err := blobPath(layer.Digest)
		if err != nil {
			return nil, "", err
		}
		src.layers = append(src.layers, func() (io.ReadCloser, error) {
			content, err := f.open(layerPath)
			if err != nil {
				return nil, err
			}
			return verifiedBlob(content, layer.Digest)
		})
	}
	return src, chosen.Digest, nil
}

// blobDocument reads a JSON document that is a blob of an image layout,
// and refuses one that is not the content of its digest.
func blobDocument(f files, d digest, into any) ([]byte, error) {
	name, err := blobPath(d)
	if err != nil {
		return nil, err
	}
	raw, err := document(f, name, into)
	if err != nil {
		return nil, err
	}
	if digestOf(raw) != d {
		return nil, fmt.Errorf("%s is not the content of its digest", name)
	}
	return raw, nil
}
