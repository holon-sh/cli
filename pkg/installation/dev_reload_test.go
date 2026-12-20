package installation

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	alphaProject   = "[project]\nname = \"alpha\"\nversion = \"1\"\n"
	alphaManifest  = "apps:\n- name: alpha\n  path: ./alpha\n"
	betaApp        = "- name: beta\n  path: ./beta\n"
	alphaLock      = "version = 1\n\n[[package]]\nname = \"alpha\"\nversion = \"1\"\nsource = { virtual = \".\" }\n"
	requiresAlpha  = `{"name":"example.com/gamma","version":"1","description":"gamma","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"alpha":{}}}}}}`
	gammaManifest  = alphaManifest + "- name: gamma\n  path: ./gamma\n"
	installed      = "added 1 package\n"
	installFailure = `{"error":{"code":"invalid_request","message":"npm install: exit status 1"},"output":"npm error 404\n\n1\n2\n3\n4\n5\n6\n7\n8\n9\nnot found\n"}`
	failureTail    = "  1\n  2\n  3\n  4\n  5\n  6\n  7\n  8\n  9\n  not found\n"
	sessionUID     = "5b0c2f1e-7d4a-4c8e-9a61-2f3b8e0d4c71"
)

var betaFiles = map[string]string{
	"beta/server.py": "app = None", "beta/tools.py": "first",
	"beta/pyproject.toml": strings.ReplaceAll(alphaProject, "alpha", "beta"), "beta/uv.lock": strings.ReplaceAll(alphaLock, "alpha", "beta"),
}

type reloadFixture struct {
	t                                             *testing.T
	root                                          string
	harness                                       *runHarness
	clock                                         *testingclock.FakeClock
	stdout, stderr                                *observedOutput
	await                                         func(func() bool)
	start                                         func(...string)
	stop                                          func() error
	mu                                            sync.Mutex
	ready, ambiguous, failNext, failSave, unsaved bool
	outage                                        sets.Set[string]
	updates, creates, revision                    int
	served                                        []protocol.App
	changed                                       chan struct{}
	reads                                         []string
	reloads                                       []sentSource
	running                                       map[string][]byte
}

type sentSource struct {
	Session, App, Digest string
	body                 []byte
}

func (f *reloadFixture) update(change func()) { f.mu.Lock(); defer f.mu.Unlock(); change(); f.moved() }
func (f *reloadFixture) moved()               { f.revision++; close(f.changed); f.changed = make(chan struct{}) }
func (f *reloadFixture) reloadRequests() []sentSource {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reloads)
}

func startReloadFixture(t *testing.T, ready bool, files ...map[string]string) *reloadFixture {
	t.Helper()
	f := &reloadFixture{t: t, root: t.TempDir(), ready: ready, changed: make(chan struct{})}
	testfiles.Write(t, f.root, map[string]string{
		manifestFileName: alphaManifest, "alpha/server.py": "app = None", "alpha/tools.py": "first",
		"alpha/pyproject.toml": alphaProject, "alpha/uv.lock": alphaLock,
	})
	for _, more := range files {
		testfiles.Write(t, f.root, more)
	}
	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		unsaved := f.unsaved
		f.mu.Unlock()
		if unsaved && strings.HasSuffix(r.URL.Path, "/manifests/"+sessionUID) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			return
		}
		f.harness.registry.ServeHTTP(w, r)
	}))
	t.Cleanup(registry.Close)
	h := newRunHarness(t)
	f.harness = h
	h.control.Handle([]string{protocol.ToolGetAppContract}, nil, func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, "dev."+h.baseHost)
		app := toolArgs(r)["app"].(string)
		f.mu.Lock()
		running, runningOK := f.running[app]
		inherited := slices.ContainsFunc(f.served, func(s protocol.App) bool { return s.Name == app && s.Inherited })
		f.mu.Unlock()
		if inherited {
			writeJSON(w, json.RawMessage(servedContract))
			return
		}
		if !runningOK {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		tools := string(overlayEntries(t, running)["tools.py"])
		writeJSON(w, json.RawMessage(strings.NewReplacer(`"lookup"`, `"lookup_`+tools+`"`, `"description":"alpha"`, `"description":"`+tools+`"`).Replace(servedContract)))
	})
	h.control.Handle([]string{protocol.ToolUploadGrant}, nil, func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, "dev."+h.baseHost)
		grant := buildGrant(registry)
		grant.Repositories["beta"], grant.Repositories["gamma"] = "holon/upload/beta", "holon/upload/gamma"
		writeJSON(w, grant)
	})
	session := func() map[string]any {
		resp := apiSession("alpha")
		resp["uid"], resp["apps"], resp["revision"] = sessionUID, f.served, strconv.Itoa(f.revision)
		if !f.ready {
			resp["conditions"] = []protocol.Condition{{Type: protocol.ConditionReady, Status: "False", Reason: "Provisioning"}}
		}
		return resp
	}
	h.control.Handle([]string{protocol.ToolCreateSession, protocol.ToolGetSession, protocol.ToolRenewSession, protocol.ToolUpdateSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, "dev."+h.baseHost)
		f.mu.Lock()
		defer f.mu.Unlock()
		var input struct {
			Apps    []protocol.App `json:"apps"`
			Desired struct {
				Apps []protocol.App `json:"apps"`
			} `json:"desired"`
			Remove   []string `json:"remove"`
			Revision string   `json:"revision"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		switch tool := toolName(r); {
		case f.outage != nil:
			f.outage.Insert(tool)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case tool == protocol.ToolCreateSession:
			f.creates++
			f.served = append(input.Apps, protocol.App{Name: "linear", Inherited: true, Remote: &protocol.Remote{URL: "https://linear.example/mcp"}})
			f.running = map[string][]byte{}
			if f.ambiguous {
				panic(http.ErrAbortHandler)
			}
		case tool == protocol.ToolUpdateSession:
			if f.failSave {
				f.failSave = false
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			f.served = append(input.Desired.Apps, slices.DeleteFunc(f.served, func(a protocol.App) bool {
				return slices.Contains(input.Remove, a.Name) || slices.ContainsFunc(input.Desired.Apps, func(d protocol.App) bool { return d.Name == a.Name })
			})...)
			f.updates++
			f.moved()
		case tool == protocol.ToolGetSession:
			f.reads = append(f.reads, input.Revision)
			for input.Revision == strconv.Itoa(f.revision) && r.Context().Err() == nil {
				changed := f.changed
				f.mu.Unlock()
				select {
				case <-changed:
				case <-r.Context().Done():
				}
				f.mu.Lock()
			}
		}
		writeJSON(w, session())
	})
	h.mux.HandleFunc("GET /sessions/gentle-otter-482/logs", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "2026-11-09T10:00:00.1Z  alpha starting up\n")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, "dev."+h.baseHost)
		if kind := r.Header.Get(protocol.HeaderContentType); kind != runtimecontract.OverlayMediaType {
			t.Errorf("source request: %q", kind)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reloads = append(f.reloads, sentSource{r.PathValue("id"), r.PathValue("app"), digest.FromBytes(body).String(), body})
		if f.failNext {
			f.failNext = false
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, installFailure)
			return
		}
		f.running[r.PathValue("app")] = body
		writeJSON(w, protocol.ReloadAppResult{Output: installed})
	})
	h.start(t)
	fc := testingclock.NewFakeClock(time.Now())
	h.run.Clock, f.clock = fc, fc
	f.await = func(check func() bool) { t.Helper(); stepUntil(t, fc, time.Second, check) }
	f.start = func(args ...string) {
		t.Helper()
		var stop func() error
		f.stdout, f.stderr, stop = startDev(t, h.run, append([]string{"--file", filepath.Join(f.root, manifestFileName)}, args...)...)
		stopOnce := sync.OnceValue(stop)
		f.stop = stopOnce
		t.Cleanup(func() { _ = stopOnce() })
	}
	f.start()
	if ready {
		f.watching()
	}
	return f
}

func (f *reloadFixture) watching() {
	f.await(func() bool { return strings.Contains(f.stderr.String(), watching) })
}

func (f *reloadFixture) save(files map[string]string, line string) {
	f.t.Helper()
	var reads int
	f.await(func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		reads = len(f.reads)
		return reads > 0 && f.reads[reads-1] == strconv.Itoa(f.revision)
	})
	from := len(f.stderr.String())
	f.harness.files.save(f.t, f.root, files)
	f.await(func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.reads) > reads && strings.Contains(f.stderr.String()[from:], line)
	})
}

func (f *reloadFixture) apps() (names []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.served {
		names = append(names, a.Name)
	}
	slices.Sort(names)
	return names
}

func (f *reloadFixture) created() int { f.mu.Lock(); defer f.mu.Unlock(); return f.creates }
func (f *reloadFixture) uploads() int {
	f.harness.registry.mu.Lock()
	defer f.harness.registry.mu.Unlock()
	return f.harness.registry.uploads
}
func (f *reloadFixture) item(name string) []byte {
	f.harness.registry.mu.Lock()
	defer f.harness.registry.mu.Unlock()
	return f.harness.registry.items["holon/upload/alpha/"+name].data
}

func TestDevSaves(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		files                          map[string]string
		rule, want                     *protocol.AppAccess
		inherited, failReload, unsaved bool
		saves                          []map[string]string
		lines                          []string
		reloads                        int
	}{
		{name: "files an editor writes while saving do nothing", saves: []map[string]string{{"alpha/.tools.py.swp": "swap", "alpha/tools.py~": "first", manifestFileName: alphaManifest + "# comment\n"}}, lines: []string{""}},
		{name: "a failed reload is reported, and the source before it is sent again", failReload: true, saves: []map[string]string{{"alpha/tools.py": "second"}, {"alpha/tools.py": "first"}}, lines: []string{"alpha failed", "alpha ready"}, reloads: 2},
		{name: "a source not saved within a minute is reported, and one a newer save replaced is not", unsaved: true, saves: []map[string]string{{"alpha/tools.py": "second"}, {"alpha/tools.py": "third"}}, lines: []string{"alpha ready in", "alpha serves this save, but a restart loses it: no answer within a minute"}, reloads: 2},
		{name: "a holon.yaml change keeps the session's rule, whose tool rule for a tool the app stops listing is reported", rule: &protocol.AppAccess{Server: &protocol.AccessRule{}, Tools: map[string]protocol.AccessRule{"lookup_first": {}}}, want: &protocol.AppAccess{Server: &protocol.AccessRule{}, Tools: map[string]protocol.AccessRule{"lookup_first": {}}}, saves: []map[string]string{{manifestFileName: alphaManifest + "# comment\n"}, {"alpha/tools.py": "second"}}, lines: []string{"alpha ready", "alpha: access.tools[lookup_first]"}, reloads: 1},
		{name: "a holon.yaml change sends an app the session only inherits with the sign-in default, not production's rule", rule: &protocol.AppAccess{Server: &protocol.AccessRule{}}, inherited: true, want: &protocol.AppAccess{Server: &protocol.AccessRule{OAuth: &protocol.OAuthRequirement{}}}, saves: []map[string]string{{manifestFileName: alphaManifest + "  mount: /notes\n"}}, lines: []string{"alpha ready"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startReloadFixture(t, true, tc.files)
			started := len(f.reloadRequests())
			var updates int
			f.update(func() {
				f.failNext, f.unsaved, updates = tc.failReload, tc.unsaved, f.updates
				if tc.rule != nil {
					f.served[0].Access, f.served[0].Inherited = tc.rule, tc.inherited
				}
			})
			for i, files := range tc.saves {
				f.save(files, tc.lines[i])
			}
			if reloads := len(f.reloadRequests()) - started; reloads != tc.reloads {
				t.Fatalf("reloads = %d, want %d", reloads, tc.reloads)
			}
			if strings.Contains(f.stderr.String(), "superseded by a newer save") {
				t.Fatalf("a replaced source was reported: %q", f.stderr.String())
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if tc.want != nil && (f.updates == updates || !reflect.DeepEqual(f.served[0].Access, tc.want)) {
				t.Fatalf("after %d updates the session's alpha access is %+v, want %+v", f.updates-updates, f.served[0].Access, tc.want)
			}
		})
	}
}

func TestDevPicksUpTheSessionAnEarlierRunLeft(t *testing.T) {
	for _, tc := range []struct {
		name             string
		between          func(*testing.T, *reloadFixture)
		creates, uploads int
	}{
		{name: "a reload that fails is neither reported ready nor uploaded", creates: 1, between: func(_ *testing.T, f *reloadFixture) { f.failNext = true }},
		{name: "an app that no longer runs is started", creates: 1, uploads: 1, between: func(_ *testing.T, f *reloadFixture) { f.running = map[string][]byte{} }},
		{name: "the same apps from another directory start their own session", creates: 2, uploads: 1, between: func(t *testing.T, f *reloadFixture) {
			moved := filepath.Join(t.TempDir(), "elsewhere")
			ok(t, os.Rename(f.root, moved))
			f.root = moved
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startReloadFixture(t, true)
			ok(t, f.stop())
			f.update(func() { tc.between(t, f) })
			uploaded := f.uploads()
			f.start()
			f.watching()
			ok(t, f.stop())
			if uploads := f.uploads() - uploaded; uploads != tc.uploads {
				t.Fatalf("uploads = %d, want %d", uploads, tc.uploads)
			}
			if f.created() != tc.creates {
				t.Fatalf("creates = %d, want %d; stderr=%q", f.created(), tc.creates, f.stderr.String())
			}
			if names := f.apps(); !slices.Equal(names, []string{"alpha", "linear"}) {
				t.Fatalf("session apps = %v", names)
			}
			failed := strings.Contains(f.stderr.String(), "alpha failed")
			if failed == strings.Contains(f.stderr.String(), "alpha ready") || failed == strings.Contains(f.stdout.String(), "\nReady\n") {
				t.Fatalf("stdout=%q stderr=%q", f.stdout.String(), f.stderr.String())
			}
		})
	}
}

func TestDevResumesTheAppsAnEarlierRunStarted(t *testing.T) {
	f := startReloadFixture(t, true, map[string]string{"alpha/server.py": "import mcp\n", "alpha/package.json": `{"private":true,"dependencies":{"holon-ui":"0.0.1"}}`})
	resume := func(tools string) (before, after []sentSource) {
		t.Helper()
		ok(t, f.stop())
		before = f.reloadRequests()
		testfiles.Write(t, f.root, map[string]string{"alpha/tools.py": tools})
		f.start()
		f.watching()
		return before, f.reloadRequests()[len(before):]
	}
	ok(t, os.Chmod(filepath.Join(f.root, "alpha", "tools.py"), 0o600))
	if before, after := resume("first"); len(after) != 1 || after[0].Digest != before[len(before)-1].Digest {
		t.Fatalf("a source changed only in its group's and others' permissions was sent %d times, not as it runs", len(after))
	}
	runs := func(tools string) {
		t.Helper()
		resume(tools)
		f.mu.Lock()
		running := overlayEntries(t, f.running["alpha"])
		f.mu.Unlock()
		if client := string(running["generated/holon-ui/tools/alpha/index.mjs"]); string(running["tools.py"]) != tools || !strings.Contains(client, "lookup_"+tools) {
			t.Fatalf("after an edit to %q alpha runs %q with the clients %q", tools, running["tools.py"], client)
		}
	}
	runs("second")
	resume("")
	runs("third")
}

func TestDevAppliesProjectChanges(t *testing.T) {
	f := startReloadFixture(t, true, betaFiles)
	for _, step := range []struct {
		files        map[string]string
		fail         bool
		line, served string
	}{
		{files: map[string]string{manifestFileName: alphaManifest + betaApp}, fail: true, line: "manifest replacement outcome conflicts", served: "alpha linear"},
		{files: map[string]string{"alpha/tools.py": "second"}, line: "beta ready", served: "alpha beta linear"},
		{files: map[string]string{manifestFileName: alphaManifest}, line: "beta removed", served: "alpha linear"},
	} {
		f.update(func() { f.failSave = step.fail })
		f.save(step.files, step.line)
		if apps := strings.Join(f.apps(), " "); apps != step.served {
			t.Fatalf("session apps = %v, want %v", apps, step.served)
		}
	}
	sent := len(f.reloadRequests())
	f.update(func() { f.served = nil })
	f.save(map[string]string{"alpha/tools.py": "third"}, "alpha failed: application removed from the session")
	if !strings.Contains(f.stdout.String(), "/mcp/beta") || len(f.reloadRequests()) != sent {
		t.Fatalf("sources sent to an app removed from the session = %d; stdout=%q", len(f.reloadRequests())-sent, f.stdout.String())
	}
}

func TestDevSessionLifecycle(t *testing.T) {
	f := startReloadFixture(t, true, betaFiles, map[string]string{manifestFileName: alphaManifest + betaApp})
	f.mu.Lock()
	app := f.served[0]
	f.mu.Unlock()
	if app.Image != "" || app.Port != 0 || !app.Source {
		t.Fatalf("session app = %+v", app)
	}
	config := f.harness.run.Auth.ConfigDir
	testfiles.Write(t, config, map[string]string{"config.json": `{"origin":"https://other.example"}`})
	before := len(f.reloadRequests())
	f.harness.files.save(t, f.root, map[string]string{"alpha/tools.py": "second"})
	f.await(func() bool { return len(f.reloadRequests()) > before })
	sent := f.reloadRequests()
	stepUntil(t, f.clock, 0, func() bool {
		var tagged ocispec.Manifest
		return json.Unmarshal(f.item("manifests/"+sessionUID), &tagged) == nil && len(tagged.Layers) == 1 && tagged.Layers[0].Digest.String() == sent[len(sent)-1].Digest
	})
	f.update(func() { f.outage = sets.New[string]() })
	stepUntil(t, f.clock, renewalInterval, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.outage.HasAll(protocol.ToolGetSession, protocol.ToolRenewSession)
	})
	f.update(func() { f.outage = nil })
	ok(t, f.stop())
	requests := f.reloadRequests()
	req := requests[len(requests)-1]
	f.mu.Lock()
	if f.updates != 0 || len(requests) != 3 || req.Session != "gentle-otter-482" || req.App != "alpha" || strings.Count(f.stdout.String(), "Ready\n") != 1 {
		t.Fatalf("updates = %d, sources sent = %d, the last to %s %s; stdout=%q", f.updates, len(requests), req.Session, req.App, f.stdout.String())
	}
	f.mu.Unlock()
	var tagged ocispec.Manifest
	if err := json.Unmarshal(f.item("manifests/"+sessionUID), &tagged); err != nil || tagged.ArtifactType != runtimecontract.OverlayMediaType || len(tagged.Layers) != 1 ||
		tagged.Layers[0].Digest.String() != req.Digest || !bytes.Equal(f.item("blobs/"+req.Digest), req.body) || string(overlayEntries(t, req.body)["tools.py"]) != "second" {
		t.Fatalf("the session's tag names %+v, want %s: %v", tagged.Layers, req.Digest, err)
	}
	testfiles.Write(t, config, map[string]string{"config.json": `{"origin":"` + f.harness.server.URL + `"}`})
	f.update(func() { f.ambiguous = true })
	f.start("--detach")
	f.await(func() bool { return f.created() == 2 })
	if err := f.stop(); err == nil || !strings.Contains(err.Error(), "outcome is unknown; inspect sessions at https://console."+f.harness.baseHost+"/?environment=development before retrying") || f.created() != 2 {
		t.Fatalf("ambiguous creation: creates=%d error=%v", f.created(), err)
	}
}

func TestDevSendsClientsAndPagesOnFirstStart(t *testing.T) {
	type send struct{ clients, page bool }
	for _, tc := range []struct {
		name, app, client string
		files             map[string]string
		sends             []send
		detach            bool
	}{
		{name: "a page that takes no client is sent again to be built", app: "alpha", client: "generated/holon-ui/index.mjs", files: map[string]string{"alpha/package.json": `{"private":true,"scripts":{"build":"vite build"}}`}, sends: []send{{}, {page: true}}},
		{
			name: "a dependency chain starts each server with the clients of the apps it requires, its session's own among them", app: "gamma", client: "generated/holon-sh/tools/beta/index.mjs",
			files: map[string]string{
				manifestFileName: gammaManifest + betaApp, "beta/server.json": strings.ReplaceAll(requiresAlpha, "/gamma", "/beta"),
				"beta/server.ts": "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n", "beta/package.json": `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`,
				"gamma/server.json": strings.ReplaceAll(requiresAlpha, `"alpha":{}`, `"beta":{},"linear":{}`),
				"gamma/server.ts":   "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n", "gamma/package.json": `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-sh":"0.0.1","holon-ui":"0.0.1"}}`,
			},
			sends: []send{{clients: true}, {clients: true, page: true}},
		},
		{
			name: "a server starts and detaches with the clients it can read when a required app's contract cannot be read", app: "gamma", client: "generated/holon-sh/tools/alpha/index.mjs",
			files: map[string]string{
				manifestFileName: gammaManifest, "gamma/server.json": strings.ReplaceAll(requiresAlpha, `"alpha":{}`, `"alpha":{},"delta":{}`),
				"gamma/server.ts": "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n", "gamma/package.json": `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`,
			},
			sends: []send{{clients: true}}, detach: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startReloadFixture(t, true, map[string]string{"alpha/server.py": "import mcp\n"}, tc.files)
			var sends []send
			for _, reload := range f.reloadRequests() {
				if reload.App == tc.app {
					overlay := overlayEntries(t, reload.body)
					var plan runtimecontract.Plan
					_ = json.Unmarshal(overlay[runtimecontract.PlanFile], &plan)
					sends = append(sends, send{clients: strings.Contains(string(overlay[tc.client]), "lookup"), page: plan.Prepare != nil})
				}
			}
			_, err := os.Stat(filepath.Join(f.root, tc.app, tc.client))
			if !slices.Equal(sends, tc.sends) || (err == nil) != tc.sends[len(tc.sends)-1].clients || strings.Count(f.stderr.String(), tc.app+" ready") != 1 {
				t.Fatalf("%s sends = %+v, local %s: %v; stderr=%q", tc.app, sends, tc.client, err, f.stderr.String())
			}
			if tc.detach {
				ok(t, f.stop())
				f.start("--detach")
				f.await(func() bool { return strings.Contains(f.stdout.String(), "Expires") })
				ok(t, f.stop())
				if !strings.Contains(f.stderr.String(), "MCP contracts delta:") {
					t.Fatalf("detached start did not report the unreadable contract: %q", f.stderr.String())
				}
			}
		})
	}
}

func TestDevShowsReloadDetailsOnlyWhenVerbose(t *testing.T) {
	f := startReloadFixture(t, true)
	f.update(func() { f.unsaved = true })
	f.save(map[string]string{"alpha/tools.py": "second"}, "alpha ready")
	f.update(func() { f.failNext = true })
	f.save(map[string]string{"alpha/tools.py": "third"}, "alpha failed: npm install: exit status 1\n"+failureTail)
	f.clock.Step(time.Minute)
	ok(t, f.stop())
	for _, hidden := range []string{installed, "npm error 404", "Timing ", "grant-secret", "alpha starting up", "a restart loses it"} {
		if output := f.stdout.String() + f.stderr.String(); strings.Contains(output, hidden) {
			t.Fatalf("quiet dev showed %q in %q", hidden, output)
		}
	}
	f.update(func() { f.unsaved = false })
	testfiles.Write(t, f.root, map[string]string{manifestFileName: alphaManifest + "- name: unused\n  path: ./not-checked-out\n"})
	f.start("--verbose", "alpha", "delta=https://delta.example/mcp", "alpha")
	f.await(func() bool {
		out := f.stderr.String()
		return strings.Contains(out, installed) && strings.Contains(out, "Timing alpha reload:") && strings.Contains(f.stdout.String(), "alpha starting up")
	})
	if apps := f.apps(); !slices.Equal(apps, []string{"alpha", "delta", "linear"}) || !strings.Contains(f.stdout.String(), "/mcp/delta") {
		t.Fatalf("session apps = %v; stdout=%q", apps, f.stdout.String())
	}
	f.update(func() { f.failNext = true })
	f.save(map[string]string{"alpha/tools.py": "fourth"}, "alpha failed: npm install: exit status 1\n  npm error 404\n"+failureTail)
}

func TestDevStartupInstallsNothingOnThisMachine(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	f := startReloadFixture(t, false, map[string]string{manifestFileName: alphaManifest + "  mount: /docs\n"})
	f.await(func() bool { return strings.Contains(f.stdout.String(), "Starting") })
	f.update(func() { f.ready = true })
	f.watching()
	if stderr := f.stderr.String(); strings.Index(stderr, "alpha building\n") < 0 || strings.Index(stderr, "alpha ready in ") < strings.Index(stderr, "alpha building\n") {
		t.Fatalf("stderr = %q", stderr)
	}
	if strings.Count(f.stdout.String(), "Browser  https://gentle-otter-482."+f.harness.baseHost+"/docs/\n") != 1 || !strings.Contains(f.stdout.String(), "\nReady\n") {
		t.Fatalf("stdout = %q", f.stdout.String())
	}
	f.harness.files.save(t, f.root, map[string]string{"alpha/package.json": `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`})
	f.await(func() bool {
		data, _ := os.ReadFile(filepath.Join(f.root, "alpha", "package.json"))
		return strings.Contains(string(data), `"#holon-sh"`)
	})
}
