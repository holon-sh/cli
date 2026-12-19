package installation

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/holon-sh/protocol"

	"oras.land/oras-go/v2/content"
)

type registryItem struct {
	mediaType string
	data      []byte
}

type registryCredential struct{ username, password string }

type imageRegistry struct {
	mu          sync.Mutex
	items       map[string]registryItem
	uploads     map[string][]byte
	credentials map[string]registryCredential
}

func newImageRegistry() *imageRegistry {
	return &imageRegistry{
		items: map[string]registryItem{}, uploads: map[string][]byte{},
		credentials: map[string]registryCredential{"holon": {protocol.UploadUsername, "grant-secret"}},
	}
}

func (r *imageRegistry) authorize(w http.ResponseWriter, request *http.Request) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	path := strings.TrimPrefix(request.URL.Path, "/v2/")
	repository, _, found := strings.Cut(path, "/blobs/")
	if !found {
		repository, _, _ = strings.Cut(path, "/manifests/")
	}
	prefix, _, _ := strings.Cut(repository, "/")
	want := r.credentials[prefix]
	if want.username == "" {
		return true
	}
	user, password, ok := request.BasicAuth()
	if ok && user == want.username && password == want.password {
		return true
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
	w.WriteHeader(http.StatusUnauthorized)
	return false
}

func (r *imageRegistry) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	if !r.authorize(w, request) {
		return
	}
	path := strings.TrimPrefix(request.URL.Path, "/v2/")
	if strings.Contains(path, "/blobs/uploads/") || strings.HasSuffix(path, "/blobs/uploads") {
		r.upload(w, request)
		return
	}
	if request.Method == http.MethodPut && strings.Contains(path, "/manifests/") {
		body, _ := io.ReadAll(request.Body)
		digest := digest.FromBytes(body).String()
		repository, _, _ := strings.Cut(path, "/manifests/")
		item := registryItem{mediaType: request.Header.Get("Content-Type"), data: body}
		var references ocispec.Manifest
		_ = json.Unmarshal(body, &references)
		r.mu.Lock()
		for _, blob := range append(references.Layers, references.Config) {
			if _, ok := r.items[repository+"/blobs/"+blob.Digest.String()]; blob.Digest != "" && !ok {
				r.mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		r.items[path], r.items[repository+"/manifests/"+digest] = item, item
		r.mu.Unlock()
		w.Header().Set("Docker-Content-Digest", digest)
		w.WriteHeader(http.StatusCreated)
		return
	}
	r.mu.Lock()
	item, ok := r.items[path]
	r.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", item.mediaType)
	w.Header().Set("Content-Length", strconv.Itoa(len(item.data)))
	w.Header().Set("Docker-Content-Digest", digest.FromBytes(item.data).String())
	_, _ = w.Write(item.data)
}

func (r *imageRegistry) upload(w http.ResponseWriter, request *http.Request) {
	path := strings.TrimPrefix(request.URL.Path, "/v2/")
	repository, _, _ := strings.Cut(path, "/blobs/")
	if request.Method == http.MethodPost {
		r.mu.Lock()
		if source := request.URL.Query().Get("from"); source != "" {
			digest := request.URL.Query().Get("mount")
			if item, ok := r.items[source+"/blobs/"+digest]; ok {
				r.items[repository+"/blobs/"+digest] = item
				r.mu.Unlock()
				w.Header().Set("Docker-Content-Digest", digest)
				w.Header().Set("Location", "/v2/"+repository+"/blobs/"+digest)
				w.WriteHeader(http.StatusCreated)
				return
			}
		}
		id := strconv.Itoa(len(r.uploads))
		path = repository + "/blobs/uploads/" + id
		r.uploads[path] = nil
		r.mu.Unlock()
		w.Header().Set("Location", "/v2/"+path)
		w.WriteHeader(http.StatusAccepted)
		return
	}
	body, _ := io.ReadAll(request.Body)
	r.mu.Lock()
	r.uploads[path] = body
	r.items[repository+"/blobs/"+request.URL.Query().Get("digest")] = registryItem{data: body}
	r.mu.Unlock()
	w.Header().Set("Location", "/v2/"+path)
	w.WriteHeader(http.StatusCreated)
}

func addTestIndex(registry *imageRegistry, children ...ocispec.Descriptor) ocispec.Descriptor {
	data, _ := json.Marshal(ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex, Manifests: children,
	})
	descriptor := content.NewDescriptorFromBytes(ocispec.MediaTypeImageIndex, data)
	registry.items["source/manifests/"+descriptor.Digest.String()] = registryItem{mediaType: descriptor.MediaType, data: data}
	return descriptor
}

func addTestImage(t *testing.T, registry *imageRegistry, architecture string, config ocispec.ImageConfig, files map[string][]byte) ocispec.Descriptor {
	t.Helper()
	var raw bytes.Buffer
	archive := tar.NewWriter(&raw)
	archiveFiles := fstest.MapFS{}
	for name, data := range files {
		archiveFiles[name] = &fstest.MapFile{Data: data, Mode: 0o755}
	}
	if err := archive.AddFS(archiveFiles); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	layer := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, raw.Bytes())
	registry.items["source/blobs/"+layer.Digest.String()] = registryItem{data: raw.Bytes()}
	configuration, _ := json.Marshal(ocispec.Image{
		Platform: ocispec.Platform{OS: "linux", Architecture: architecture}, Config: config,
		RootFS:  ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{layer.Digest}},
		History: []ocispec.History{{CreatedBy: "original image"}},
	})
	configDescriptor := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, configuration)
	registry.items["source/blobs/"+configDescriptor.Digest.String()] = registryItem{data: configuration}
	manifest, _ := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		Config: configDescriptor, Layers: []ocispec.Descriptor{layer}, Annotations: map[string]string{"example": "preserved"},
	})
	descriptor := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifest)
	registry.items["source/manifests/"+descriptor.Digest.String()] = registryItem{mediaType: descriptor.MediaType, data: manifest}
	descriptor.Platform = &ocispec.Platform{OS: "linux", Architecture: architecture}
	return descriptor
}
