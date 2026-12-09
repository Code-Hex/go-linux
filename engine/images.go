package engine

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/oci"
)

// reference is an image's name as a client gives it to pull: a name and
// a tag or digest.
func reference(name, tag string) string {
	switch {
	case tag == "":
		return name
	case strings.HasPrefix(tag, "sha256:"):
		return name + "@" + tag
	}
	return name + ":" + tag
}

// imagePull pulls an image, and tells of it as docker does: a line of
// JSON for each step, a failure as a line too, since the answer has
// begun by then.
func (s *Server) imagePull(w http.ResponseWriter, r *http.Request) error {
	query := r.URL.Query()
	ref := reference(query.Get("fromImage"), query.Get("tag"))
	if query.Get("fromImage") == "" {
		return badRequest("only pulling an image is served (fromImage)")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	lines := json.NewEncoder(w)
	say := func(line map[string]any) {
		lines.Encode(line) //nolint:errcheck // the response has begun: a write that fails has no client left to tell
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	say(map[string]any{"status": "Pulling " + ref + " (linux/arm64)"})
	// As docker's, the status tells whether the pull brought an image the
	// reference did not name before.
	before, err := cachedID(s.opts.Images, ref)
	var after string
	if err == nil {
		var image *oci.Image
		if image, err = oci.Pull(r.Context(), ref, s.opts.Images); err == nil {
			err = image.Close()
		}
	}
	if err == nil {
		after, err = cachedID(s.opts.Images, ref)
	}
	if err != nil {
		// The API streams a pull's failure as a message of the stream,
		// after the status line has gone out: the response itself ends
		// well.
		say(map[string]any{"error": err.Error(), "errorDetail": map[string]string{"message": err.Error()}})
		return nil //nolint:nilerr // see above
	}
	if before != "" && before == after {
		say(map[string]any{"status": "Status: Image is up to date for " + ref})
	} else {
		say(map[string]any{"status": "Status: Downloaded newer image for " + ref})
	}
	return nil
}

// imageID is an image's ID as docker writes one.
func imageID(id string) string { return "sha256:" + id }

// repoTags are an image's references as docker lists them.
func repoTags(references []string) []string {
	// As the API is from 1.43 on: an image of no reference has an empty
	// list, not "<none>:<none>".
	if len(references) == 0 {
		return []string{}
	}
	return references
}

func (s *Server) imageList(w http.ResponseWriter, _ *http.Request) error {
	cached, err := oci.List(s.opts.Images)
	if err != nil {
		return err
	}
	images := []map[string]any{}
	for _, image := range cached {
		images = append(images, map[string]any{
			"Id": imageID(image.ID), "RepoTags": repoTags(image.References), "RepoDigests": []string{},
			"Created": image.Converted.Unix(), "Size": image.Size, "SharedSize": -1, "Containers": -1,
			"Labels": map[string]string{},
		})
	}
	return reply(w, http.StatusOK, images)
}

// cachedImage is the cache's image of a name, with the cache's record
// of it, or the API's "no such image".
func (s *Server) cachedImage(name string) (*oci.Image, oci.Cached, error) {
	cached, err := oci.Find(name, s.opts.Images)
	if err == nil {
		var image *oci.Image
		if image, err = oci.Open(cached.ID, s.opts.Images); err == nil {
			return image, cached, nil
		}
	}
	if errors.Is(err, oci.ErrNotCached) {
		return nil, oci.Cached{}, notFound("No such image: %s", name)
	}
	return nil, oci.Cached{}, err
}

// members is a list as the API writes sets: an object whose members
// are the list's entries.
func members(list []string) map[string]struct{} {
	set := map[string]struct{}{}
	for _, entry := range list {
		set[entry] = struct{}{}
	}
	return set
}

// imageConfig is an image's configuration as the API writes one.
func imageConfig(c linux.ImageConfig) map[string]any {
	config := map[string]any{
		"User": c.User, "Env": c.Env, "Cmd": c.Cmd, "Entrypoint": c.Entrypoint, "WorkingDir": c.WorkingDir,
		"ExposedPorts": members(c.ExposedPorts), "Volumes": members(c.Volumes),
		"Labels": map[string]string{},
	}
	if c.StopSignal != 0 {
		config["StopSignal"] = c.StopSignal.String()
	}
	if h := c.Healthcheck; h != nil {
		config["Healthcheck"] = map[string]any{"Test": h.Test, "Interval": h.Interval, "Timeout": h.Timeout, "StartPeriod": h.StartPeriod, "Retries": h.Retries}
	}
	return config
}

func (s *Server) imageInspect(w http.ResponseWriter, r *http.Request) error {
	name, ok := strings.CutSuffix(r.PathValue("name"), "/json")
	if !ok {
		return notFound("page not found")
	}
	image, cached, err := s.cachedImage(name)
	if err != nil {
		return err
	}
	size, config := image.Size(), image.Config()
	if err := image.Close(); err != nil {
		return err
	}
	return reply(w, http.StatusOK, map[string]any{
		"Id": imageID(cached.ID), "RepoTags": repoTags(cached.References), "RepoDigests": []string{},
		"Created": cached.Converted.UTC().Format("2006-01-02T15:04:05.000000000Z"), "Size": size,
		"Architecture": "arm64", "Os": "linux", "Config": imageConfig(config),
		"RootFS": map[string]any{"Type": "layers", "Layers": []string{}},
	})
}

func (s *Server) imageRemove(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("name")
	if err := oci.Remove(name, s.opts.Images); errors.Is(err, oci.ErrNotCached) {
		return notFound("No such image: %s", name)
	} else if err != nil {
		return err
	}
	return reply(w, http.StatusOK, []map[string]string{{"Untagged": name}})
}

// cachedID is the ID of the cached image a reference names, however
// it is spelled (the cache knows a reference by its full form), or ""
// for none. A reference is never taken for the start of an ID.
func cachedID(opts oci.Options, ref string) (string, error) {
	cached, err := oci.FindReference(ref, opts)
	switch {
	case errors.Is(err, oci.ErrNotCached):
		return "", nil
	case err != nil:
		return "", err
	}
	return cached.ID, nil
}
