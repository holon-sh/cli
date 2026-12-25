package installation

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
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
	"oras.land/oras-go/v2/content"

	"github.com/holon-sh/cli/internal/testfiles"
	sharedcli "github.com/holon-sh/cli/pkg/cli"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	manifestFileName = "holon.yaml"
	sourcePackage    = `{"private":true,"engines":{"node":">=22.20.0 <23"}}`
	buildSessionName = "build-session"
	testHost         = "apps.example"
	testOrigin       = "https://" + testHost
	testRegistry     = "registry.example"
	servedContract   = `{"serverInfo":{"name":"example.com/alpha","version":"1","description":"alpha"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"lookup","inputSchema":{"type":"object"}}]}]}}}`
)

// TestMain clears the credentials and selections that GitHub Actions, a Git hook or a developer's shell can set.
func TestMain(m *testing.M) {
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); strings.HasPrefix(name, "HOLON_") || strings.HasPrefix(name, "ACTIONS_") || strings.HasPrefix(name, "GIT_") {
			_ = os.Unsetenv(name)
		}
	}
	m.Run()
}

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

type oneConnListener struct{ conn net.Conn }

func (l *oneConnListener) Accept() (net.Conn, error) {
	c := l.conn
	if c == nil {
		return nil, net.ErrClosed
	}
	l.conn = nil
	return c, nil
}
func (*oneConnListener) Close() error   { return nil }
func (*oneConnListener) Addr() net.Addr { return &net.TCPAddr{} }

func muxClient(h http.Handler) *http.Client {
	dial := func(context.Context, string, string) (net.Conn, error) {
		c1, c2 := net.Pipe()
		go func() {
			_ = (&http.Server{Handler: h, ErrorLog: log.New(io.Discard, "", 0)}).Serve(&oneConnListener{c2})
		}()
		return c1, nil
	}
	return &http.Client{Transport: &http.Transport{DialContext: dial, DialTLSContext: dial, DisableKeepAlives: true}}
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

func (f *controlFixtures) on(handler http.HandlerFunc, tools ...string) {
	f.onMatch(nil, handler, tools...)
}

func (f *controlFixtures) onMatch(match map[string]string, handler http.HandlerFunc, tools ...string) {
	f.entries = append(f.entries, controlFixture{tools, match, handler})
}

var codeByStatus = map[int]string{
	400: "invalid_request", 403: "forbidden", 404: "not_found",
	409: "conflict", 412: "precondition_failed", 428: "precondition_required",
}

func (f *controlFixtures) find(name string, args map[string]any) http.HandlerFunc {
	for _, specific := range []bool{true, false} {
		for _, fx := range slices.Backward(f.entries) {
			if (len(fx.match) > 0) != specific || !slices.Contains(fx.tools, name) {
				continue
			}
			matched := true
			for k, v := range fx.match {
				matched = matched && args[k] == v
			}
			if matched {
				return fx.handler
			}
		}
	}
	return nil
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
		handler := fixtures.find(req.Params.Name, args)
		if handler == nil {
			t.Errorf("unexpected tool %s: %s", req.Params.Name, req.Params.Arguments)
			http.NotFound(w, r)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(req.Params.Arguments))
		rec := httptest.NewRecorder()
		handler(rec, r)
		if rec.Code == 401 || rec.Code == 503 {
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		if rec.Code >= 400 {
			code := codeByStatus[rec.Code]
			if code == "" {
				t.Fatalf("unexpected fixture status %d", rec.Code)
			}
			writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": mcp.CallToolResult{
				IsError: true, StructuredContent: protocol.ErrorResponse{Error: protocol.Error{Code: code, Message: http.StatusText(rec.Code)}},
			}})
			return
		}
		if !json.Valid(rec.Body.Bytes()) {
			t.Errorf("invalid tool fixture output: %s", rec.Body)
			http.Error(w, "fixture", http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": mcp.CallToolResult{StructuredContent: json.RawMessage(rec.Body.Bytes())}})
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

func mountDeviceAuth(t *testing.T, mux *http.ServeMux, issuer string,
	check func(*http.Request), expiresIn, interval int64, tokenHandler http.HandlerFunc,
) {
	t.Helper()
	if check == nil {
		check = func(*http.Request) {}
	}
	base := strings.TrimSuffix(issuer, "/")
	mux.HandleFunc(protocol.APIPathInfo, func(w http.ResponseWriter, r *http.Request) {
		check(r)
		writeJSON(w, protocol.Info{
			Installation: protocol.InstallationReference{Origin: "https://" + r.Host, UID: "test-installation"}, Version: "test",
			OAuth: &protocol.OAuthInfo{Issuer: issuer, AdminAudience: adminAudience(base), CLIClientID: "cli-test"},
		})
	})
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{
			"issuer": issuer, "token_endpoint": base + "/token-exchange",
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
			"verification_uri": issuer + "/activate", "expires_in": expiresIn, "interval": interval,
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

func executeCommand(ctx context.Context, args []string, stdout, stderr io.Writer, config commandConfig) error {
	return executeCommandWithInput(ctx, args, nil, stdout, stderr, config)
}

func executeCommandWithInput(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, config commandConfig) error {
	cmd := sharedcli.NewCommand("dev", nil, config.Auth.AppContracts)
	cmd.AddCommand(newCommands(config)...)
	cmd.SetArgs(args)
	cmd.SetIn(stdin)
	cmd.SetOut(cmp.Or(stdout, io.Discard))
	cmd.SetErr(cmp.Or(stderr, io.Discard))
	return cmd.ExecuteContext(ctx)
}

type fakeWatcher struct {
	mu      sync.Mutex
	watched map[string]bool
	changes chan fsnotify.Event
}

func (w *fakeWatcher) Close() error                                  { close(w.changes); return nil }
func (w *fakeWatcher) events() (<-chan fsnotify.Event, <-chan error) { return w.changes, nil }
func (w *fakeWatcher) Add(dir string) error {
	_, err := os.Stat(dir)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.watched[canonicalDir(dir)] = err == nil
	return err
}

func (w *fakeWatcher) watches(dir string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.watched[dir]
}

type fakeFiles struct {
	mu      sync.Mutex
	watcher *fakeWatcher
}

func (f *fakeFiles) watch() (fileWatcher, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watcher = &fakeWatcher{watched: map[string]bool{}, changes: make(chan fsnotify.Event)}
	return f.watcher, nil
}

// save writes files and deletes removed. As from the operating system, the watcher hears only of changes directly in
// the directories it watches: of files in a new directory, it hears that the directory was created.
func (f *fakeFiles) save(t *testing.T, root string, files map[string]string, removed ...string) {
	t.Helper()
	changes := map[string]fsnotify.Op{}
	for name := range files {
		p := filepath.Join(root, name)
		for _, err := os.Stat(filepath.Dir(p)); err != nil; _, err = os.Stat(filepath.Dir(p)) {
			p = filepath.Dir(p)
		}
		changes[p] = fsnotify.Create | fsnotify.Write
	}
	testfiles.Write(t, root, files)
	for _, name := range removed {
		p := filepath.Join(root, name)
		changes[p] = fsnotify.Remove
		ok(t, os.Remove(p))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for p, op := range changes {
		if f.watcher.watches(filepath.Dir(p)) {
			f.watcher.changes <- fsnotify.Event{Name: p, Op: op}
		}
	}
}

type runHarness struct {
	mux       *http.ServeMux
	control   *controlFixtures
	registry  *imageRegistry
	baseHost  string
	grantHost string
	onAuth    func(*http.Request)
	onToken   http.HandlerFunc
	files     fakeFiles
	run       commandConfig
}

func (h *runHarness) origin() string { return "https://" + h.baseHost }

func newRunHarness(t *testing.T) *runHarness {
	t.Helper()
	h := &runHarness{mux: http.NewServeMux(), registry: &imageRegistry{items: map[string]registryItem{}}, baseHost: testHost}
	h.control = newControlFixtures(t, h.mux)
	h.control.on(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"identity": map[string]any{"issuer": "https://identity.example", "subject": "user-1"}})
	}, protocol.ToolGetIdentity)
	h.control.on(func(w http.ResponseWriter, r *http.Request) {
		if h.grantHost != "" {
			assertOrigin(t, r, h.grantHost)
		}
		var input protocol.UploadRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Apps) == 0 {
			t.Errorf("upload grant request = %#v, %v", input, err)
		}
		repos := map[string]string{}
		for _, app := range input.Apps {
			repos[app] = "holon/upload/" + app
		}
		writeJSON(w, protocol.UploadGrant{
			Grant: "grant-secret", Registry: testRegistry, Repositories: repos,
			ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339),
		})
	}, protocol.ToolUploadGrant)
	mountDeviceAuth(t, h.mux, h.origin()+"/", func(r *http.Request) {
		assertOrigin(t, r, h.baseHost)
		if h.onAuth != nil {
			h.onAuth(r)
		}
	}, 3600, 1, func(w http.ResponseWriter, r *http.Request) {
		if h.onToken != nil {
			h.onToken(w, r)
			return
		}
		writeJSON(w, map[string]any{"token_type": "Bearer", "access_token": "access-token", "refresh_token": "refresh-token", "expires_in": 3600})
	})
	return h
}

func (h *runHarness) start(t *testing.T)       { t.Helper(); h.init(t, false) }
func (h *runHarness) startSynced(t *testing.T) { t.Helper(); h.init(t, true) }

func (h *runHarness) init(t *testing.T, synced bool) {
	t.Helper()
	auth := ClientConfig{
		Env: []string{"DOCKER_HOST=unix:///tmp/holon-test.sock"}, ConfigDir: t.TempDir(), HTTPClient: muxClient(h.mux),
	}
	login := func(t *testing.T) {
		ok(t, executeCommand(t.Context(), []string{"login", h.origin()}, nil, nil, commandConfig{Auth: auth}))
		time.Sleep(defaultHTTPTimeout)
	}
	if synced {
		login(t)
	} else {
		synctest.Test(t, login)
	}
	h.run = commandConfig{RegistryHTTPClient: muxClient(h.registry), Auth: auth, watch: h.files.watch}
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
	mu        sync.Mutex
	items     map[string]registryItem
	uploads   int
	onRequest func(http.ResponseWriter, *http.Request) bool
}

func (r *imageRegistry) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	if r.onRequest != nil && r.onRequest(w, request) {
		return
	}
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
		r.mu.Unlock()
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
				r.mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		item := registryItem{mediaType: request.Header.Get("Content-Type"), data: body}
		r.items[p], r.items[repo+"/manifests/"+digest.FromBytes(body).String()] = item, item
		r.mu.Unlock()
		w.Header().Set("Docker-Content-Digest", digest.FromBytes(body).String())
		w.WriteHeader(http.StatusCreated)
		return
	}
	item, found := r.items[p]
	r.mu.Unlock()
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

func (r *imageRegistry) addManifest(repo, artifactType string, cfg ocispec.Descriptor, layers []ocispec.Descriptor, ann map[string]string) ocispec.Descriptor {
	return r.add(repo, "manifests", ocispec.MediaTypeImageManifest, ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		ArtifactType: artifactType, Config: cfg, Layers: layers, Annotations: ann,
	})
}

func (r *imageRegistry) addImage(repo string, config ocispec.ImageConfig) ocispec.Descriptor {
	layer := r.add(repo, "blobs", ocispec.MediaTypeImageLayer, []byte("system"))
	platform := ocispec.Platform{OS: "linux", Architecture: "amd64"}
	cfg := r.add(repo, "blobs", ocispec.MediaTypeImageConfig, ocispec.Image{
		Platform: platform, Config: config, RootFS: ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{layer.Digest}},
		History: []ocispec.History{{CreatedBy: "original image"}},
	})
	img := r.addManifest(repo, "", cfg, []ocispec.Descriptor{layer}, nil)
	img.Platform = &platform
	return img
}

func (r *imageRegistry) addIndex(repo string, config ocispec.ImageConfig) ocispec.Descriptor {
	return r.add(repo, "manifests", ocispec.MediaTypeImageIndex, ociimage.IndexBytes("", []ocispec.Descriptor{r.addImage(repo, config)}, nil))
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
	return r.addManifest(repo, "", r.add(repo, "blobs", ocispec.MediaTypeImageConfig, image), layers,
		map[string]string{ocispec.AnnotationBaseImageDigest: base.String()}).Digest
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
	contractByApp         map[string]*runtimecontract.Ran
	duringFreeze          func()
	mu                    sync.Mutex
	sessions, deleted     int
	running               []protocol.App
	started               map[string]bool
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
	h.control.on(func(w http.ResponseWriter, r *http.Request) {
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
	}, protocol.ToolCreateSession)
	h.control.onMatch(map[string]string{"session": buildSessionName}, func(w http.ResponseWriter, r *http.Request) {
		name := toolArgs(r)["app"]
		f.mu.Lock()
		defer f.mu.Unlock()
		if !slices.ContainsFunc(f.running, func(a protocol.App) bool { return a.Name == name && (!a.Source || f.started[a.Name]) }) {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, json.RawMessage(servedContract))
	}, protocol.ToolGetAppContract)
	h.control.onMatch(map[string]string{"session": buildSessionName}, func(w http.ResponseWriter, r *http.Request) {
		if toolName(r) == protocol.ToolGetSession {
			writeJSON(w, session)
			return
		}
		f.mu.Lock()
		f.deleted++
		f.mu.Unlock()
		writeJSON(w, protocol.DeleteSessionResult{Deleted: true})
	}, protocol.ToolGetSession, protocol.ToolDeleteSession)
	h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.PathValue("id") != buildSessionName {
			t.Errorf("source request for %s: %v", r.PathValue("id"), err)
			return
		}
		call := buildCall{app: r.PathValue("app"), files: overlayEntries(t, body)}
		if err := json.Unmarshal(call.files[runtimecontract.PlanFile], &call.plan); err != nil {
			t.Error(err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls, f.started = append(f.calls, call), map[string]bool{call.app: true}
		writeJSON(w, protocol.ReloadAppResult{})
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
		reply := runtimecontract.BuildReply{Ran: cmp.Or(f.contractByApp[call.app], f.contractRan, &runtimecontract.Ran{Stdout: servedContract})}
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

// serveProduction holds the production session deployments write, which starts with the given apps.
func serveProduction(t *testing.T, h *runHarness, deployed ...protocol.App) *[]protocol.App {
	t.Helper()
	h.grantHost = "admin." + h.baseHost
	h.control.onMatch(map[string]string{"session": protocol.ProductionName}, func(w http.ResponseWriter, r *http.Request) {
		if toolName(r) == protocol.ToolUpdateSession {
			var input protocol.UpdateSessionRequest
			ok(t, json.NewDecoder(r.Body).Decode(&input))
			deployed = input.Desired.Apps
		} else if len(deployed) == 0 {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, protocol.SessionResponse{
			Name: protocol.ProductionName, UID: "production-uid", Apps: deployed, Generation: 1, Revision: "1",
			Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}},
		})
	}, protocol.ToolGetSession, protocol.ToolUpdateSession)
	return &deployed
}

func assembledImage(t *testing.T, registry *imageRegistry, image string) (index ocispec.Index, manifest ocispec.Manifest, config ocispec.Image) {
	t.Helper()
	repo, ref, _ := strings.Cut(strings.TrimPrefix(image, testRegistry+"/"), "@")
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

// serverJSON is the descriptor of an app whose sh.holon extension holds the given fields.
func serverJSON(name, holon string) string {
	return `{"name":"io.github.acme/` + name + `","version":"1.0.0","description":"App","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{` + holon + `}}}}`
}

func pythonApp(dir, name, holon string) map[string]string {
	return map[string]string{
		filepath.Join(dir, "server.json"): serverJSON(name, holon), filepath.Join(dir, "server.py"): "from mcp.server import MCPServer\n", filepath.Join(dir, "tools.py"): "first",
		filepath.Join(dir, "pyproject.toml"): strings.ReplaceAll(alphaProject, "alpha", name), filepath.Join(dir, "uv.lock"): strings.ReplaceAll(alphaLock, "alpha", name),
	}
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
