package oci

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// imageSuffix ends the names of the cache's image files, after the
// image's key.
var imageSuffix = "." + strconv.Itoa(conversion) + ".erofs"

// cacheDir is the directory of the cache, made if it is missing.
func cacheDir(opts Options) (string, error) {
	dir := opts.CacheDir
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("oci: no cache directory: %w", err)
		}
		dir = filepath.Join(base, "go-linux", "images")
	}
	if err := os.MkdirAll(filepath.Join(dir, "references"), 0o755); err != nil {
		return "", fmt.Errorf("oci: %w", err)
	}
	return dir, nil
}

// named is the cache's record of a reference: a file of the directory
// references, named by the hash of the reference in full.
type named struct {
	// Reference is the reference as it was given to Pull, Full the same
	// in full, which tells two spellings of one reference.
	Reference string `json:"reference"`
	Full      string `json:"full"`
	// Image is the key of the image the reference named when it was
	// last pulled.
	Image string `json:"image"`
}

func recordPath(dir string, full string) string {
	sum := sha256.Sum256([]byte(full))
	return filepath.Join(dir, "references", hex.EncodeToString(sum[:])+".json")
}

// remember records which image a reference named.
func remember(opts Options, parsed reference, given string, key digest) error {
	dir, err := cacheDir(opts)
	if err != nil {
		return err
	}
	image, err := key.hex()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(named{Reference: given, Full: parsed.String(), Image: image})
	if err != nil {
		return fmt.Errorf("oci: %w", err)
	}
	// Written whole or not at all: another process may read it.
	path := recordPath(dir, parsed.String())
	part, err := os.CreateTemp(filepath.Dir(path), "*.part")
	if err != nil {
		return fmt.Errorf("oci: %w", err)
	}
	_, err = part.Write(raw)
	err = errors.Join(err, part.Close())
	if err == nil {
		err = os.Rename(part.Name(), path)
	}
	if err != nil {
		return fmt.Errorf("oci: %w", errors.Join(err, os.Remove(part.Name())))
	}
	return nil
}

// filesEndingIn are the paths of the files of dir whose names end in
// suffix, as the cache names them; a directory that is not there has
// none. The directory's own path is any the user gave, and is no
// pattern.
func filesEndingIn(dir, suffix string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("oci: %w", err)
	}
	var paths []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), suffix) {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths, nil
}

// records are the cache's records of references, with their files.
func records(dir string) (map[string]named, error) {
	files, err := filesEndingIn(filepath.Join(dir, "references"), ".json")
	if err != nil {
		return nil, err
	}
	out := map[string]named{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			continue // removed meanwhile
		}
		var record named
		if json.Unmarshal(raw, &record) == nil && record.Image != "" {
			out[file] = record
		}
	}
	return out, nil
}

// Cached is a converted image of the cache.
type Cached struct {
	// ID names the image: the hexadecimal key of its file.
	ID string
	// References are the references Pull was given for the image, in
	// order; an image that Load made, or whose references have moved
	// on to newer images, has none.
	References []string
	// Size is the size of the image's file in bytes, and Converted when
	// it was made.
	Size      int64
	Converted time.Time
}

// List is what the cache holds, by ID.
func List(opts Options) ([]Cached, error) {
	dir, err := cacheDir(opts)
	if err != nil {
		return nil, err
	}
	files, err := filesEndingIn(dir, imageSuffix)
	if err != nil {
		return nil, err
	}
	known, err := records(dir)
	if err != nil {
		return nil, err
	}
	var images []Cached
	for _, file := range files {
		info, err := os.Stat(file)
		if err != nil {
			continue // removed meanwhile
		}
		image := Cached{ID: strings.TrimSuffix(filepath.Base(file), imageSuffix), Size: info.Size(), Converted: info.ModTime()}
		for _, record := range known {
			if record.Image == image.ID {
				image.References = append(image.References, record.Reference)
			}
		}
		slices.Sort(image.References)
		images = append(images, image)
	}
	slices.SortFunc(images, func(a, b Cached) int { return strings.Compare(a.ID, b.ID) })
	return images, nil
}

// ErrNotCached reports a reference or ID the cache has no image for.
var ErrNotCached = errors.New("oci: no such image in the cache")

// ErrPlatform reports an image that has no variant for a machine's
// system and processor, linux/arm64. (Its text has no "oci:" of its
// own: the errors that wrap it name the package and the image.)
var ErrPlatform = errors.New("the image has no variant for linux/arm64")

// ErrConversion reports the file of an image that another version of
// go-linux converted, which this one does not read: convert the image
// again (golinux save).
var ErrConversion = errors.New("an image converted another way")

// Open opens an image of the cache without asking a registry: by a
// reference Pull was given for it, which opens the image the reference
// named when it was last pulled, or by its ID (or the start of it that
// only one image has). ErrNotCached reports that the cache has none.
func Open(name string, opts Options) (*Image, error) {
	id, err := find(name, opts)
	if err != nil {
		return nil, err
	}
	dir, err := cacheDir(opts)
	if err != nil {
		return nil, err
	}
	image, err := open(filepath.Join(dir, id+imageSuffix))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNotCached, name)
	}
	return image, err
}

// Find tells what the cache holds for a name, as Open takes one,
// without opening the image.
func Find(name string, opts Options) (Cached, error) {
	id, err := find(name, opts)
	if err != nil {
		return Cached{}, err
	}
	images, err := List(opts)
	if err != nil {
		return Cached{}, err
	}
	for _, image := range images {
		if image.ID == id {
			return image, nil
		}
	}
	return Cached{}, fmt.Errorf("%w: %s", ErrNotCached, name)
}

// FindReference tells what the cache holds for an image reference, in
// any of its spellings ("alpine" and "docker.io/library/alpine:latest"
// are one), and ErrNotCached for one it holds nothing for. Unlike Find,
// it takes no name for the start of an ID.
func FindReference(ref string, opts Options) (Cached, error) {
	parsed, err := parseReference(ref)
	if err != nil {
		return Cached{}, err
	}
	dir, err := cacheDir(opts)
	if err != nil {
		return Cached{}, err
	}
	known, err := records(dir)
	if err != nil {
		return Cached{}, err
	}
	if record, ok := known[recordPath(dir, parsed.String())]; ok {
		images, err := List(opts)
		if err != nil {
			return Cached{}, err
		}
		for _, image := range images {
			if image.ID == record.Image {
				return image, nil
			}
		}
	}
	return Cached{}, fmt.Errorf("%w: %s", ErrNotCached, ref)
}

// find is the ID of the cache's image of a reference or of an ID's
// start.
func find(name string, opts Options) (string, error) {
	dir, err := cacheDir(opts)
	if err != nil {
		return "", err
	}
	known, err := records(dir)
	if err != nil {
		return "", err
	}
	if parsed, err := parseReference(name); err == nil {
		if record, ok := known[recordPath(dir, parsed.String())]; ok {
			return record.Image, nil
		}
	}
	images, err := List(opts)
	if err != nil {
		return "", err
	}
	// An ID may come with the name of its hash, as docker writes one.
	start := strings.TrimPrefix(name, "sha256:")
	var matched []string
	for _, image := range images {
		if start != "" && strings.HasPrefix(image.ID, start) {
			matched = append(matched, image.ID)
		}
	}
	switch len(matched) {
	case 0:
		return "", fmt.Errorf("%w: %s", ErrNotCached, name)
	case 1:
		return matched[0], nil
	}
	return "", fmt.Errorf("oci: %s is the start of the IDs of %d images", name, len(matched))
}

// Remove removes an image from the cache: by a reference Pull was
// given for it, which removes the image's file once no other reference
// names it, or by its ID (or the start of it that only one image has),
// which removes the file and every reference to it. Machines that run
// on the image keep running.
func Remove(name string, opts Options) error {
	dir, err := cacheDir(opts)
	if err != nil {
		return err
	}
	known, err := records(dir)
	if err != nil {
		return err
	}
	// A reference first: an ID is not the form of one.
	if parsed, err := parseReference(name); err == nil {
		file := recordPath(dir, parsed.String())
		if record, ok := known[file]; ok {
			if err := os.Remove(file); err != nil {
				return fmt.Errorf("oci: %w", err)
			}
			for other, r := range known {
				if other != file && r.Image == record.Image {
					return nil
				}
			}
			return removeFile(filepath.Join(dir, record.Image+imageSuffix))
		}
	}
	id, err := find(name, opts)
	if err != nil {
		return err
	}
	for file, record := range known {
		if record.Image == id {
			if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("oci: %w", err)
			}
		}
	}
	return removeFile(filepath.Join(dir, id+imageSuffix))
}

func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("oci: %w", err)
	}
	return nil
}
