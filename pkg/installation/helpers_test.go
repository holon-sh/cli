package installation

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
	bridgeproxy "github.com/holon-sh/mcp-bridge/proxy"
	"github.com/klauspost/compress/zstd"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	testingclock "k8s.io/utils/clock/testing"
	"oras.land/oras-go/v2/content"

	"github.com/holon-sh/cli/internal/testfiles"
	sharedcli "github.com/holon-sh/cli/pkg/cli"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	manifestFileName = "holon.yaml"
	sourcePackage    = `{"private":true,"engines":{"node":">=22.20.0 <23"}}`
	buildSessionName = "build-session"
	servedContract   = `{"serverInfo":{"name":"example.com/alpha","version":"1","description":"alpha"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"lookup","inputSchema":{"type":"object"}}]}]}}}`
)

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T { t.Helper(); ok(t, err); return v }
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
	_ = json.NewEncoder(w).Encode(value)
}

func httpClient(rt func(*http.Request) (*http.Response, error)) *http.Client {
	return &http.Client{Transport: roundTripFunc(rt)}
}

func originClient(server *httptest.Server) *http.Client {
	transport := server.Client().Transport
	return httpClient(func(r *http.Request) (*http.Response, error) {
		clone := r.Clone(r.Context())
		clone.Host, clone.URL.Host = r.URL.Host, server.Listener.Addr().String()
		return transport.RoundTrip(clone)
	})
}

func assertOrigin(t *testing.T, r *http.Request, want string) {
	t.Helper()
	if r.Host != want {
		t.Errorf("request host = %q, want %q", r.Host, want)
	}
}

func adminAudience(origin string) string {
	a, _ := protocol.HostOrigin(origin, protocol.AdminHost, "")
	return a
}

func toolName(r *http.Request) string { return r.Header.Get("Mcp-Name") }

func toolArgs(r *http.Request) map[string]any {
	data, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(data))
	var input map[string]any
	_ = json.Unmarshal(data, &input)
	return input
}

type controlFixture struct {
	tools   []string
	match   map[string]string
	handler http.HandlerFunc
}

type controlFixtures struct{ entries []controlFixture }

func (f *controlFixtures) Handle(tools []string, match map[string]string, handler http.HandlerFunc) {
	f.entries = append(f.entries, controlFixture{tools, match, handler})
}

func newControlFixtures(t *testing.T, mux *http.ServeMux) *controlFixtures {
	t.Helper()
	fixtures := &controlFixtures{}
	mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch {
		case req.Method == "server/discover":
			writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": mcp.DiscoverResult{
				SupportedVersions: []string{bridgeproxy.CurrentVersion}, Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
			}})
			return
		case req.Method == "notifications/cancelled" && len(req.ID) == 0:
			w.WriteHeader(http.StatusAccepted)
			return
		case req.Method != "tools/call":
			t.Errorf("unexpected MCP method %s", req.Method)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Mcp-Name") != req.Params.Name || r.Header.Get("Mcp-Protocol-Version") != bridgeproxy.CurrentVersion {
			t.Error("missing MCP routing metadata")
		}
		var args map[string]any
		_ = json.Unmarshal(req.Params.Arguments, &args)
		for _, fx := range fixtures.entries {
			matched := slices.Contains(fx.tools, req.Params.Name)
			for k, v := range fx.match {
				matched = matched && args[k] == v
			}
			if !matched {
				continue
			}
			r.Body = io.NopCloser(bytes.NewReader(req.Params.Arguments))
			rec := httptest.NewRecorder()
			fx.handler(rec, r)
			if rec.Code == 401 || rec.Code == 503 {
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
				return
			}
			if rec.Code >= 400 {
				code := map[int]string{
					400: "invalid_request", 403: "forbidden", 404: "not_found",
					409: "conflict", 412: "precondition_failed", 428: "precondition_required",
				}[rec.Code]
				if code == "" {
					t.Fatalf("unexpected fixture status %d", rec.Code)
				}
				writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": mcp.CallToolResult{
					IsError: true, StructuredContent: protocol.ErrorResponse{Error: protocol.Error{Code: code, Message: http.StatusText(rec.Code)}},
				}})
				return
			}
			var output any
			if err := json.Unmarshal(rec.Body.Bytes(), &output); err != nil {
				t.Errorf("invalid tool fixture output: %s", rec.Body)
				http.Error(w, "fixture", http.StatusInternalServerError)
				return
			}
			writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": mcp.CallToolResult{StructuredContent: output}})
			return
		}
		t.Errorf("unexpected tool %s: %s", req.Params.Name, req.Params.Arguments)
		http.NotFound(w, r)
	})
	return fixtures
}

type observedOutput struct {
	mu      sync.Mutex
	buffer  bytes.Buffer
	onWrite func(string)
}

func (w *observedOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buffer.Write(p)
	text := w.buffer.String()
	w.mu.Unlock()
	if w.onWrite != nil {
		w.onWrite(text)
	}
	return n, err
}

func (w *observedOutput) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buffer.String()
}

func mountDeviceAuth(t *testing.T, mux *http.ServeMux, issuer func() string,
	check func(*http.Request), expiresIn, interval int64, tokenHandler http.HandlerFunc,
) {
	t.Helper()
	if check == nil {
		check = func(*http.Request) {}
	}
	mux.HandleFunc(protocol.APIPathInfo, func(w http.ResponseWriter, r *http.Request) {
		check(r)
		writeJSON(w, protocol.Info{
			Installation: protocol.InstallationReference{Origin: "https://" + r.Host, UID: "test-installation"}, Version: "test",
			OAuth: &protocol.OAuthInfo{Issuer: issuer(), AdminAudience: adminAudience(strings.TrimSuffix(issuer(), "/")), CLIClientID: "cli-test"},
		})
	})
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		base := strings.TrimSuffix(issuer(), "/")
		writeJSON(w, map[string]any{
			"issuer": issuer(), "token_endpoint": base + "/token-exchange",
			"device_authorization_endpoint": base + "/device-authorization", "revocation_endpoint": base + "/revoke",
		})
	})
	mux.HandleFunc("/revoke", func(_ http.ResponseWriter, r *http.Request) {
		check(r)
		if r.FormValue("client_id") != "cli-test" || r.FormValue("token_type_hint") != "refresh_token" || r.FormValue("token") == "" {
			t.Errorf("unexpected revocation form: %s", r.Form.Encode())
		}
	})
	mux.HandleFunc("/device-authorization", func(w http.ResponseWriter, r *http.Request) {
		check(r)
		if r.FormValue("client_id") != "cli-test" || r.Form.Has("resource") || r.FormValue("audience") != "" {
			t.Errorf("unexpected device request form: %s", r.Form.Encode())
		}
		writeJSON(w, map[string]any{
			"device_code": "device-secret", "user_code": "ABCD-EFGH",
			"verification_uri": issuer() + "/activate", "expires_in": expiresIn, "interval": interval,
		})
	})
	mux.HandleFunc("/token-exchange", func(w http.ResponseWriter, r *http.Request) {
		check(r)
		valid := !r.Form.Has("resource")
		if r.FormValue("grant_type") == "refresh_token" {
			valid = len(r.Form["resource"]) == 1
		}
		if !valid || r.FormValue("audience") != "" {
			t.Errorf("unexpected token request target: %s", r.Form.Encode())
		}
		tokenHandler(w, r)
	})
}

func machineAuthServer(t *testing.T, tokenHandler http.HandlerFunc) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc(protocol.APIPathInfo, func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, strings.TrimPrefix(server.URL, "https://"))
		writeJSON(w, protocol.Info{
			Installation: protocol.InstallationReference{Origin: server.URL, UID: "test-installation"}, Version: "test",
			OAuth: &protocol.OAuthInfo{Issuer: "https://identity.example/realm", AdminAudience: adminAudience(server.URL), CLIClientID: "human-cli"},
		})
	})
	mux.HandleFunc("/realm/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, "identity.example")
		writeJSON(w, map[string]any{"issuer": "https://identity.example/realm", "token_endpoint": "https://identity.example/token"})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, "identity.example")
		tokenHandler(w, r)
	})
	server = httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	return server
}

// signIn runs holon login against mux, then waits out the device flow's polling interval.
func signIn(t *testing.T, auth ClientConfig, origin string, mux *http.ServeMux) {
	t.Helper()
	auth.Origin = ""
	auth.HTTPClient = httpClient(func(r *http.Request) (*http.Response, error) {
		clone := r.Clone(r.Context())
		clone.Host = r.URL.Host
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, clone)
		return rec.Result(), nil
	})
	synctest.Test(t, func(t *testing.T) {
		if err := executeCommand(t.Context(), []string{"login", origin}, nil, nil, commandConfig{Auth: auth}); err != nil {
			t.Fatalf("login %s: %v", origin, err)
		}
		time.Sleep(time.Minute)
	})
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
	ok(t, wait.PollUntilContextTimeout(t.Context(), 5*time.Millisecond, 10*time.Second, true, func(context.Context) (bool, error) {
		if observed() {
			return true, nil
		}
		fc.Step(step)
		return false, nil
	}))
}

type fakeWatcher chan fsnotify.Event

func (fakeWatcher) Add(string) error                                { return nil }
func (w fakeWatcher) Close() error                                  { close(w); return nil }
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
	control        *controlFixtures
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
	h.control = newControlFixtures(t, h.mux)
	h.control.Handle([]string{protocol.ToolGetIdentity}, nil, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"identity": map[string]any{"issuer": "https://identity.example", "subject": "user-1"}})
	})
	mountDeviceAuth(t, h.mux, func() string { return h.server.URL + "/" },
		func(r *http.Request) { assertOrigin(t, r, h.baseHost) }, 3600, 1, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"token_type": "Bearer", "access_token": "access-token", "refresh_token": "refresh-token", "expires_in": 3600})
		})
	return h
}

func (h *runHarness) start(t *testing.T) {
	t.Helper()
	h.server = httptest.NewTLSServer(h.mux)
	t.Cleanup(h.server.Close)
	h.baseHost = strings.TrimPrefix(h.server.URL, "https://")
	auth := ClientConfig{
		Env: []string{"DOCKER_HOST=unix:///tmp/holon-test.sock"}, ConfigDir: t.TempDir(),
		HTTPClient: originClient(h.server),
	}
	signIn(t, auth, h.server.URL, h.mux)
	registry, registryHost := h.registryServer, strings.TrimPrefix(h.registryServer.URL, "https://")
	h.run = commandConfig{
		RegistryHTTPClient: httpClient(func(r *http.Request) (*http.Response, error) {
			original := r
			r = r.Clone(r.Context())
			if r.URL.Host == "registry.example" {
				r.URL.Host, r.Host = registryHost, registryHost
			}
			resp, err := registry.Client().Transport.RoundTrip(r)
			if resp != nil {
				resp.Request = original
			}
			return resp, err
		}),
		Auth: auth, watch: h.files.watch,
	}
}

func startDev(t *testing.T, config commandConfig, args ...string) (stdout, stderr *observedOutput, stop func() error) {
	ctx, cancel := context.WithCancel(t.Context())
	stdout, stderr = &observedOutput{}, &observedOutput{}
	done := make(chan error, 1)
	go func() { done <- executeCommand(ctx, append([]string{"dev"}, args...), stdout, stderr, config) }()
	return stdout, stderr, func() error { cancel(); return <-done }
}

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
	p, body := strings.TrimPrefix(request.URL.Path, "/v2/"), []byte(nil)
	if user, password, _ := request.BasicAuth(); strings.HasPrefix(p, "holon/") && (user != protocol.UploadUsername || password != "grant-secret") {
		w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if request.Method == http.MethodPut {
		body, _ = io.ReadAll(request.Body)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	q := request.URL.Query()
	if repo, _, ok := strings.Cut(p, "/blobs/uploads"); ok {
		loc, status, blobs := repo+"/blobs/uploads/"+strconv.Itoa(r.uploads), http.StatusAccepted, repo+"/blobs/"
		if item, held := r.items[q.Get("from")+"/blobs/"+q.Get("mount")]; held {
			loc, status = blobs+q.Get("mount"), http.StatusCreated
			r.items[loc] = item
		} else if request.Method == http.MethodPut {
			status, r.items[blobs+q.Get("digest")] = http.StatusCreated, registryItem{data: body}
		} else {
			r.uploads++
		}
		w.Header().Set("Location", "/v2/"+loc)
		w.WriteHeader(status)
		return
	}
	if request.Method == http.MethodPut {
		repo, _, _ := strings.Cut(p, "/manifests/")
		var refs ocispec.Manifest
		_ = json.Unmarshal(body, &refs)
		for _, blob := range append(refs.Layers, refs.Config) {
			if _, ok := r.items[repo+"/blobs/"+blob.Digest.String()]; blob.Digest != "" && !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		item := registryItem{mediaType: request.Header.Get("Content-Type"), data: body}
		r.items[p], r.items[repo+"/manifests/"+digest.FromBytes(body).String()] = item, item
		w.Header().Set("Docker-Content-Digest", digest.FromBytes(body).String())
		w.WriteHeader(http.StatusCreated)
		return
	}
	item, found := r.items[p]
	if !found {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", item.mediaType)
	w.Header().Set("Content-Length", strconv.Itoa(len(item.data)))
	w.Header().Set("Docker-Content-Digest", digest.FromBytes(item.data).String())
	_, _ = w.Write(item.data)
}

func (r *imageRegistry) add(repo, kind, mediaType string, value any) ocispec.Descriptor {
	data, isBytes := value.([]byte)
	if !isBytes {
		data, _ = json.Marshal(value)
	}
	d := content.NewDescriptorFromBytes(mediaType, data)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items[repo+"/"+kind+"/"+d.Digest.String()] = registryItem{mediaType, data}
	return d
}

func (r *imageRegistry) addImage(repo string, config ocispec.ImageConfig) ocispec.Descriptor {
	layer := r.add(repo, "blobs", ocispec.MediaTypeImageLayer, []byte("system"))
	platform := ocispec.Platform{OS: "linux", Architecture: "amd64"}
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
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{r.addImage(repo, config)},
	})
}

func (r *imageRegistry) fetch(repo string) content.Fetcher {
	return content.FetcherFunc(func(_ context.Context, target ocispec.Descriptor) (io.ReadCloser, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, kind := range []string{"manifests", "blobs"} {
			if item, ok := r.items[repo+"/"+kind+"/"+target.Digest.String()]; ok {
				return io.NopCloser(bytes.NewReader(item.data)), nil
			}
		}
		return nil, io.EOF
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

func buildGrant(server *httptest.Server) protocol.UploadGrant {
	return protocol.UploadGrant{Grant: "grant-secret", Registry: strings.TrimPrefix(server.URL, "https://"), Repositories: map[string]string{"alpha": "holon/upload/alpha"}}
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
	mu                    sync.Mutex
	sessions, deleted     int
	running               []protocol.App
	calls                 []buildCall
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
		assertOrigin(t, r, "dev."+h.baseHost)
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
		writeJSON(w, session)
	})
	h.control.Handle([]string{protocol.ToolGetAppContract}, map[string]string{"session": buildSessionName}, func(w http.ResponseWriter, r *http.Request) {
		name := toolArgs(r)["app"]
		f.mu.Lock()
		defer f.mu.Unlock()
		if !slices.ContainsFunc(f.running, func(a protocol.App) bool { return !a.Source && a.Name == name }) {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, json.RawMessage(servedContract))
	})
	h.control.Handle([]string{protocol.ToolGetSession, protocol.ToolDeleteSession}, map[string]string{"session": buildSessionName}, func(w http.ResponseWriter, r *http.Request) {
		if toolName(r) == protocol.ToolGetSession {
			writeJSON(w, session)
			return
		}
		f.mu.Lock()
		f.deleted++
		f.mu.Unlock()
		writeJSON(w, protocol.DeleteSessionResult{Deleted: true})
	})
	h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/build", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.PathValue("id") != buildSessionName {
			t.Errorf("build request for %s: %v", r.PathValue("id"), err)
			return
		}
		call := buildCall{app: r.PathValue("app"), files: overlayEntries(t, body)}
		if err := errors.Join(json.Unmarshal(call.files[runtimecontract.PlanFile], &call.plan), json.Unmarshal(call.files[runtimecontract.BuildFile], &call.build)); err != nil {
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
		writeJSON(w, reply)
	})
	return f
}

func assembledImage(t *testing.T, registry *imageRegistry, image string) (index ocispec.Index, manifest ocispec.Manifest, config ocispec.Image) {
	t.Helper()
	repo, ref, _ := strings.Cut(strings.TrimPrefix(image, "registry.example/"), "@")
	read := func(name string, v any) {
		registry.mu.Lock()
		defer registry.mu.Unlock()
		ok(t, json.Unmarshal(registry.items[repo+name].data, v))
	}
	read("/manifests/"+ref, &index)
	read("/manifests/"+index.Manifests[0].Digest.String(), &manifest)
	read("/blobs/"+manifest.Config.Digest.String(), &config)
	return index, manifest, config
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

func writeDescriptor(t *testing.T, p string, document map[string]any) {
	t.Helper()
	data, _ := json.Marshal(document)
	testfiles.Write(t, filepath.Dir(p), map[string]string{filepath.Base(p): string(data)})
}

func overlayEntries(t *testing.T, overlay []byte) map[string][]byte {
	t.Helper()
	decoder := must(zstd.NewReader(bytes.NewReader(overlay)))(t)
	defer decoder.Close()
	entries := map[string][]byte{}
	for archive := tar.NewReader(decoder); ; {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		ok(t, err)
		data, _ := io.ReadAll(archive)
		entries[header.Name] = append(data, header.Linkname...)
	}
}

func hasClient(files map[string][]byte, slot, token string) bool {
	for name, data := range files {
		if strings.HasPrefix(name, slot+"/") && bytes.Contains(data, []byte(token)) {
			return true
		}
	}
	return false
}
