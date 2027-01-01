package installation

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	bridgeproxy "github.com/holon-sh/mcp-bridge/proxy"
	"github.com/klauspost/compress/zstd"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/appartifact"
	sharedcli "github.com/holon-sh/cli/pkg/cli"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/recipe"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	manifestFileName   = "holon.yaml"
	sourcePackage      = `{"private":true,"engines":{"node":">=22.20.0 <23"}}`
	inspectSessionName = "inspect-session"
	testHost           = "apps.example"
	testOrigin         = "https://" + testHost
	testConsole        = "console." + testHost
	testRegistry       = "registry.example"
	servedContract     = `{"serverInfo":{"name":"example.com/alpha","version":"1","description":"alpha"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"lookup","inputSchema":{"type":"object"}},{"name":"bind","inputSchema":{"type":"object"},"outputSchema":{"type":"object","properties":{"env":{"type":"object","properties":{"STORE_URL":{"type":"string"}}}}}},{"name":"unbind","inputSchema":{"type":"object"}}]}]}}}`
)

// TestMain clears the credentials and selections that GitHub Actions, a Git hook or a developer's shell can set.
func TestMain(m *testing.M) {
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); strings.HasPrefix(name, "HOLON_") || strings.HasPrefix(name, "ACTIONS_") || strings.HasPrefix(name, "GIT_") {
			_ = os.Unsetenv(name)
		}
	}
	docker, err := os.MkdirTemp("", "docker-config-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(docker)
	_ = os.Setenv("DOCKER_CONFIG", docker)
	m.Run()
}

var ok = testfiles.OK

func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T { t.Helper(); ok(t, err); return v }
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
	_ = json.NewEncoder(w).Encode(value)
}

func httpClient(rt func(*http.Request) (*http.Response, error)) *http.Client {
	return &http.Client{Transport: clientutil.RoundTripFunc(rt)}
}

func assertOrigin(t *testing.T, r *http.Request, want string) {
	t.Helper()
	if r.Host != want {
		t.Errorf("request host = %q, want %q", r.Host, want)
	}
}

func toolName(r *http.Request) string { return r.Header.Get("Mcp-Name") }

func toolArgs(r *http.Request) map[string]any {
	data, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(data))
	var input map[string]any
	_ = json.Unmarshal(data, &input)
	return input
}

// newestLogs answers get_logs as the server does, with at most the request's limit of records and 64 KiB of bodies.
func newestLogs(t *testing.T, r *http.Request, records []protocol.LogRecord) protocol.SessionLogs {
	t.Helper()
	var request logsRequest
	ok(t, json.NewDecoder(r.Body).Decode(&request))
	since := must(time.Parse(time.RFC3339Nano, request.Since))(t)
	before := must(time.Parse(time.RFC3339Nano, cmp.Or(request.Before, "9999-01-01T00:00:00Z")))(t)
	page := slices.DeleteFunc(slices.Clone(records), func(r protocol.LogRecord) bool {
		at := must(time.Parse(time.RFC3339Nano, r.Time))(t)
		return at.Before(since) || !at.Before(before) || request.TraceID != "" && r.TraceID != request.TraceID || !strings.Contains(r.Body, request.Text)
	})
	page = page[max(0, len(page)-request.Limit):]
	left := 64 << 10
	for i, r := range slices.Backward(page) {
		if left -= len(r.Body); left <= 0 {
			page[i].Body = r.Body[-left:]
			return protocol.SessionLogs{Records: page[i:]}
		}
	}
	return protocol.SessionLogs{Records: page}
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
		assertOrigin(t, r, testConsole)
		body, _ := io.ReadAll(r.Body)
		msg, err := jsonrpc.DecodeMessage(body)
		if err != nil {
			t.Errorf("decode MCP request: %v", err)
			http.Error(w, "bad jsonrpc", http.StatusBadRequest)
			return
		}
		parsed, issue := bridgeproxy.ParseRequest(r.Header, msg, bridgeproxy.CurrentVersion)
		if issue != nil || parsed.Message.Method != bridgeproxy.MethodCallTool {
			t.Errorf("unexpected MCP request: issue=%v msg=%v", issue, msg)
			http.Error(w, "bad mcp", http.StatusBadRequest)
			return
		}
		var args map[string]any
		_ = json.Unmarshal(parsed.Params["arguments"], &args)
		handler := fixtures.find(parsed.Name, args)
		if handler == nil {
			t.Errorf("unexpected tool %s: %s", parsed.Name, parsed.Params["arguments"])
			http.NotFound(w, r)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(parsed.Params["arguments"]))
		rec := httptest.NewRecorder()
		handler(rec, r)
		if r.Context().Err() != nil {
			return
		}
		if rec.Code == 401 || rec.Code == 503 {
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		if rec.Code == http.StatusBadRequest {
			writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": parsed.Message.ID.Raw(), "error": map[string]any{"code": -32602, "message": rec.Body.String()}})
			return
		}
		if rec.Code >= 400 {
			code := strings.ReplaceAll(strings.ToLower(http.StatusText(rec.Code)), " ", "_")
			if statusByCode[code] != rec.Code {
				t.Fatalf("unexpected fixture status %d", rec.Code)
			}
			writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": parsed.Message.ID.Raw(), "result": mcp.CallToolResult{
				IsError: true, StructuredContent: protocol.ErrorResponse{Error: protocol.Error{Code: code, Message: http.StatusText(rec.Code)}},
			}})
			return
		}
		if !json.Valid(rec.Body.Bytes()) {
			t.Errorf("invalid tool fixture output: %s", rec.Body)
			http.Error(w, "fixture", http.StatusInternalServerError)
			return
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": parsed.Message.ID.Raw(), "result": mcp.CallToolResult{StructuredContent: json.RawMessage(rec.Body.Bytes())}}
		if rec.Header().Get(protocol.HeaderContentType) == "text/event-stream" {
			data, _ := json.Marshal(reply)
			w.Header().Set(protocol.HeaderContentType, "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
			return
		}
		writeJSON(w, reply)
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

func mountDeviceAuth(t *testing.T, mux *http.ServeMux, issuer string, check func(*http.Request), tokenHandler http.HandlerFunc) {
	t.Helper()
	base := strings.TrimSuffix(issuer, "/")
	mux.HandleFunc(protocol.APIPathInfo, func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, testHost)
		writeJSON(w, protocol.Info{
			Installation: protocol.InstallationReference{Origin: base, UID: "test-installation"}, Version: "test",
			OAuth: &protocol.OAuthInfo{Issuer: issuer, CLIClientID: "cli-test"},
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
			"verification_uri": issuer + "/activate", "expires_in": 3600, "interval": 1,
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
	for _, p := range slices.Sorted(maps.Keys(changes)) {
		if f.watcher.watches(filepath.Dir(p)) {
			f.watcher.changes <- fsnotify.Event{Name: p, Op: changes[p]}
		}
	}
}

type runHarness struct {
	mux      *http.ServeMux
	control  *controlFixtures
	registry *imageRegistry
	onAuth   func(*http.Request)
	onToken  http.HandlerFunc
	files    fakeFiles
	run      commandConfig
	read     func(context.Context, buildCall) (*typegen.Served, error)
	build    func(http.ResponseWriter, buildCall)
	mu       sync.Mutex
	reads    []runtimecontract.BuildSpec
}

func newRunHarness(t *testing.T) *runHarness {
	t.Helper()
	h := &runHarness{mux: http.NewServeMux(), registry: &imageRegistry{items: map[string]registryItem{}}, read: entryAnswer}
	h.control = newControlFixtures(t, h.mux)
	h.control.on(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"identity": map[string]any{"issuer": "https://identity.example", "subject": "user-1"}})
	}, protocol.ToolGetIdentity)
	h.control.on(func(w http.ResponseWriter, r *http.Request) {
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
	mountDeviceAuth(t, h.mux, testOrigin+"/", func(r *http.Request) {
		assertOrigin(t, r, testHost)
		if h.onAuth != nil {
			h.onAuth(r)
		}
	}, func(w http.ResponseWriter, r *http.Request) {
		if h.onToken != nil {
			h.onToken(w, r)
			return
		}
		writeJSON(w, map[string]any{"token_type": "Bearer", "access_token": cmp.Or(r.FormValue("resource"), "access-token"), "refresh_token": "refresh-token", "expires_in": 3600})
	})
	h.mux.HandleFunc("POST "+runtimecontract.BuildsPath, func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, testConsole)
		if kind := r.Header.Get(protocol.HeaderContentType); kind != protocol.MIMEApplicationJSON {
			t.Errorf("build request has %q body", kind)
		}
		var spec runtimecontract.BuildSpec
		if data, err := io.ReadAll(r.Body); cmp.Or(err, protocol.DecodeJSONStrict(data, &spec)) != nil {
			t.Errorf("build request: %v", cmp.Or(err, protocol.DecodeJSONStrict(data, &spec)))
		}
		call := buildCall{spec: spec, files: h.registry.overlay(t, spec.App, spec.SourceDigest)}
		if _, hasPlan := call.files[runtimecontract.SourcePlanPath]; hasPlan {
			t.Errorf("the archive for %s should not carry %s", spec.App, runtimecontract.SourcePlanPath)
		}
		if spec.Read == nil {
			h.build(w, call)
			return
		}
		h.mu.Lock()
		h.reads = append(h.reads, spec)
		read := h.read
		h.mu.Unlock()
		var reply runtimecontract.BuildResult
		if served, err := read(r.Context(), call); err != nil {
			reply.ExitCode, reply.Error = 1, err.Error()
		} else {
			reply.Served = must(json.Marshal(served))(t)
		}
		writeJSON(w, reply)
	})
	return h
}

// start logs in to the installation. It runs, like every test of a command, in a synctest bubble.
func (h *runHarness) start(t *testing.T) {
	t.Helper()
	auth := ClientConfig{ConfigDir: t.TempDir(), HTTPClient: httptest.NewTestServer(t, h.mux).Client()}
	ok(t, executeCommand(t.Context(), []string{"login", testOrigin}, nil, nil, commandConfig{Auth: auth}))
	time.Sleep(defaultHTTPTimeout)
	h.run = commandConfig{RegistryHTTPClient: httptest.NewTestServer(t, h.registry).Client(), Auth: auth, watch: h.files.watch}
}

type registryItem struct {
	mediaType string
	data      []byte
}

type imageRegistry struct {
	mu        sync.Mutex
	items     map[string]registryItem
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
		loc, status, blobs := repo+"/blobs/uploads/"+rand.Text(), http.StatusAccepted, repo+"/blobs/"
		if item, held := r.items[q.Get("from")+"/blobs/"+q.Get("mount")]; held {
			loc, status = blobs+q.Get("mount"), http.StatusCreated
			r.items[loc] = item
		} else if request.Method == http.MethodPut {
			loc, status = blobs+q.Get("digest"), http.StatusCreated
			r.items[loc] = registryItem{data: body}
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
		SchemaVersion: 2, MediaType: ocispec.MediaTypeImageManifest,
		ArtifactType: artifactType, Config: cfg, Layers: layers, Annotations: ann,
	})
}

func (r *imageRegistry) addImageForArch(repo, arch string, config ocispec.ImageConfig, createdBy string) ocispec.Descriptor {
	layer := r.add(repo, "blobs", ocispec.MediaTypeImageLayer, []byte("system"))
	platform := ocispec.Platform{OS: "linux", Architecture: arch}
	cfg := r.add(repo, "blobs", ocispec.MediaTypeImageConfig, ocispec.Image{
		Platform: platform, Config: config, RootFS: ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{layer.Digest}},
		History: []ocispec.History{{CreatedBy: createdBy}},
	})
	img := r.addManifest(repo, "", cfg, []ocispec.Descriptor{layer}, nil)
	img.Platform = &platform
	return img
}

func (r *imageRegistry) addImage(repo string, config ocispec.ImageConfig, createdBy string) ocispec.Descriptor {
	return r.addImageForArch(repo, "amd64", config, createdBy)
}

func (r *imageRegistry) addMultiArchImage(repo string, config ocispec.ImageConfig, createdBy string, archs []string) (ocispec.Descriptor, []ocispec.Descriptor) {
	manifests := make([]ocispec.Descriptor, 0, len(archs))
	for _, arch := range archs {
		manifests = append(manifests, r.addImageForArch(repo, arch, config, createdBy))
	}
	idx := r.add(repo, "manifests", ocispec.MediaTypeImageIndex, ociimage.IndexBytes("", manifests, nil))
	return idx, manifests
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

// blob returns the overlay that a request names in app's repository.
func (r *imageRegistry) blob(t *testing.T, app, source string) []byte {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	overlay, held := r.items["holon/upload/"+app+"/blobs/"+source]
	if !held {
		t.Errorf("a request names %s, which %s's repository does not hold", source, app)
	}
	return overlay.data
}

// overlay reads the files of the overlay that a request names in app's repository.
func (r *imageRegistry) overlay(t *testing.T, app, source string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	for _, entry := range readOverlay(t, r.blob(t, app, source)) {
		files[entry.Name] = entry.held
	}
	return files
}

// release returns the one release record in app's repository.
func (r *imageRegistry) release(t *testing.T, app string) ocispec.Descriptor {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	var releases []ocispec.Descriptor
	for name, item := range r.items {
		if strings.HasPrefix(name, "holon/upload/"+app+"/manifests/"+appartifact.ReleasePrefix) {
			releases = append(releases, content.NewDescriptorFromBytes(item.mediaType, item.data))
		}
	}
	if len(releases) != 1 {
		t.Fatalf("%s has %d releases", app, len(releases))
	}
	return releases[0]
}

type buildCall struct {
	spec      runtimecontract.BuildSpec
	files     map[string][]byte
	image     ocispec.Descriptor
	manifests []ocispec.Descriptor
}

type buildFixture struct {
	failure     string
	result      *runtimecontract.BuildResult
	resultByApp map[string]*runtimecontract.BuildResult
	duringBuild func()
	mu          sync.Mutex
	sessions    int
	deleted     int
	running     []protocol.App
	calls       []buildCall
}

func contractDocJSON(t *testing.T, app, servedJSON string) json.RawMessage {
	t.Helper()
	var served typegen.Served
	ok(t, json.Unmarshal([]byte(servedJSON), &served))
	return must(served.Document(app))(t).Data
}

func serveBuilds(t *testing.T, h *runHarness) *buildFixture {
	t.Helper()
	f := &buildFixture{}
	session := protocol.SessionResponse{
		Name: inspectSessionName, UID: "inspect-uid", Revision: "1", Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True"}},
	}
	h.control.on(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.AppsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		for _, app := range req.Apps {
			if app.Source {
				t.Errorf("source app %s must never be started in a build session: %+v", app.Name, app)
			}
		}
		f.mu.Lock()
		f.sessions++
		f.running = req.Apps
		f.mu.Unlock()
		writeJSON(w, session)
	}, protocol.ToolCreateSession)
	h.control.onMatch(map[string]string{"session": inspectSessionName}, func(w http.ResponseWriter, r *http.Request) {
		name := toolArgs(r)["app"]
		f.mu.Lock()
		defer f.mu.Unlock()
		if !slices.ContainsFunc(f.running, func(a protocol.App) bool { return a.Name == name }) {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, json.RawMessage(servedContract))
	}, protocol.ToolGetAppContract)
	h.control.onMatch(map[string]string{"session": inspectSessionName}, func(w http.ResponseWriter, r *http.Request) {
		if toolName(r) == protocol.ToolGetSession {
			writeJSON(w, session)
			return
		}
		f.mu.Lock()
		f.deleted++
		f.mu.Unlock()
		writeJSON(w, protocol.DeleteSessionResult{Deleted: true})
	}, protocol.ToolGetSession, protocol.ToolDeleteSession)
	h.build = func(w http.ResponseWriter, call buildCall) {
		spec := call.spec
		f.mu.Lock()
		f.calls = append(f.calls, call)
		f.mu.Unlock()
		if f.duringBuild != nil {
			f.duringBuild()
		}
		if f.failure != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, f.failure)
			return
		}
		reply := runtimecontract.BuildResult{}
		custom := cmp.Or(f.resultByApp[spec.App], f.result)
		if custom != nil {
			reply = *custom
		}
		if reply.ExitCode == 0 && reply.Error == "" {
			archs := spec.Architectures
			if len(archs) == 0 {
				archs = []string{"amd64", "arm64"}
			}
			if custom == nil {
				reply.Contract = contractDocJSON(t, spec.App, servedContract)
			}
			repo := "holon/upload/" + spec.App
			_, manifests := h.registry.addMultiArchImage(repo, ocispec.ImageConfig{Labels: spec.Labels}, appartifact.FrozenBy, archs)
			entries, ann := slices.Clone(manifests), map[string]string(nil)
			if len(reply.Contract) > 0 {
				docLayer := h.registry.add(repo, "blobs", ociimage.ContractMediaType, []byte(reply.Contract))
				contractManifest := h.registry.addManifest(repo, ociimage.ContractMediaType, h.registry.add(repo, "blobs", ocispec.MediaTypeEmptyJSON, []byte("{}")), []ocispec.Descriptor{docLayer}, nil)
				contractManifest.ArtifactType = ociimage.ContractMediaType
				contractManifest.Platform = &ocispec.Platform{OS: "unknown", Architecture: "unknown"}
				entries, ann = append(entries, contractManifest), map[string]string{ociimage.DigestAnnotation: docLayer.Digest.String()}
			}
			idx := h.registry.add(repo, "manifests", ocispec.MediaTypeImageIndex, ociimage.IndexBytes("", entries, ann))
			f.mu.Lock()
			f.calls[len(f.calls)-1].image, f.calls[len(f.calls)-1].manifests = idx, manifests
			f.mu.Unlock()
			reply.Image = idx.Digest.String()
		}
		writeJSON(w, reply)
	}
	return f
}

// serveProduction holds the production session deployments write, which starts with the given apps.
func serveProduction(t *testing.T, h *runHarness, deployed ...protocol.App) *[]protocol.App {
	t.Helper()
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

// deployedIndex reads the index that image, an app's image in the registry, names.
func deployedIndex(t *testing.T, registry *imageRegistry, image string) (index ocispec.Index) {
	t.Helper()
	registry.mu.Lock()
	defer registry.mu.Unlock()
	ok(t, json.Unmarshal(registry.items[strings.Replace(strings.TrimPrefix(image, testRegistry+"/"), "@", "/manifests/", 1)].data, &index))
	return index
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

// serverJSON is the server.json of an app that has the setting TOKEN, and the members holon of its sh.holon object.
func serverJSON(name, holon string) string {
	return `{"name":"io.github.acme/` + name + `","version":"1.0.0","description":"App","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{` + holon + `}}},"packages":[
		{"registryType":"oci","transport":{"type":"streamable-http","url":"http://localhost:3000/mcp"},"environmentVariables":[{"name":"TOKEN","isSecret":true}]}]}`
}

// plain is a comment's text for which entryAnswer has a source app answer as one does that declares nothing itself.
const plain = `{"serverInfo":{"name":"server"}}`

// answering is a comment's text for which entryAnswer has a source app answer that it is name, with the members holon of its
// extension.
func answering(name, holon string) string {
	return `{"serverInfo":{"name":"io.github.acme/` + name + `","version":"1.0.0","description":"App"},"capabilities":{"extensions":{"sh.holon/app":{` + holon + `}}}}`
}

var answer = regexp.MustCompile(`(?m)^(?:#|//) (\{.*\})$`)

// entryAnswer answers for a source app what a comment in its entry says, or else that it has the app's name.
func entryAnswer(_ context.Context, call buildCall) (*typegen.Served, error) {
	entries := slices.DeleteFunc(append([]string{call.spec.Entry}, recipe.Entries...), func(name string) bool { return call.files[name] == nil })
	said, served := []byte(answering(call.spec.App, "")), &typegen.Served{}
	if comment := answer.FindSubmatch(call.files[entries[0]]); comment != nil {
		said = comment[1]
	}
	return served, json.Unmarshal(said, served)
}

func pythonApp(dir, name, holon string) map[string]string {
	return map[string]string{
		filepath.Join(dir, "server.py"): "from mcp.server import MCPServer\n# " + answering(name, holon) + "\n", filepath.Join(dir, "tools.py"): "first",
		filepath.Join(dir, "pyproject.toml"): strings.ReplaceAll(alphaProject, "alpha", name) + "dependencies = [\"mcp\"]\n", filepath.Join(dir, "uv.lock"): strings.ReplaceAll(alphaLock, "alpha", name),
	}
}

func callerApp(name, requires string) map[string]string {
	files := pythonApp(name, name, `"requires":{"`+requires+`":{}}`)
	project := filepath.Join(name, "pyproject.toml")
	files[project] = strings.Replace(files[project], "mcp", "holon-sh", 1)
	return files
}

type overlayEntry struct {
	*tar.Header
	held []byte // a file's bytes, or a link's target
}

func (e overlayEntry) String() string {
	switch e.Typeflag {
	case tar.TypeDir:
		return "folder"
	case tar.TypeSymlink:
		return "link to " + string(e.held)
	}
	return fmt.Sprintf("file %o %s", e.Mode, digest.FromBytes(e.held))
}

func readOverlay(t *testing.T, overlay []byte) (entries []overlayEntry) {
	t.Helper()
	decoder := must(zstd.NewReader(bytes.NewReader(overlay)))(t)
	defer decoder.Close()
	for archive := tar.NewReader(decoder); ; {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		ok(t, err)
		data := must(io.ReadAll(archive))(t)
		entries = append(entries, overlayEntry{header, append(data, header.Linkname...)})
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
