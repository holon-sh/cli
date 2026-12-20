package installation

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/oauth2"
	testingclock "k8s.io/utils/clock/testing"
	"oras.land/oras-go/v2/content"

	"github.com/holon-sh/cli/internal/testfiles"
	sharedcli "github.com/holon-sh/cli/pkg/cli"
	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	manifestFileName = "holon.yaml"
	sourcePackage    = `{"private":true,"engines":{"node":">=22.20.0 <23"}}`
	buildSessionName = "build-session"
	servedContract   = `{"serverInfo":{"name":"example.com/alpha","version":"1","description":"alpha"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"lookup","inputSchema":{"type":"object"}}]}]}}}`
)

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want %q", err, want)
	}
}

func executeCommand(ctx context.Context, args []string, stdout, stderr io.Writer, config commandConfig) error {
	return executeCommandWithInput(ctx, args, nil, stdout, stderr, config)
}

func executeCommandWithInput(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, config commandConfig) error {
	config.Auth.Env = append([]string{"HOLON_ORIGIN="}, config.Auth.Env...)
	cmd := sharedcli.NewCommand("dev", nil)
	cmd.AddCommand(newCommands(config)...)
	cmd.SetArgs(args)
	cmd.SetIn(stdin)
	cmd.SetOut(cmp.Or(stdout, io.Discard))
	cmd.SetErr(cmp.Or(stderr, io.Discard))
	return cmd.ExecuteContext(ctx)
}

func stepUntil(t *testing.T, fc *testingclock.FakeClock, step time.Duration, observed func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := poll(ctx, 5*time.Millisecond, func(context.Context) (bool, error) {
		if observed() {
			return true, nil
		}
		fc.Step(step)
		return false, nil
	}); err != nil {
		t.Fatalf("condition was not observed: %v", err)
	}
}

type fakeWatcher chan fsnotify.Event

func (fakeWatcher) Add(string) error                            { return nil }
func (w fakeWatcher) Close() error                              { close(w); return nil }
func (w fakeWatcher) events() (<-chan fsnotify.Event, <-chan error) { return w, nil }

type fakeFiles struct {
	mu      sync.Mutex
	watcher fakeWatcher
}

func (f *fakeFiles) watch() (fileWatcher, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watcher = make(fakeWatcher)
	return f.watcher, nil
}

func (f *fakeFiles) save(t *testing.T, root string, files map[string]string) {
	t.Helper()
	testfiles.Write(t, root, files)
	f.mu.Lock()
	defer f.mu.Unlock()
	for name := range files {
		f.watcher <- fsnotify.Event{Name: filepath.Join(root, name), Op: fsnotify.Write}
	}
}

type runHarness struct {
	mux            *http.ServeMux
	control        *installationtest.ControlFixtures
	server         *httptest.Server
	registry       *imageRegistry
	registryServer *httptest.Server
	baseHost       string
	files          fakeFiles
	run            commandConfig
}

func newRunHarness(t *testing.T) *runHarness {
	t.Helper()
	h := &runHarness{mux: http.NewServeMux()}
	h.registry, h.registryServer = buildRegistry(t)
	h.control = installationtest.NewControlFixtures(t, h.mux)
	installationtest.MountDeviceAuth(t, h.mux, func() string { return h.server.URL + "/" },
		func(r *http.Request) { installationtest.AssertOrigin(t, r, h.baseHost) }, 3600, 0, nil)
	return h
}

func (h *runHarness) anonymous(prefix string) {
	h.mux.HandleFunc("GET "+protocol.APIPathInfo, func(w http.ResponseWriter, _ *http.Request) {
		installationtest.WriteJSON(w, protocol.Info{
			Installation:          protocol.InstallationReference{Origin: h.server.URL, UID: "test-installation"},
			ImageRepositoryPrefix: prefix,
		})
	})
}

func (h *runHarness) handleGrant(t *testing.T, hostPrefix, registry string, repos map[string]string) {
	t.Helper()
	h.control.Handle([]string{protocol.ToolUploadGrant}, nil, func(w http.ResponseWriter, r *http.Request) {
		if hostPrefix != "" {
			installationtest.AssertOrigin(t, r, hostPrefix+h.baseHost)
		}
		if hostPrefix == "admin." {
			var input protocol.UploadRequest
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Apps) == 0 {
				t.Fatalf("production upload = %#v, %v", input, err)
			}
		}
		installationtest.WriteJSON(w, protocol.UploadGrant{
			Grant: "grant-secret", Registry: cmp.Or(registry, strings.TrimPrefix(h.registryServer.URL, "https://")),
			Repositories: repos, ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339),
		})
	})
}

func (h *runHarness) start(t *testing.T) {
	t.Helper()
	h.server = httptest.NewTLSServer(h.mux)
	t.Cleanup(h.server.Close)
	h.baseHost = strings.TrimPrefix(h.server.URL, "https://")
	stateDir := t.TempDir()
	auth := ClientConfig{
		Env: []string{"DOCKER_HOST=unix:///tmp/holon-test.sock"}, ConfigDir: stateDir,
		HTTPClient: installationtest.OriginClient(h.server),
	}
	manager := newManager(t, h.server, stateDir)
	if manager.info.OAuth != nil {
		seedAdminCredentials(t, manager, oauth2.Token{
			AccessToken: "access-token", RefreshToken: "refresh-token", TokenType: "Bearer", Expiry: time.Now().Add(time.Hour),
		})
	}
	testfiles.Write(t, stateDir, map[string]string{"config.json": fmt.Sprintf(`{"origin":%q}`, h.server.URL)})
	registry, registryHost := h.registryServer, strings.TrimPrefix(h.registryServer.URL, "https://")
	h.run = commandConfig{
		RegistryHTTPClient: installationtest.HTTPClient(func(r *http.Request) (*http.Response, error) {
			orig := r
			r = r.Clone(r.Context())
			if r.URL.Host == "registry.example" {
				r.URL.Host, r.Host = registryHost, registryHost
			}
			resp, err := registry.Client().Transport.RoundTrip(r)
			if resp != nil {
				resp.Request = orig
			}
			return resp, err
		}),
		Auth: auth, watch: h.files.watch,
	}
}

func startDev(t *testing.T, config commandConfig, args ...string) (stdout, stderr *installationtest.ObservedOutput, stop func() error) {
	ctx, cancel := context.WithCancel(t.Context())
	stdout, stderr = &installationtest.ObservedOutput{OnWrite: func(string) {}}, &installationtest.ObservedOutput{OnWrite: func(string) {}}
	done := make(chan error, 1)
	go func() { done <- executeCommand(ctx, append([]string{"dev"}, args...), stdout, stderr, config) }()
	return stdout, stderr, func() error { cancel(); return <-done }
}

func apiSession(names ...string) map[string]any {
	response := installationtest.SessionResponse("gentle-otter-482", "")
	apps := make([]protocol.App, len(names))
	for i, name := range names {
		apps[i] = protocol.App{Name: name}
	}
	response["apps"] = apps
	return response
}

func newManager(t *testing.T, server *httptest.Server, path string) *Client {
	t.Helper()
	m, err := NewClient(t.Context(), ClientConfig{Origin: server.URL, ConfigDir: path, HTTPClient: server.Client()})
	noErr(t, err)
	return m
}

func seedAdminCredentials(t *testing.T, manager *Client, token oauth2.Token) {
	t.Helper()
	refresh := token.RefreshToken
	token.RefreshToken = ""
	manager.state = authState{
		OAuth: credentialTarget(manager.info.OAuth), Version: "test", Refresh: refresh,
		Access: map[string]*oauth2.Token{manager.info.OAuth.AdminAudience: &token},
	}
	noErr(t, manager.withLock(t.Context(), func() error { return manager.writeState(manager.state) }))
}

type registryItem struct {
	mediaType string
	data      []byte
}

type imageRegistry struct {
	mu        sync.Mutex
	items     map[string]registryItem
	uploads   int
	onRequest func(http.ResponseWriter, *http.Request) bool
}

func buildRegistry(t *testing.T) (*imageRegistry, *httptest.Server) {
	t.Helper()
	fixture := &imageRegistry{items: map[string]registryItem{}}
	server := httptest.NewTLSServer(fixture)
	t.Cleanup(server.Close)
	return fixture, server
}

func (r *imageRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if r.onRequest != nil && r.onRequest(w, req) {
		return
	}
	path, body := strings.TrimPrefix(req.URL.Path, "/v2/"), []byte(nil)
	if user, password, _ := req.BasicAuth(); strings.HasPrefix(path, "holon/") && (user != protocol.UploadUsername || password != "grant-secret") {
		w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if req.Method == http.MethodPut {
		body, _ = io.ReadAll(req.Body)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	query := req.URL.Query()
	if repo, _, ok := strings.Cut(path, "/blobs/uploads"); ok {
		loc, status, blobs := repo+"/blobs/uploads/"+strconv.Itoa(r.uploads), http.StatusAccepted, repo+"/blobs/"
		if item, held := r.items[query.Get("from")+"/blobs/"+query.Get("mount")]; held {
			loc, status, r.items[blobs+query.Get("mount")] = blobs+query.Get("mount"), http.StatusCreated, item
		} else if req.Method == http.MethodPut {
			status, r.items[blobs+query.Get("digest")] = http.StatusCreated, registryItem{data: body}
		} else {
			r.uploads++
		}
		w.Header().Set("Location", "/v2/"+loc)
		w.WriteHeader(status)
		return
	}
	if req.Method == http.MethodPut {
		repo, _, _ := strings.Cut(path, "/manifests/")
		var refs ocispec.Manifest
		_ = json.Unmarshal(body, &refs)
		for _, blob := range append(refs.Layers, refs.Config) {
			if _, ok := r.items[repo+"/blobs/"+blob.Digest.String()]; blob.Digest != "" && !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		dgst := digest.FromBytes(body).String()
		item := registryItem{mediaType: req.Header.Get("Content-Type"), data: body}
		r.items[path], r.items[repo+"/manifests/"+dgst] = item, item
		w.Header().Set("Docker-Content-Digest", dgst)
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

func (r *imageRegistry) add(repo, kind, mediaType string, value any) ocispec.Descriptor {
	data, ok := value.([]byte)
	if !ok {
		data, _ = json.Marshal(value)
	}
	desc := content.NewDescriptorFromBytes(mediaType, data)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items[repo+"/"+kind+"/"+desc.Digest.String()] = registryItem{mediaType: mediaType, data: data}
	return desc
}

func (r *imageRegistry) addImage(repo string, config ocispec.ImageConfig) ocispec.Descriptor {
	layer, platform := r.add(repo, "blobs", ocispec.MediaTypeImageLayer, []byte("system")), ocispec.Platform{OS: "linux", Architecture: "amd64"}
	img := r.add(repo, "manifests", ocispec.MediaTypeImageManifest, ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Layers: []ocispec.Descriptor{layer},
		Config: r.add(repo, "blobs", ocispec.MediaTypeImageConfig, ocispec.Image{
			Platform: platform, Config: config, RootFS: ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{layer.Digest}},
			History: []ocispec.History{{CreatedBy: "original image"}},
		}),
	})
	img.Platform = &platform
	return img
}

func (r *imageRegistry) addIndex(repo string, config ocispec.ImageConfig) ocispec.Descriptor {
	return r.add(repo, "manifests", ocispec.MediaTypeImageIndex, ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{r.addImage(repo, config)},
	})
}

func (r *imageRegistry) addFrozenImage(app string, base digest.Digest) digest.Digest {
	repo := "holon/upload/" + app
	image := ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"}, Config: ocispec.ImageConfig{WorkingDir: "/app/source"}}
	var layers []ocispec.Descriptor
	for _, layer := range []string{"dependencies", "source"} {
		layers = append(layers, r.add(repo, "blobs", ocispec.MediaTypeImageLayerZstd, []byte(layer+" of "+app)))
		image.RootFS.DiffIDs = append(image.RootFS.DiffIDs, digest.FromString("tar "+layer+" of "+app))
	}
	return r.add(repo, "manifests", ocispec.MediaTypeImageManifest, ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Layers: layers,
		Config: r.add(repo, "blobs", ocispec.MediaTypeImageConfig, image), Annotations: map[string]string{ocispec.AnnotationBaseImageDigest: base.String()},
	}).Digest
}

type buildCall struct {
	app   string
	plan  runtimecontract.Plan
	build runtimecontract.Build
	files map[string][]byte
}

type buildFixture struct {
	base                  digest.Digest
	failure               string
	contractRan, checkRan *runtimecontract.Ran
	duringFreeze          func()

	mu                sync.Mutex
	sessions, deleted int
	running           []protocol.App
	calls             []buildCall
}

func serveBuilds(t *testing.T, h *runHarness) *buildFixture {
	t.Helper()
	f := &buildFixture{base: h.registry.addIndex(protocol.BaseRepository, ocispec.ImageConfig{
		User: "10001:10001", WorkingDir: "/app", Entrypoint: []string{"/holon-mcp-runtime"}, Labels: map[string]string{"base": "development"},
		Env: []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/app", "HOLON_RELOAD_DIR=/app/source"},
	}).Digest}
	session := protocol.SessionResponse{
		Name: buildSessionName, UID: "build-uid", Revision: "1", Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True"}},
	}
	h.control.Handle([]string{protocol.ToolCreateSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		installationtest.AssertOrigin(t, r, "dev."+h.baseHost)
		var req protocol.AppsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		for _, app := range req.Apps {
			if app.Source && (app.Access == nil || app.Access.Server == nil || app.Access.Server.Callers == nil || len(app.Access.Server.Callers) != 0) {
				t.Errorf("build session lets callers reach %+v", app)
			}
		}
		f.mu.Lock()
		f.sessions++
		f.running = req.Apps
		f.mu.Unlock()
		installationtest.WriteJSON(w, session)
	})
	h.control.Handle([]string{protocol.ToolGetAppContract}, map[string]string{"session": buildSessionName}, func(w http.ResponseWriter, r *http.Request) {
		name := installationtest.ToolArguments(r)["app"]
		f.mu.Lock()
		defer f.mu.Unlock()
		if !slices.ContainsFunc(f.running, func(app protocol.App) bool { return !app.Source && app.Name == name }) {
			http.NotFound(w, r)
			return
		}
		installationtest.WriteJSON(w, json.RawMessage(servedContract))
	})
	h.control.Handle([]string{protocol.ToolGetSession, protocol.ToolDeleteSession}, map[string]string{"session": buildSessionName}, func(w http.ResponseWriter, r *http.Request) {
		if installationtest.ToolName(r) == protocol.ToolGetSession {
			installationtest.WriteJSON(w, session)
			return
		}
		f.mu.Lock()
		f.deleted++
		f.mu.Unlock()
		installationtest.WriteJSON(w, protocol.DeleteSessionResult{Deleted: true})
	})
	h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/build", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.PathValue("id") != buildSessionName {
			t.Errorf("build request for %s: %v", r.PathValue("id"), err)
			return
		}
		call := buildCall{app: r.PathValue("app"), files: overlayEntries(t, body)}
		if err := errors.Join(json.Unmarshal(call.files[runtimecontract.PlanFile], &call.plan),
			json.Unmarshal(call.files[runtimecontract.BuildFile], &call.build)); err != nil {
			t.Error(err)
		}
		for _, arg := range call.build.Run {
			if strings.HasPrefix(arg, ".holon/") && call.files[arg] == nil {
				t.Errorf("build of %s runs %s, which its overlay lacks", call.app, arg)
			}
		}
		f.mu.Lock()
		f.calls = append(f.calls, call)
		f.mu.Unlock()
		reply := runtimecontract.BuildReply{Ran: cmp.Or(f.contractRan, &runtimecontract.Ran{Stdout: servedContract})}
		if call.build.Freeze != nil {
			if f.duringFreeze != nil {
				f.duringFreeze()
			}
			if f.failure != "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, f.failure)
				return
			}
			reply.Ran, reply.Image = cmp.Or(f.checkRan, &runtimecontract.Ran{}), h.registry.addFrozenImage(call.app, f.base).String()
		}
		installationtest.WriteJSON(w, reply)
	})
	return f
}

func assembledImage(t *testing.T, registry *imageRegistry, image string) (index ocispec.Index, manifest ocispec.Manifest, config ocispec.Image) {
	t.Helper()
	repo, ref, _ := strings.Cut(strings.TrimPrefix(image, "registry.example/"), "@")
	read := func(name string, value any) {
		registry.mu.Lock()
		defer registry.mu.Unlock()
		noErr(t, json.Unmarshal(registry.items[repo+name].data, value))
	}
	read("/manifests/"+ref, &index)
	read("/manifests/"+index.Manifests[0].Digest.String(), &manifest)
	read("/blobs/"+manifest.Config.Digest.String(), &config)
	return index, manifest, config
}

func overlayEntries(t *testing.T, overlay []byte) map[string][]byte {
	t.Helper()
	dec, err := zstd.NewReader(bytes.NewReader(overlay))
	noErr(t, err)
	defer dec.Close()
	entries := map[string][]byte{}
	for tr := tar.NewReader(dec); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		noErr(t, err)
		data, _ := io.ReadAll(tr)
		entries[h.Name] = append(data, h.Linkname...)
	}
}

func descriptorDocument(name string) map[string]any {
	return map[string]any{
		"$schema": "https://static.modelcontextprotocol.io/schemas/2025-12-11/server.schema.json",
		"name":    "io.github.acme/" + name, "version": "1.4.2", "description": "Example MCP server",
		"packages": []any{map[string]any{
			"registryType": "oci", "identifier": "ghcr.io/acme/" + name + "@sha256:" + strings.Repeat("a", 64),
			"transport": map[string]any{"type": "streamable-http", "url": "http://localhost:3000/mcp"},
		}},
	}
}

func descriptorRegistry(t *testing.T, document map[string]any) protocol.RegistryRef {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"server": document})
	}))
	t.Cleanup(srv.Close)
	return protocol.RegistryRef{Name: document["name"].(string), Version: document["version"].(string), Registry: srv.URL}
}

func writeDescriptor(t *testing.T, path string, document map[string]any) {
	t.Helper()
	data, _ := json.Marshal(document)
	testfiles.Write(t, filepath.Dir(path), map[string]string{filepath.Base(path): string(data)})
}
