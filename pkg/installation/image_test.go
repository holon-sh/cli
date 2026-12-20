package installation

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"

	"github.com/holon-sh/protocol"
)

type registryItem struct {
	mediaType string
	data      []byte
}

type imageRegistry struct {
	mu      sync.Mutex
	items   map[string]registryItem
	uploads int
}

func buildRegistry(t *testing.T) (*imageRegistry, *httptest.Server) {
	t.Helper()
	fixture := &imageRegistry{items: map[string]registryItem{}}
	server := httptest.NewTLSServer(fixture)
	t.Cleanup(server.Close)
	return fixture, server
}

func (r *imageRegistry) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	path, body := strings.TrimPrefix(request.URL.Path, "/v2/"), []byte(nil)
	if user, password, _ := request.BasicAuth(); strings.HasPrefix(path, "holon/") && (user != protocol.UploadUsername || password != "grant-secret") {
		w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if request.Method == http.MethodPut {
		body, _ = io.ReadAll(request.Body)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	query := request.URL.Query()
	if repository, _, ok := strings.Cut(path, "/blobs/uploads"); ok {
		location, status, blobs := repository+"/blobs/uploads/"+strconv.Itoa(r.uploads), http.StatusAccepted, repository+"/blobs/"
		if item, held := r.items[query.Get("from")+"/blobs/"+query.Get("mount")]; held {
			location, status = blobs+query.Get("mount"), http.StatusCreated
			r.items[location] = item
		} else if request.Method == http.MethodPut {
			status, r.items[blobs+query.Get("digest")] = http.StatusCreated, registryItem{data: body}
		} else {
			r.uploads++
		}
		w.Header().Set("Location", "/v2/"+location)
		w.WriteHeader(status)
		return
	}
	if request.Method == http.MethodPut {
		repository, _, _ := strings.Cut(path, "/manifests/")
		var references ocispec.Manifest
		_ = json.Unmarshal(body, &references)
		for _, blob := range append(references.Layers, references.Config) {
			if _, ok := r.items[repository+"/blobs/"+blob.Digest.String()]; blob.Digest != "" && !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		item := registryItem{mediaType: request.Header.Get("Content-Type"), data: body}
		r.items[path], r.items[repository+"/manifests/"+digest.FromBytes(body).String()] = item, item
		w.Header().Set("Docker-Content-Digest", digest.FromBytes(body).String())
		w.WriteHeader(http.StatusCreated)
		return
	}
	item, ok := r.items[path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", item.mediaType)
	w.Header().Set("Content-Length", strconv.Itoa(len(item.data)))
	w.Header().Set("Docker-Content-Digest", digest.FromBytes(item.data).String())
	_, _ = w.Write(item.data)
}

func (r *imageRegistry) add(repository, kind, mediaType string, value any) ocispec.Descriptor {
	data, ok := value.([]byte)
	if !ok {
		data, _ = json.Marshal(value)
	}
	descriptor := content.NewDescriptorFromBytes(mediaType, data)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items[repository+"/"+kind+"/"+descriptor.Digest.String()] = registryItem{mediaType: mediaType, data: data}
	return descriptor
}

func (r *imageRegistry) addImage(repository string, config ocispec.ImageConfig) ocispec.Descriptor {
	layer := r.add(repository, "blobs", ocispec.MediaTypeImageLayer, []byte("system"))
	platform := ocispec.Platform{OS: "linux", Architecture: "amd64"}
	image := r.add(repository, "manifests", ocispec.MediaTypeImageManifest, ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Layers: []ocispec.Descriptor{layer},
		Config: r.add(repository, "blobs", ocispec.MediaTypeImageConfig, ocispec.Image{
			Platform: platform, Config: config, RootFS: ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{layer.Digest}},
			History: []ocispec.History{{CreatedBy: "original image"}},
		}),
	})
	image.Platform = &platform
	return image
}

func (r *imageRegistry) addIndex(repository string, config ocispec.ImageConfig) ocispec.Descriptor {
	return r.add(repository, "manifests", ocispec.MediaTypeImageIndex, ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{r.addImage(repository, config)},
	})
}

func (r *imageRegistry) fetch(repository string) content.Fetcher {
	return content.FetcherFunc(func(_ context.Context, target ocispec.Descriptor) (io.ReadCloser, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, kind := range []string{"manifests", "blobs"} {
			if item, ok := r.items[repository+"/"+kind+"/"+target.Digest.String()]; ok {
				return io.NopCloser(bytes.NewReader(item.data)), nil
			}
		}
		return nil, io.EOF
	})
}
