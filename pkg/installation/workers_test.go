package installation

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/cli/pkg/recipe"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
)

type benchmarkActivity struct {
	active, peak, started atomic.Int64
}

func (a *benchmarkActivity) enter() func() {
	a.started.Add(1)
	active := a.active.Add(1)
	for peak := a.peak.Load(); active > peak && !a.peak.CompareAndSwap(peak, active); peak = a.peak.Load() {
	}
	return func() { a.active.Add(-1) }
}

func BenchmarkBuildWorkers(b *testing.B) {
	for _, count := range []int{4, 16, 32} {
		b.Run(fmt.Sprintf("apps=%d", count), func(b *testing.B) {
			benchmarkBuild(b, count, 1)
		})
	}
	for _, count := range []int{4, 16, 64} {
		b.Run(fmt.Sprintf("layers=%d", count), func(b *testing.B) {
			benchmarkBuild(b, 1, count)
		})
	}
}

func benchmarkBuild(b *testing.B, apps, layers int) {
	registry := newImageRegistry()
	registry.credentials = nil
	base, baseLayers := benchmarkBaseImage(registry, layers)
	frozen := make(map[string]digest.Digest, apps)
	sources := make(map[string]sourceBuild, apps)
	repos := make(map[string]string, apps)
	root := b.TempDir()
	var manifest manifestSpec
	for i := range apps {
		name := fmt.Sprintf("app-%d", i)
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "server.js"), []byte(strings.Repeat("console.log('hello');\n", 2048)), 0o644); err != nil {
			b.Fatal(err)
		}
		app := manifestApp{Name: name, Path: dir, resolved: resolvedApp{
			App:   protocol.App{Name: name, BuildRuntime: protocol.BuildRuntime{Port: 3000}},
			types: &preparedTypes{root: dir, prepared: &typegen.Prepared{}},
		}}
		manifest.Apps = append(manifest.Apps, app)
		sources[dir] = sourceBuild{app: app, entry: "server.js", recipe: recipe.Recipe{Serve: []string{"node"}}}
		repos[name] = "holon/upload/" + name
		frozen[name] = registry.addFrozenImage(name, base)
	}
	var builds, mounts benchmarkActivity
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sessions/build/apps/{app}/build", func(w http.ResponseWriter, req *http.Request) {
		defer builds.enter()()
		if size, err := io.Copy(io.Discard, req.Body); size == 0 || err != nil {
			b.Errorf("upload overlay = %d bytes, %v", size, err)
			http.Error(w, "invalid overlay", http.StatusBadRequest)
			return
		}
		time.Sleep(10 * time.Millisecond)
		installationtest.WriteJSON(w, runtimecontract.BuildReply{Image: frozen[req.PathValue("app")].String()})
	})
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && req.URL.Query().Get("mount") != "" {
			defer mounts.enter()()
			time.Sleep(10 * time.Millisecond)
		}
		registry.ServeHTTP(w, req)
	})
	server := httptest.NewTLSServer(mux)
	b.Cleanup(server.Close)
	host := strings.TrimPrefix(server.URL, "https://")
	manager := &Client{client: newAPIClient(server.URL, installationtest.OriginClient(server), 0)}
	session := &buildSession{manager: manager, sources: sources, session: protocol.SessionResponse{Name: "build"}}

	b.ReportAllocs()
	for b.Loop() {
		upload := &imageUpload{client: server.Client(), grant: protocol.UploadGrant{
			Registry: host, Repositories: repos, Grant: "grant-secret",
		}}
		result, err := buildSources(b.Context(), manifest, upload, buildOptions{host: protocol.AdminHost, build: session})
		if err != nil {
			b.Fatal(err)
		}
		for i, app := range result.Apps {
			if app.Name != manifest.Apps[i].Name {
				b.Fatalf("build reordered app %d to %s", i, app.Name)
			}
			checkBenchmarkImage(b, registry, app, host+"/"+repos[app.Name], baseLayers)
		}
	}
	if builds.started.Load() != int64(b.N*apps) || mounts.started.Load() != int64(b.N*apps*layers) {
		b.Fatalf("built %d apps and mounted %d layers", builds.started.Load(), mounts.started.Load())
	}
	b.ReportMetric(float64(builds.peak.Load()), "peak-build-requests")
	b.ReportMetric(float64(mounts.peak.Load()), "peak-mount-requests")
}

func benchmarkBaseImage(registry *imageRegistry, size int) (digest.Digest, []ocispec.Descriptor) {
	var layers []ocispec.Descriptor
	config := ocispec.Image{
		Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
		RootFS:   ocispec.RootFS{Type: "layers"},
	}
	for i := range size {
		payload := []byte(fmt.Sprintf("base layer %d", i))
		layer := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, payload)
		layers = append(layers, layer)
		config.RootFS.DiffIDs = append(config.RootFS.DiffIDs, layer.Digest)
		registry.items[protocol.BaseRepository+"/blobs/"+layer.Digest.String()] = registryItem{data: payload}
	}
	configJSON, _ := json.Marshal(config)
	configRef := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, configJSON)
	registry.items[protocol.BaseRepository+"/blobs/"+configRef.Digest.String()] = registryItem{data: configJSON}
	manifestJSON, _ := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Layers: layers, Config: configRef,
	})
	child := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifestJSON)
	child.Platform = &config.Platform
	registry.items[protocol.BaseRepository+"/manifests/"+child.Digest.String()] = registryItem{mediaType: child.MediaType, data: manifestJSON}
	index := addTestIndex(registry, child)
	registry.items[protocol.BaseRepository+"/manifests/"+index.Digest.String()] = registry.items["source/manifests/"+index.Digest.String()]
	return index.Digest, layers
}

func checkBenchmarkImage(b *testing.B, registry *imageRegistry, app manifestApp, wantRepo string, base []ocispec.Descriptor) {
	b.Helper()
	repo, ref, ok := strings.Cut(app.resolved.Image, "@")
	if !ok || repo != wantRepo {
		b.Fatalf("%s image = %q, want digest reference in %s", app.Name, app.resolved.Image, wantRepo)
	}
	_, repo, _ = strings.Cut(repo, "/")
	registry.mu.Lock()
	defer registry.mu.Unlock()
	var index ocispec.Index
	if err := json.Unmarshal(registry.items[repo+"/manifests/"+ref].data, &index); err != nil || len(index.Manifests) != 1 {
		b.Fatalf("%s image index = %+v, %v", app.Name, index, err)
	}
	var image ocispec.Manifest
	if err := json.Unmarshal(registry.items[repo+"/manifests/"+index.Manifests[0].Digest.String()].data, &image); err != nil {
		b.Fatal(err)
	}
	want := []digest.Digest{digest.FromString("dependencies of " + app.Name), digest.FromString("source of " + app.Name)}
	for i, layer := range base {
		if i >= len(image.Layers) || image.Layers[i].Digest != layer.Digest {
			b.Fatalf("%s: base layer %d missing or out of order", app.Name, i)
		}
	}
	if got := image.Layers[len(base):]; len(got) != len(want) || got[0].Digest != want[0] || got[1].Digest != want[1] {
		b.Fatalf("%s: unexpected frozen layers %+v", app.Name, got)
	}
	var config ocispec.Image
	if err := json.Unmarshal(registry.items[repo+"/blobs/"+image.Config.Digest.String()].data, &config); err != nil || !slices.Equal(config.Config.Entrypoint, []string{"node", "server.js"}) {
		b.Fatalf("%s: image entrypoint = %v, %v", app.Name, config.Config.Entrypoint, err)
	}
}
