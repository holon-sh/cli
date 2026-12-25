package installation

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/holon-sh/cli/internal/manifest"
	"github.com/holon-sh/cli/internal/testfiles"
	sharedcli "github.com/holon-sh/cli/pkg/cli"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/hookartifact"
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
	stdout, stderr                                *observedOutput
	stop                                          func() error
	mu                                            sync.Mutex
	ready, ambiguous, failNext, failSave, unsaved bool
	outage                                        map[string]bool
	updates, creates, revision                    int
	served                                        []protocol.App
	changed                                       chan struct{}
	reads                                         int
	lastRead                                      string
	reloads                                       []sentSource
	running                                       map[string][]byte
}

type sentSource struct {
	Session, App, Digest string
	body                 []byte
}

func (f *reloadFixture) lock(fn func())       { f.mu.Lock(); defer f.mu.Unlock(); fn() }
func (f *reloadFixture) update(change func()) { f.lock(func() { change(); f.moved() }) }
func (f *reloadFixture) moved()               { f.revision++; close(f.changed); f.changed = make(chan struct{}) }
func (f *reloadFixture) reloadRequests() []sentSource {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reloads)
}

func withReload(t *testing.T, ready bool, files []map[string]string, fn func(*testing.T, *reloadFixture)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		f := startReloadFixture(t, ready, files...)
		defer func() { _ = f.stop() }()
		fn(t, f)
	})
}

func startReloadFixture(t *testing.T, ready bool, files ...map[string]string) *reloadFixture {
	t.Helper()
	h := newRunHarness(t)
	h.grantHost = "dev." + h.baseHost
	f := &reloadFixture{t: t, root: t.TempDir(), harness: h, ready: ready, changed: make(chan struct{})}
	testfiles.Write(t, f.root, map[string]string{
		manifestFileName: alphaManifest, "alpha/server.py": "app = None", "alpha/tools.py": "first",
		"alpha/pyproject.toml": alphaProject, "alpha/uv.lock": alphaLock,
	})
	for _, more := range files {
		testfiles.Write(t, f.root, more)
	}
	h.registry.onRequest = func(_ http.ResponseWriter, r *http.Request) bool {
		f.mu.Lock()
		unsaved := f.unsaved
		f.mu.Unlock()
		if !unsaved || !strings.HasSuffix(r.URL.Path, "/manifests/"+sessionUID) {
			return false
		}
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		return true
	}
	h.control.on(func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, "dev."+h.baseHost)
		app := toolArgs(r)["app"].(string)
		f.mu.Lock()
		running, runningOK := f.running[app]
		binding := slices.ContainsFunc(f.served, func(s protocol.App) bool { return s.Name == app && s.Binding })
		inherited := slices.ContainsFunc(f.served, func(s protocol.App) bool { return s.Name == app && s.Inherited })
		f.mu.Unlock()
		if binding {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"code":"forbidden","message":"`+app+` is a binding provider and admits only the platform controller"}}`)
			return
		}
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
	}, protocol.ToolGetAppContract)
	session := func() protocol.SessionResponse {
		condition := protocol.Condition{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}
		if !f.ready {
			condition = protocol.Condition{Type: protocol.ConditionReady, Status: "False", Reason: "Provisioning"}
		}
		return protocol.SessionResponse{
			Name: "gentle-otter-482", UID: sessionUID, Apps: f.served, Revision: strconv.Itoa(f.revision),
			Endpoints: []protocol.SessionEndpoint{{Name: "alpha"}}, Conditions: []protocol.Condition{condition},
		}
	}
	h.control.on(func(w http.ResponseWriter, r *http.Request) {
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
			f.outage[tool] = true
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
			f.reads, f.lastRead = f.reads+1, input.Revision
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
	}, protocol.ToolCreateSession, protocol.ToolGetSession, protocol.ToolRenewSession, protocol.ToolUpdateSession)
	h.control.on(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"records": []map[string]string{{"time": "2026-11-09T10:00:00.1Z", "app": "alpha", "body": "starting up"}}})
	}, protocol.ToolGetLogs)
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
	h.startSynced(t)
	f.start()
	if ready {
		f.watching()
	}
	return f
}

func (f *reloadFixture) start(args ...string) {
	f.t.Helper()
	var stop func() error
	f.stdout, f.stderr, stop = startDev(f.t, f.harness.run, append([]string{"--file", filepath.Join(f.root, manifestFileName)}, args...)...)
	f.stop = sync.OnceValue(stop)
}

func (f *reloadFixture) await(step time.Duration, check func() bool) {
	f.t.Helper()
	for range 200 {
		synctest.Wait()
		if check() {
			return
		}
		if step == 0 {
			break
		}
		time.Sleep(step)
	}
	f.t.Fatal("condition not met")
}

func (f *reloadFixture) watching() {
	f.await(time.Second, func() bool { return strings.Contains(f.stderr.String(), "Watching for changes.") })
}

func (f *reloadFixture) save(files map[string]string, line string) {
	f.t.Helper()
	var reads int
	f.await(time.Second, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		reads = f.reads
		return reads > 0 && f.lastRead == strconv.Itoa(f.revision)
	})
	from := len(f.stderr.String())
	f.harness.files.save(f.t, f.root, files)
	f.await(time.Second, func() bool {
		if line != "" {
			return strings.Contains(f.stderr.String()[from:], line)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.reads > reads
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
		{name: "files an editor writes while saving do nothing", saves: []map[string]string{{"alpha/.tools.py.swp": "swap", "alpha/tools.py~": "first", manifestFileName: alphaManifest + "# comment\n"}, {"alpha/tools.py": "second"}}, lines: []string{"", "alpha ready"}, reloads: 1},
		{name: "a failed reload is reported, and the source before it is sent again", failReload: true, saves: []map[string]string{{"alpha/tools.py": "second"}, {"alpha/tools.py": "first"}}, lines: []string{"alpha failed", "alpha ready"}, reloads: 2},
		{name: "a source not saved within a minute is reported, and one a newer save replaced is not", unsaved: true, saves: []map[string]string{{"alpha/tools.py": "second"}, {"alpha/tools.py": "third"}}, lines: []string{"alpha ready in", "a restart loses it"}, reloads: 2},
		{name: "a holon.yaml change keeps the session's rule, whose tool rule for a tool the app stops listing is reported", rule: &protocol.AppAccess{Server: &protocol.AccessRule{}, Tools: map[string]protocol.AccessRule{"lookup_first": {}}}, want: &protocol.AppAccess{Server: &protocol.AccessRule{}, Tools: map[string]protocol.AccessRule{"lookup_first": {}}}, saves: []map[string]string{{manifestFileName: alphaManifest + "# comment\n"}, {"alpha/tools.py": "second"}}, lines: []string{"alpha ready", "lookup_first"}, reloads: 1},
		{name: "a holon.yaml change sends an app the session only inherits with the sign-in default, not production's rule", rule: &protocol.AppAccess{Server: &protocol.AccessRule{}}, inherited: true, want: &protocol.AppAccess{Server: &protocol.AccessRule{OAuth: &protocol.OAuthRequirement{}}}, saves: []map[string]string{{manifestFileName: alphaManifest + "  mount: /notes\n"}}, lines: []string{"alpha ready"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withReload(t, true, []map[string]string{tc.files}, func(t *testing.T, f *reloadFixture) {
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
				if tc.unsaved && strings.Count(f.stderr.String(), "a restart loses it") != 1 {
					t.Fatalf("unrecorded warning count != 1: %q", f.stderr.String())
				}
				f.mu.Lock()
				defer f.mu.Unlock()
				if tc.want != nil {
					if f.updates == updates || !reflect.DeepEqual(f.served[0].Access, tc.want) {
						t.Fatalf("after %d updates the session's alpha access is %+v, want %+v", f.updates-updates, f.served[0].Access, tc.want)
					}
				} else if f.updates != updates {
					t.Fatalf("unexpected session updates: %d", f.updates-updates)
				}
			})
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
			withReload(t, true, nil, func(t *testing.T, f *reloadFixture) {
				ok(t, f.stop())
				f.update(func() { tc.between(t, f) })
				f.harness.registry.mu.Lock()
				uploaded := f.harness.registry.uploads
				f.harness.registry.mu.Unlock()
				f.start()
				f.watching()
				ok(t, f.stop())
				f.harness.registry.mu.Lock()
				uploads := f.harness.registry.uploads - uploaded
				f.harness.registry.mu.Unlock()
				if uploads != tc.uploads {
					t.Fatalf("uploads = %d, want %d", uploads, tc.uploads)
				}
				f.mu.Lock()
				creates := f.creates
				f.mu.Unlock()
				if creates != tc.creates {
					t.Fatalf("creates = %d, want %d; stderr=%q", creates, tc.creates, f.stderr.String())
				}
				if names := f.apps(); !slices.Equal(names, []string{"alpha", "linear"}) {
					t.Fatalf("session apps = %v", names)
				}
				failed := strings.Contains(f.stderr.String(), "alpha failed")
				if failed == strings.Contains(f.stderr.String(), "alpha ready") || failed == strings.Contains(f.stdout.String(), "\nReady\n") {
					t.Fatalf("stdout=%q stderr=%q", f.stdout.String(), f.stderr.String())
				}
			})
		})
	}
}

func TestDevResumesTheAppsAnEarlierRunStarted(t *testing.T) {
	withReload(t, true, []map[string]string{{"alpha/server.py": "import mcp\n", "alpha/package.json": `{"private":true,"dependencies":{"holon-ui":"0.0.1"}}`}}, func(t *testing.T, f *reloadFixture) {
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
			if string(running["tools.py"]) != tools || !hasClient(running, "generated/holon-ui", "lookup_"+tools) {
				t.Fatalf("after an edit to %q alpha runs %q without generated client", tools, running["tools.py"])
			}
		}
		runs("second")
		resume("")
		runs("third")
	})
}

func TestDevAppliesProjectChanges(t *testing.T) {
	withReload(t, true, []map[string]string{betaFiles}, func(t *testing.T, f *reloadFixture) {
		for _, step := range []struct {
			files        map[string]string
			fail         bool
			line, served string
		}{
			{files: map[string]string{manifestFileName: alphaManifest + betaApp}, fail: true, line: "manifest ", served: "alpha linear"},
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
		f.save(map[string]string{"alpha/tools.py": "third"}, "alpha failed")
		if !strings.Contains(f.stdout.String(), "/mcp/beta") || len(f.reloadRequests()) != sent {
			t.Fatalf("sources sent to an app removed from the session = %d; stdout=%q", len(f.reloadRequests())-sent, f.stdout.String())
		}
	})
}

func TestDevSessionLifecycle(t *testing.T) {
	withReload(t, true, []map[string]string{betaFiles, {manifestFileName: alphaManifest + betaApp}}, func(t *testing.T, f *reloadFixture) {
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
		f.await(time.Second, func() bool { return len(f.reloadRequests()) > before })
		sent := f.reloadRequests()
		f.await(0, func() bool {
			var tagged ocispec.Manifest
			return json.Unmarshal(f.item("manifests/"+sessionUID), &tagged) == nil && len(tagged.Layers) == 1 && tagged.Layers[0].Digest.String() == sent[len(sent)-1].Digest
		})
		f.update(func() { f.outage = map[string]bool{} })
		f.await(time.Minute, func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.outage[protocol.ToolGetSession] && f.outage[protocol.ToolRenewSession]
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
		testfiles.Write(t, config, map[string]string{"config.json": `{"origin":"` + f.harness.origin() + `"}`})
		f.update(func() { f.ambiguous = true })
		f.start("--detach")
		f.await(time.Second, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.creates == 2 })
		if err := f.stop(); err == nil {
			t.Fatalf("ambiguous creation succeeded")
		}
	})
}

func TestDevSendsClientsAndPagesOnFirstStart(t *testing.T) {
	type send struct{ clients, page bool }
	for _, tc := range []struct {
		name, app, slot string
		files           map[string]string
		want            send
		detach          bool
	}{
		{name: "a page that takes no client is built", app: "alpha", slot: "generated/holon-ui", files: map[string]string{"alpha/package.json": `{"private":true,"scripts":{"build":"vite build"}}`}, want: send{page: true}},
		{
			name: "a dependency chain starts each server with the clients of the apps it requires, its session's own among them", app: "gamma", slot: "generated/holon-sh",
			files: map[string]string{
				manifestFileName: gammaManifest + betaApp, "beta/server.json": strings.ReplaceAll(requiresAlpha, "/gamma", "/beta"),
				"beta/server.ts": "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n", "beta/package.json": `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`,
				"gamma/server.json": strings.ReplaceAll(requiresAlpha, `"alpha":{}`, `"beta":{},"linear":{}`),
				"gamma/server.ts":   "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n", "gamma/package.json": `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-sh":"0.0.1","holon-ui":"0.0.1"}}`,
			},
			want: send{clients: true, page: true},
		},
		{
			name: "a server starts and detaches with the clients it can read when a required app's contract cannot be read", app: "gamma", slot: "generated/holon-sh",
			files: map[string]string{
				manifestFileName: gammaManifest, "gamma/server.json": strings.ReplaceAll(requiresAlpha, `"alpha":{}`, `"alpha":{},"delta":{}`),
				"gamma/server.ts": "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n", "gamma/package.json": `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`,
			},
			want: send{clients: true}, detach: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withReload(t, true, []map[string]string{{"alpha/server.py": "import mcp\n"}, tc.files}, func(t *testing.T, f *reloadFixture) {
				var sends []send
				for _, reload := range f.reloadRequests() {
					if reload.App == tc.app {
						overlay := overlayEntries(t, reload.body)
						var plan runtimecontract.Plan
						_ = json.Unmarshal(overlay[runtimecontract.PlanFile], &plan)
						sends = append(sends, send{clients: hasClient(overlay, tc.slot, "lookup"), page: plan.Prepare != nil})
					}
				}
				_, err := os.Stat(filepath.Join(f.root, tc.app, tc.slot, "index.mjs"))
				if len(sends) == 0 || sends[0].clients != tc.want.clients || sends[len(sends)-1] != tc.want || (err == nil) != tc.want.clients || strings.Count(f.stderr.String(), tc.app+" ready") != 1 {
					t.Fatalf("%s sends = %+v, want %+v, local %s/index.mjs: %v; stderr=%q", tc.app, sends, tc.want, tc.slot, err, f.stderr.String())
				}
				if tc.detach {
					ok(t, f.stop())
					f.start("--detach")
					f.await(time.Second, func() bool { return strings.Contains(f.stdout.String(), "Expires") })
					ok(t, f.stop())
					if !strings.Contains(f.stderr.String(), "delta") {
						t.Fatalf("detached start did not report the unreadable contract: %q", f.stderr.String())
					}
				}
			})
		})
	}
}

func TestDevSendsOwnClientOnFirstStart(t *testing.T) {
	files := map[string]string{
		manifestFileName:       alphaManifest + betaApp,
		"alpha/server.py":      "import mcp\nfrom holon.apps import apps\n",
		"alpha/pyproject.toml": alphaProject + "dependencies = [\"holon-sh\"]\n",
		"beta/server.ts":       "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n",
		"beta/package.json":    `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`,
		"beta/tools.py":        "first",
	}
	withReload(t, true, []map[string]string{files}, func(t *testing.T, f *reloadFixture) {
		var alphaSends, betaSends []map[string][]byte
		for _, reload := range f.reloadRequests() {
			switch reload.App {
			case "alpha":
				alphaSends = append(alphaSends, overlayEntries(t, reload.body))
			case "beta":
				betaSends = append(betaSends, overlayEntries(t, reload.body))
			}
		}
		if len(betaSends) == 0 || !bytes.Contains(betaSends[0]["generated/holon-sh/index.mjs"], []byte(`"beta"`)) || !bytes.Contains(betaSends[0]["package.json"], []byte(`"#holon-sh"`)) {
			t.Fatalf("beta sends = %d, want generated/holon-sh own client on first send", len(betaSends))
		}
		if data, err := os.ReadFile(filepath.Join(f.root, "beta", "generated", "holon-sh", "tools", "beta", "index.d.mts")); err != nil || !bytes.Contains(data, []byte("lookup")) {
			t.Fatalf("beta local own client missing served tools: %q, %v", data, err)
		}
		if len(alphaSends) < 2 || !bytes.Contains(alphaSends[0]["holon/apps/__init__.py"], []byte("_Unlisted()")) || !hasClient(alphaSends[len(alphaSends)-1], "holon/apps", "lookup") {
			t.Fatalf("alpha sends = %d, want _Unlisted() on first send and lookup on last send", len(alphaSends))
		}
	})
}

func TestDevReloadsChangedSourcePathBeforeCheckingImageExpects(t *testing.T) {
	contractDoc := func(tools string) *typegen.Document {
		var served typegen.Served
		raw := strings.NewReplacer(`"lookup"`, `"lookup_`+tools+`"`, `"description":"alpha"`, `"description":"`+tools+`"`).Replace(servedContract)
		ok(t, json.Unmarshal([]byte(raw), &served))
		doc := must(served.Document("alpha"))(t)
		return must(typegen.NewDocument(&typegen.Metadata{
			Identity: typegen.Identity{Name: "example.com/alpha", Version: "1"},
			Schema:   doc.Schema,
		}))(t)
	}
	v1Doc, v2Doc := contractDoc("first"), contractDoc("second")
	withReload(t, true, []map[string]string{{
		"alpha/server.py":         "import mcp\n",
		"alpha-v2/server.py":      "import mcp\n",
		"alpha-v2/tools.py":       "second",
		"alpha-v2/pyproject.toml": alphaProject,
		"alpha-v2/uv.lock":        alphaLock,
	}}, func(t *testing.T, f *reloadFixture) {
		v1Image := publishTypeMetadata(t, f.harness.registry, testRegistry, "caller/v1", &typegen.Metadata{
			Identity: typegen.Identity{Name: "example.com/caller", Version: "1.0.0"},
			Requires: map[string]string{"alpha": v1Doc.Digest},
		}, v1Doc)
		v2Image := publishTypeMetadata(t, f.harness.registry, testRegistry, "caller/v2", &typegen.Metadata{
			Identity: typegen.Identity{Name: "example.com/caller", Version: "2.0.0"},
			Requires: map[string]string{"alpha": v2Doc.Digest},
		}, v2Doc)
		f.save(map[string]string{
			manifestFileName: alphaManifest + "- name: caller\n  image: " + v1Image + "\n",
		}, "caller ready")
		before := len(f.reloadRequests())
		f.save(map[string]string{
			manifestFileName: "apps:\n- name: alpha\n  path: ./alpha-v2\n- name: caller\n  image: " + v2Image + "\n",
		}, "caller ready")
		if len(f.reloadRequests()) <= before {
			t.Fatalf("alpha-v2 was not uploaded before checking caller v2 expectations")
		}
		if strings.Contains(f.stderr.String(), "MCP types") || strings.Contains(f.stderr.String(), "has changed the typed contract") {
			t.Fatalf("unexpected contract mismatch on compatible update: stderr=%q", f.stderr.String())
		}
	})
}

func TestDevContractErrorDoesNotBlockIndependentApp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startReloadFixture(t, true, map[string]string{
			manifestFileName:         alphaManifest + "- name: catalog\n  path: ./catalog\n",
			"alpha/server.py":        "import mcp\n",
			"catalog/server.py":      "import mcp\n",
			"catalog/pyproject.toml": alphaProject,
			"catalog/uv.lock":        alphaLock,
			"catalog/server.json":    `{"name":"example.com/catalog","version":"1.0.0"}`,
		})
		defer func() { _ = f.stop() }()
		f.await(time.Second, func() bool {
			return strings.Contains(f.stderr.String(), "alpha ready") && strings.Contains(f.stderr.String(), "catalog failed")
		})
		ok(t, f.stop())
		if !slices.ContainsFunc(f.reloadRequests(), func(s sentSource) bool { return s.App == "alpha" }) {
			t.Fatalf("independent app alpha was not uploaded: reloads=%+v", f.reloadRequests())
		}
		if strings.Contains(f.stdout.String(), "\nReady\n") {
			t.Fatalf("session printed Ready while catalog failed to start: stdout=%q", f.stdout.String())
		}
	})
}

func TestDevShowsReloadDetailsOnlyWhenVerbose(t *testing.T) {
	withReload(t, true, nil, func(t *testing.T, f *reloadFixture) {
		f.update(func() { f.unsaved = true })
		f.save(map[string]string{"alpha/tools.py": "second"}, "alpha ready")
		f.update(func() { f.failNext = true })
		f.save(map[string]string{"alpha/tools.py": "third"}, "alpha failed: npm install: exit status 1\n"+failureTail)
		time.Sleep(time.Minute)
		synctest.Wait()
		ok(t, f.stop())
		for _, hidden := range []string{installed, "npm error 404", "Timing ", "grant-secret", "alpha starting up", "a restart loses it"} {
			if output := f.stdout.String() + f.stderr.String(); strings.Contains(output, hidden) {
				t.Fatalf("quiet dev showed %q in %q", hidden, output)
			}
		}
		f.update(func() { f.unsaved = false })
		testfiles.Write(t, f.root, map[string]string{manifestFileName: alphaManifest + "- name: unused\n  path: ./not-checked-out\n"})
		f.start("--verbose", "alpha", "delta=https://delta.example/mcp", "alpha")
		f.await(time.Second, func() bool {
			out := f.stderr.String()
			return strings.Contains(out, installed) && strings.Contains(out, "Timing ") && strings.Contains(f.stdout.String(), "alpha starting up")
		})
		if apps := f.apps(); !slices.Equal(apps, []string{"alpha", "delta", "linear"}) || !strings.Contains(f.stdout.String(), "/mcp/delta") {
			t.Fatalf("session apps = %v; stdout=%q", apps, f.stdout.String())
		}
		f.update(func() { f.failNext = true })
		f.save(map[string]string{"alpha/tools.py": "fourth"}, "alpha failed: npm install: exit status 1\n  npm error 404\n"+failureTail)
	})
}

func TestDevStartupInstallsNothingOnThisMachine(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	withReload(t, false, []map[string]string{{manifestFileName: alphaManifest + "  mount: /docs\n"}}, func(t *testing.T, f *reloadFixture) {
		f.await(time.Second, func() bool { return strings.Contains(f.stdout.String(), "Starting") })
		f.update(func() { f.ready = true })
		f.watching()
		if stderr := f.stderr.String(); strings.Index(stderr, "alpha building\n") < 0 || strings.Index(stderr, "alpha ready in ") < strings.Index(stderr, "alpha building\n") {
			t.Fatalf("stderr = %q", stderr)
		}
		if strings.Count(f.stdout.String(), "Browser  https://gentle-otter-482."+f.harness.baseHost+"/docs/\n") != 1 || !strings.Contains(f.stdout.String(), "\nReady\n") {
			t.Fatalf("stdout = %q", f.stdout.String())
		}
		f.harness.files.save(t, f.root, map[string]string{"alpha/package.json": `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`})
		f.await(time.Second, func() bool {
			data, _ := os.ReadFile(filepath.Join(f.root, "alpha", "package.json"))
			return strings.Contains(string(data), `"#holon-sh"`)
		})
	})
}

func TestDevPreDeployHookAndBindings(t *testing.T) {
	files := map[string]string{
		manifestFileName:            gammaManifest + "- name: db\n  path: ./db\n",
		"db/server.py":              "import mcp\n",
		"db/tools.py":               "first",
		"db/pyproject.toml":         strings.ReplaceAll(alphaProject, "alpha", "db"),
		"db/uv.lock":                strings.ReplaceAll(alphaLock, "alpha", "db"),
		"db/server.json":            `{"name":"example.com/db","version":"1.0.0","description":"DB","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{"binding":true}}}}`,
		"alpha/server.py":           "import mcp\n",
		"alpha/server.json":         `{"name":"example.com/alpha","version":"1.0.0","description":"Alpha","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{"bindings":["db"]}}}}`,
		"alpha/package.json":        `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-ui":"0.0.1"}}`,
		"alpha/hooks/pre-deploy.py": "def run():\n    pass\n",
		"gamma/server.json":         requiresAlpha,
		"gamma/server.ts":           "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n",
		"gamma/package.json":        `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`,
		"gamma/hooks/pre-deploy.ts": "export function run() {}\n",
	}
	alphaHook := hookartifact.Command(protocol.Hook{Event: "pre-deploy", Path: "hooks/pre-deploy.py", Runtime: "python"})
	gammaHook := hookartifact.Command(protocol.Hook{Event: "pre-deploy", Path: "hooks/pre-deploy.ts", Runtime: "node"})
	prepares := func(t *testing.T, reloads []sentSource, app string) (out [][][]string) {
		for _, r := range reloads {
			if r.App == app {
				var plan runtimecontract.Plan
				ok(t, json.Unmarshal(overlayEntries(t, r.body)[runtimecontract.PlanFile], &plan))
				out = append(out, plan.Prepare)
			}
		}
		return out
	}
	withReload(t, true, []map[string]string{files}, func(t *testing.T, f *reloadFixture) {
		f.mu.Lock()
		alpha := f.served[slices.IndexFunc(f.served, func(a protocol.App) bool { return a.Name == "alpha" })]
		db := f.served[slices.IndexFunc(f.served, func(a protocol.App) bool { return a.Name == "db" })]
		f.mu.Unlock()
		if !slices.Equal(alpha.Bindings, []string{"db"}) || !db.Binding {
			t.Fatalf("session alpha bindings = %v, db binding = %t", alpha.Bindings, db.Binding)
		}
		if strings.Contains(f.stderr.String(), "MCP types") || strings.Contains(f.stderr.String(), "forbidden") {
			t.Fatalf("binding provider failed contract generation: stderr=%q", f.stderr.String())
		}
		startup := f.reloadRequests()
		if !slices.ContainsFunc(startup, func(r sentSource) bool { return r.App == "db" }) {
			t.Fatalf("binding provider db was not uploaded: reloads=%+v", startup)
		}
		if got := prepares(t, startup, "alpha"); !reflect.DeepEqual(got, [][][]string{{alphaHook}, {{"npm", "run", "build"}}}) {
			t.Fatalf("alpha startup prepares = %+v", got)
		}
		if got := prepares(t, startup, "gamma"); !reflect.DeepEqual(got, [][][]string{{gammaHook}}) {
			t.Fatalf("gamma startup prepares = %+v", got)
		}
		f.save(map[string]string{"alpha/tools.py": "second"}, "gamma ready")
		after := f.reloadRequests()[len(startup):]
		if got := prepares(t, after, "alpha"); !reflect.DeepEqual(got, [][][]string{{{"npm", "run", "build"}, alphaHook}, {{"npm", "run", "build"}}}) {
			t.Fatalf("alpha reload prepares = %+v", got)
		}
		if got := prepares(t, after, "gamma"); !reflect.DeepEqual(got, [][][]string{{gammaHook}}) {
			t.Fatalf("gamma peer-reload prepares = %+v", got)
		}
		f.save(map[string]string{"db/tools.py": "second"}, "db ready")
		if strings.Contains(f.stderr.String(), "MCP types") || strings.Contains(f.stderr.String(), "forbidden") {
			t.Fatalf("binding provider reload failed contract generation: stderr=%q", f.stderr.String())
		}
	})
}

func TestDevGoSourceApp(t *testing.T) {
	goCompile := []string{"go", "build", "-buildvcs=false", "-trimpath", "-o", ".holon/server", "."}
	for _, tc := range []struct {
		name        string
		files       map[string]string
		wantInstall [][]string
		wantPrepare [][][]string
		wantClient  bool
	}{
		{
			name: "pure go compiles on first start without redundant second reload",
			files: map[string]string{
				manifestFileName:     "apps:\n- name: orders\n  path: ./orders\n",
				"orders/go.mod":      "module example.com/orders\n\ngo 1.27.0\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n",
				"orders/go.sum":      "",
				"orders/server.json": `{"name":"io.github.acme/orders","version":"0.1.0","description":"Orders"}`,
				"orders/server.go": `package main
import holon "github.com/holon-sh/sdk-go"
var app = holon.MustNewApp(holon.AppConfig{})
`,
			},
			wantInstall: [][]string{{"go", "mod", "download"}},
			wantPrepare: [][][]string{{goCompile}},
		},
		{
			name: "go with ui compiles first, then builds typed page and server",
			files: map[string]string{
				manifestFileName:      "apps:\n- name: orders\n  path: ./orders\n",
				"orders/go.mod":       "module example.com/orders\n\ngo 1.27.0\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n",
				"orders/go.sum":       "",
				"orders/server.json":  `{"name":"io.github.acme/orders","version":"0.1.0","description":"Orders"}`,
				"orders/package.json": `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-ui":"^0.0.1"}}`,
				"orders/server.go": `package main
import holon "github.com/holon-sh/sdk-go"
var app = holon.MustNewApp(holon.AppConfig{})
`,
			},
			wantInstall: [][]string{{"go", "mod", "download"}, {"npm", "install"}},
			wantPrepare: [][][]string{{goCompile}, {{"npm", "run", "build"}, goCompile}},
			wantClient:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withReload(t, true, []map[string]string{tc.files}, func(t *testing.T, f *reloadFixture) {
				var plans []runtimecontract.Plan
				var lastOverlay map[string][]byte
				for _, r := range f.reloadRequests() {
					if r.App == "orders" {
						lastOverlay = overlayEntries(t, r.body)
						var plan runtimecontract.Plan
						ok(t, json.Unmarshal(lastOverlay[runtimecontract.PlanFile], &plan))
						plans = append(plans, plan)
					}
				}
				if len(plans) != len(tc.wantPrepare) {
					t.Fatalf("plans = %+v, want %d reloads", plans, len(tc.wantPrepare))
				}
				for i, plan := range plans {
					if !reflect.DeepEqual(plan.Install.Commands, tc.wantInstall) || !reflect.DeepEqual(plan.Prepare, tc.wantPrepare[i]) || !slices.Equal(plan.Start, []string{".holon/server"}) {
						t.Fatalf("plan[%d] = %+v, want install=%v prepare=%v start=[.holon/server]", i, plan, tc.wantInstall, tc.wantPrepare[i])
					}
				}
				if tc.wantClient && !hasClient(lastOverlay, "generated/holon-ui", "lookup") {
					t.Fatalf("last overlay missing generated/holon-ui client")
				}
			})
		})
	}
}

func TestDevReloadWithoutManifest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := must(filepath.EvalSymlinks(t.TempDir()))(t)
		root := filepath.Join(parent, "checkout-123")
		testfiles.Write(t, root, map[string]string{
			"server.json":    `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders"}`,
			"server.py":      "app = None",
			"tools.py":       "first",
			"pyproject.toml": strings.ReplaceAll(alphaProject, "alpha", "orders"),
			"uv.lock":        strings.ReplaceAll(alphaLock, "alpha", "orders"),
		})
		t.Chdir(root)

		h := newRunHarness(t)
		h.grantHost = "dev." + h.baseHost
		var mu sync.Mutex
		var served []protocol.App
		var updates, revision int
		changed := make(chan struct{})
		running := map[string][]byte{}
		session := func() protocol.SessionResponse {
			return protocol.SessionResponse{
				Name: "gentle-otter-482", UID: sessionUID, Apps: served, Revision: strconv.Itoa(revision),
				Endpoints:  []protocol.SessionEndpoint{{Name: "orders"}},
				Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}},
			}
		}
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			var input struct {
				Apps    []protocol.App `json:"apps"`
				Desired struct {
					Apps []protocol.App `json:"apps"`
				} `json:"desired"`
				Revision string `json:"revision"`
			}
			ok(t, json.NewDecoder(r.Body).Decode(&input))
			switch toolName(r) {
			case protocol.ToolCreateSession:
				served = input.Apps
			case protocol.ToolUpdateSession:
				served = input.Desired.Apps
				updates++
				revision++
				close(changed)
				changed = make(chan struct{})
			case protocol.ToolGetSession:
				for input.Revision == strconv.Itoa(revision) && r.Context().Err() == nil {
					ch := changed
					mu.Unlock()
					select {
					case <-ch:
					case <-r.Context().Done():
					}
					mu.Lock()
				}
			}
			writeJSON(w, session())
		}, protocol.ToolCreateSession, protocol.ToolGetSession, protocol.ToolRenewSession, protocol.ToolUpdateSession)
		h.control.on(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, json.RawMessage(servedContract))
		}, protocol.ToolGetAppContract)
		h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			running[r.PathValue("app")] = body
			mu.Unlock()
			writeJSON(w, protocol.ReloadAppResult{Output: installed})
		})
		h.startSynced(t)

		_, stderr, stop := startDev(t, h.run)
		defer func() { _ = stop() }()
		await := func(check func() bool) {
			t.Helper()
			for range 200 {
				synctest.Wait()
				if check() {
					return
				}
				time.Sleep(time.Second)
			}
			t.Fatalf("condition not met; stderr=%q", stderr.String())
		}
		await(func() bool { return strings.Contains(stderr.String(), "Watching for changes.") })
		mu.Lock()
		if len(served) != 1 || served[0].Name != "orders" || len(served[0].Egress) != 0 {
			mu.Unlock()
			t.Fatalf("initial served = %+v", served)
		}
		mu.Unlock()

		h.files.save(t, root, map[string]string{
			"server.json": `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{"egress":[{"host":"api.example.com","ports":[443]}]}}}}`,
		})
		await(func() bool {
			mu.Lock()
			defer mu.Unlock()
			return updates >= 1 && len(served) == 1 && len(served[0].Egress) == 1 && served[0].Egress[0].Host == "api.example.com"
		})
	})

	t.Run("origin-only multi-app adds required sibling on server.json edit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			root := must(filepath.EvalSymlinks(t.TempDir()))(t)
			h := newRunHarness(t)
			h.grantHost = "dev." + h.baseHost
			testfiles.Write(t, root, map[string]string{
				manifestFileName:       "origin: " + h.origin() + "\n",
				"alpha/server.json":    `{"name":"io.github.acme/alpha","version":"1.0.0","description":"Alpha"}`,
				"alpha/server.py":      "app = None",
				"alpha/pyproject.toml": alphaProject,
				"alpha/uv.lock":        alphaLock,
				"beta/server.json":     `{"name":"io.github.acme/beta","version":"1.0.0","description":"Beta"}`,
				"beta/server.py":       "app = None",
				"beta/pyproject.toml":  strings.ReplaceAll(alphaProject, "alpha", "beta"),
				"beta/uv.lock":         strings.ReplaceAll(alphaLock, "alpha", "beta"),
			})
			t.Chdir(root)

			var mu sync.Mutex
			var served []protocol.App
			var updates, revision int
			changed := make(chan struct{})
			session := func() protocol.SessionResponse {
				return protocol.SessionResponse{
					Name: "gentle-otter-482", UID: sessionUID, Apps: served, Revision: strconv.Itoa(revision),
					Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}},
				}
			}
			h.control.on(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var input struct {
					Apps    []protocol.App `json:"apps"`
					Desired struct {
						Apps []protocol.App `json:"apps"`
					} `json:"desired"`
					Revision string `json:"revision"`
				}
				ok(t, json.NewDecoder(r.Body).Decode(&input))
				switch toolName(r) {
				case protocol.ToolCreateSession:
					served = input.Apps
				case protocol.ToolUpdateSession:
					served = input.Desired.Apps
					updates++
					revision++
					close(changed)
					changed = make(chan struct{})
				case protocol.ToolGetSession:
					for input.Revision == strconv.Itoa(revision) && r.Context().Err() == nil {
						ch := changed
						mu.Unlock()
						select {
						case <-ch:
						case <-r.Context().Done():
						}
						mu.Lock()
					}
				}
				writeJSON(w, session())
			}, protocol.ToolCreateSession, protocol.ToolGetSession, protocol.ToolRenewSession, protocol.ToolUpdateSession)
			h.control.on(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, json.RawMessage(servedContract))
			}, protocol.ToolGetAppContract)
			h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, protocol.ReloadAppResult{Output: installed})
			})
			h.startSynced(t)
			testfiles.Write(t, h.run.Auth.ConfigDir, map[string]string{"config.json": `{"origin":"https://wrong.example"}`})

			_, stderr, stop := startDev(t, h.run, "alpha")
			defer func() { _ = stop() }()
			await := func(check func() bool) {
				t.Helper()
				for range 200 {
					synctest.Wait()
					if check() {
						return
					}
					time.Sleep(time.Second)
				}
				t.Fatalf("condition not met; stderr=%q", stderr.String())
			}
			await(func() bool { return strings.Contains(stderr.String(), "Watching for changes.") })
			mu.Lock()
			if len(served) != 1 || served[0].Name != "alpha" {
				mu.Unlock()
				t.Fatalf("initial served = %+v", served)
			}
			mu.Unlock()

			h.files.save(t, root, map[string]string{
				"alpha/server.json": `{"name":"io.github.acme/alpha","version":"1.0.0","description":"Alpha","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{"requires":{"beta":{}}}}}}`,
			})
			await(func() bool {
				mu.Lock()
				defer mu.Unlock()
				return updates >= 1 && len(served) == 2 &&
					slices.ContainsFunc(served, func(a protocol.App) bool { return a.Name == "alpha" }) &&
					slices.ContainsFunc(served, func(a protocol.App) bool { return a.Name == "beta" })
			})
		})
	})

	t.Run("origin-only dev session discovers newly added sibling app", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			root := must(filepath.EvalSymlinks(t.TempDir()))(t)
			h := newRunHarness(t)
			h.grantHost = "dev." + h.baseHost
			testfiles.Write(t, root, map[string]string{
				manifestFileName:       "origin: " + h.origin() + "\n",
				"alpha/server.json":    `{"name":"io.github.acme/alpha","version":"1.0.0","description":"Alpha"}`,
				"alpha/server.py":      "app = None",
				"alpha/pyproject.toml": alphaProject,
				"alpha/uv.lock":        alphaLock,
			})
			t.Chdir(root)

			var mu sync.Mutex
			var served []protocol.App
			var updates, revision int
			changed := make(chan struct{})
			session := func() protocol.SessionResponse {
				return protocol.SessionResponse{
					Name: "gentle-otter-482", UID: sessionUID, Apps: served, Revision: strconv.Itoa(revision),
					Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}},
				}
			}
			h.control.on(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var input struct {
					Apps    []protocol.App `json:"apps"`
					Desired struct {
						Apps []protocol.App `json:"apps"`
					} `json:"desired"`
					Revision string `json:"revision"`
				}
				ok(t, json.NewDecoder(r.Body).Decode(&input))
				switch toolName(r) {
				case protocol.ToolCreateSession:
					served = input.Apps
				case protocol.ToolUpdateSession:
					served = input.Desired.Apps
					updates++
					revision++
					close(changed)
					changed = make(chan struct{})
				case protocol.ToolGetSession:
					for input.Revision == strconv.Itoa(revision) && r.Context().Err() == nil {
						ch := changed
						mu.Unlock()
						select {
						case <-ch:
						case <-r.Context().Done():
						}
						mu.Lock()
					}
				}
				writeJSON(w, session())
			}, protocol.ToolCreateSession, protocol.ToolGetSession, protocol.ToolRenewSession, protocol.ToolUpdateSession)
			h.control.on(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, json.RawMessage(servedContract))
			}, protocol.ToolGetAppContract)
			h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, protocol.ReloadAppResult{Output: installed})
			})
			h.startSynced(t)

			_, stderr, stop := startDev(t, h.run)
			defer func() { _ = stop() }()
			await := func(check func() bool) {
				t.Helper()
				for range 200 {
					synctest.Wait()
					if check() {
						return
					}
					time.Sleep(time.Second)
				}
				t.Fatalf("condition not met; stderr=%q", stderr.String())
			}
			await(func() bool { return strings.Contains(stderr.String(), "Watching for changes.") })
			mu.Lock()
			if len(served) != 1 || served[0].Name != "alpha" {
				mu.Unlock()
				t.Fatalf("initial served = %+v", served)
			}
			mu.Unlock()

			h.files.save(t, root, map[string]string{
				"orders/server.json":    `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders"}`,
				"orders/server.py":      "app = None",
				"orders/pyproject.toml": strings.ReplaceAll(alphaProject, "alpha", "orders"),
				"orders/uv.lock":        strings.ReplaceAll(alphaLock, "alpha", "orders"),
			})
			await(func() bool {
				mu.Lock()
				defer mu.Unlock()
				return updates >= 1 && len(served) == 2 &&
					slices.ContainsFunc(served, func(a protocol.App) bool { return a.Name == "alpha" }) &&
					slices.ContainsFunc(served, func(a protocol.App) bool { return a.Name == "orders" })
			})
		})
	})

	t.Run("discovery watcher registers new child directory even when manifest event is pending", func(t *testing.T) {
		root := must(filepath.EvalSymlinks(t.TempDir()))(t)
		testfiles.Write(t, root, map[string]string{
			manifestFileName:    "origin: acme.holon.tools\n",
			"alpha/server.json": `{"name":"io.github.acme/alpha","version":"1.0.0","description":"Alpha"}`,
		})
		rec := &recordingWatcher{ev: make(chan fsnotify.Event, 4), errs: make(chan error)}
		out, _ := newProgressOutput(io.Discard, io.Discard, false)
		w, err := newDevWatcher(manifestSpec{
			file:      filepath.Join(root, manifestFileName),
			baseDir:   root,
			discovers: true,
		}, func() (fileWatcher, error) { return rec, nil }, out)
		ok(t, err)
		defer func() { _ = w.Close() }()

		ordersDir := filepath.Join(root, "orders")
		ok(t, os.MkdirAll(ordersDir, 0o755))
		rec.ev <- fsnotify.Event{Name: filepath.Join(root, manifestFileName), Op: fsnotify.Write}
		rec.ev <- fsnotify.Event{Name: ordersDir, Op: fsnotify.Create}

		select {
		case change := <-w.changes:
			if !change.manifest {
				t.Fatalf("expected manifest change, got %+v", change)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for change")
		}
		if !rec.has(ordersDir) {
			t.Fatalf("watcher did not register new directory %s; watched=%v", ordersDir, rec.list())
		}
	})

	t.Run("discovery watcher ignores unrelated file removal, detects new holon.yaml, and watches child dirs across root server.json removal", func(t *testing.T) {
		root := must(filepath.EvalSymlinks(t.TempDir()))(t)
		testfiles.Write(t, root, map[string]string{
			"server.json":  `{"name":"io.github.acme/rootapp","version":"1.0.0","description":"Root"}`,
			"notes":        "hello\n",
			"other/src/README": "empty\n",
		})
		rec := &recordingWatcher{ev: make(chan fsnotify.Event, 8), errs: make(chan error)}
		out, _ := newProgressOutput(io.Discard, io.Discard, false)
		w, err := newDevWatcher(manifestSpec{
			baseDir:    root,
			discovers:  true,
			discovered: []manifestApp{{App: manifest.App{Name: "rootapp", Path: root}}},
		}, func() (fileWatcher, error) { return rec, nil }, out)
		ok(t, err)
		defer func() { _ = w.Close() }()

		otherDir := filepath.Join(root, "other")
		if !rec.has(filepath.Join(otherDir, "src")) {
			t.Fatalf("watcher did not pre-register existing child directory %s; watched=%v", otherDir, rec.list())
		}

		notesPath := filepath.Join(root, "notes")
		ok(t, os.Remove(notesPath))
		rec.ev <- fsnotify.Event{Name: notesPath, Op: fsnotify.Remove}
		select {
		case change := <-w.changes:
			t.Fatalf("unrelated file removal fired unexpected change: %+v", change)
		case <-time.After(150 * time.Millisecond):
		}

		ok(t, os.Remove(filepath.Join(root, "server.json")))
		testfiles.Write(t, otherDir, map[string]string{"server.py": "", "pyproject.toml": alphaProject + "dependencies = [\"holon-sh\"]\n"})
		rec.ev <- fsnotify.Event{Name: filepath.Join(otherDir, "server.py"), Op: fsnotify.Create}
		select {
		case change := <-w.changes:
			if !change.manifest {
				t.Fatalf("expected manifest change for other/server.py, got %+v", change)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for other/server.py change")
		}

		manifestPath := filepath.Join(root, manifestFileName)
		testfiles.Write(t, root, map[string]string{manifestFileName: "origin: acme.holon.tools\n"})
		rec.ev <- fsnotify.Event{Name: manifestPath, Op: fsnotify.Create}
		select {
		case change := <-w.changes:
			if !change.manifest {
				t.Fatalf("expected manifest change for new holon.yaml, got %+v", change)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for holon.yaml creation")
		}
	})

	t.Run("manifestless dev picks up newly created holon.yaml and reverts when removed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			root := must(filepath.EvalSymlinks(t.TempDir()))(t)
			testfiles.Write(t, root, map[string]string{
				"alpha/server.json":    `{"name":"io.github.acme/alpha","version":"1.0.0","description":"Alpha"}`,
				"alpha/server.py":      "app = None",
				"alpha/pyproject.toml": alphaProject,
				"alpha/uv.lock":        alphaLock,
			})
			t.Chdir(root)

			h := newRunHarness(t)
			var mu sync.Mutex
			var served []protocol.App
			revision := 1
			changed := make(chan struct{})
			session := func() protocol.SessionResponse {
				return protocol.SessionResponse{
					Name: "gentle-otter-482", UID: sessionUID, Apps: served, Revision: strconv.Itoa(revision),
					Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}},
				}
			}
			h.control.on(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var input struct {
					Apps    []protocol.App `json:"apps"`
					Desired struct {
						Apps []protocol.App `json:"apps"`
					} `json:"desired"`
					Revision string `json:"revision"`
				}
				ok(t, json.NewDecoder(r.Body).Decode(&input))
				switch toolName(r) {
				case protocol.ToolCreateSession:
					served = input.Apps
				case protocol.ToolUpdateSession:
					served = input.Desired.Apps
					revision++
					close(changed)
					changed = make(chan struct{})
				case protocol.ToolGetSession:
					for input.Revision == strconv.Itoa(revision) && r.Context().Err() == nil {
						ch := changed
						mu.Unlock()
						select {
						case <-ch:
						case <-r.Context().Done():
						}
						mu.Lock()
					}
				}
				writeJSON(w, session())
			}, protocol.ToolCreateSession, protocol.ToolGetSession, protocol.ToolRenewSession, protocol.ToolUpdateSession)
			h.control.on(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, json.RawMessage(servedContract))
			}, protocol.ToolGetAppContract)
			h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, protocol.ReloadAppResult{Output: installed})
			})
			h.startSynced(t)

			_, stderr, stop := startDev(t, h.run)
			defer func() { _ = stop() }()
			await := func(check func() bool) {
				t.Helper()
				for range 200 {
					synctest.Wait()
					if check() {
						return
					}
					time.Sleep(time.Second)
				}
				t.Fatalf("condition not met; stderr=%q", stderr.String())
			}
			await(func() bool { return strings.Contains(stderr.String(), "Watching for changes.") })

			h.files.save(t, root, map[string]string{
				manifestFileName: "apps:\n  - name: renamed\n    path: alpha\n",
			})
			await(func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(served) == 1 && served[0].Name == "renamed"
			})

			ok(t, os.Remove(filepath.Join(root, manifestFileName)))
			h.files.mu.Lock()
			h.files.watcher <- fsnotify.Event{Name: filepath.Join(root, manifestFileName), Op: fsnotify.Remove}
			h.files.mu.Unlock()
			await(func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(served) == 1 && served[0].Name == "alpha"
			})
		})
	})

	t.Run("renaming an app in holon.yaml updates child default selection and rejects explicit name", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			subdir     string
			args       []string
			wantRename bool
		}{
			{"implicit child default selection tracks rename", "alpha", nil, true},
			{"explicit app argument rejects renamed app instead of resurrecting disk dir", "", []string{"alpha"}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					root := must(filepath.EvalSymlinks(t.TempDir()))(t)
					testfiles.Write(t, root, map[string]string{
						manifestFileName:       "apps:\n  - name: alpha\n    path: alpha\n",
						"alpha/server.json":    `{"name":"io.github.acme/alpha","version":"1.0.0","description":"Alpha"}`,
						"alpha/server.py":      "app = None",
						"alpha/pyproject.toml": alphaProject,
						"alpha/uv.lock":        alphaLock,
					})
					t.Chdir(filepath.Join(root, tc.subdir))

					h := newRunHarness(t)
					var mu sync.Mutex
					var served []protocol.App
					revision := 1
					changed := make(chan struct{})
					session := func() protocol.SessionResponse {
						return protocol.SessionResponse{
							Name: "gentle-otter-482", UID: sessionUID, Apps: served, Revision: strconv.Itoa(revision),
							Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}},
						}
					}
					h.control.on(func(w http.ResponseWriter, r *http.Request) {
						mu.Lock()
						defer mu.Unlock()
						var input struct {
							Apps    []protocol.App `json:"apps"`
							Desired struct {
								Apps []protocol.App `json:"apps"`
							} `json:"desired"`
							Revision string `json:"revision"`
						}
						ok(t, json.NewDecoder(r.Body).Decode(&input))
						switch toolName(r) {
						case protocol.ToolCreateSession:
							served = input.Apps
						case protocol.ToolUpdateSession:
							served = input.Desired.Apps
							revision++
							close(changed)
							changed = make(chan struct{})
						case protocol.ToolGetSession:
							for input.Revision == strconv.Itoa(revision) && r.Context().Err() == nil {
								ch := changed
								mu.Unlock()
								select {
								case <-ch:
								case <-r.Context().Done():
								}
								mu.Lock()
							}
						}
						writeJSON(w, session())
					}, protocol.ToolCreateSession, protocol.ToolGetSession, protocol.ToolRenewSession, protocol.ToolUpdateSession)
					h.control.on(func(w http.ResponseWriter, _ *http.Request) {
						writeJSON(w, json.RawMessage(servedContract))
					}, protocol.ToolGetAppContract)
					h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, _ *http.Request) {
						writeJSON(w, protocol.ReloadAppResult{Output: installed})
					})
					h.startSynced(t)

					_, stderr, stop := startDev(t, h.run, tc.args...)
					defer func() { _ = stop() }()
					await := func(check func() bool) {
						t.Helper()
						for range 200 {
							synctest.Wait()
							if check() {
								return
							}
							time.Sleep(time.Second)
						}
						t.Fatalf("condition not met; stderr=%q", stderr.String())
					}
					await(func() bool { return strings.Contains(stderr.String(), "Watching for changes.") })

					h.files.save(t, root, map[string]string{
						manifestFileName: "apps:\n  - name: renamed\n    path: alpha\n",
					})
					if tc.wantRename {
						await(func() bool {
							mu.Lock()
							defer mu.Unlock()
							return len(served) == 1 && served[0].Name == "renamed"
						})
					} else {
						await(func() bool {
							return strings.Contains(stderr.String(), `unknown app "alpha"`)
						})
					}
				})
			})
		}
	})

	t.Run("app path under symlinked parent directory still hot reloads on save", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			base := must(filepath.EvalSymlinks(t.TempDir()))(t)
			shared := filepath.Join(base, "shared")
			root := filepath.Join(base, "workspace")
			testfiles.Write(t, shared, map[string]string{
				"orders/server.json":    `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders"}`,
				"orders/server.py":      "app = None",
				"orders/tools.py":       "first",
				"orders/pyproject.toml": strings.ReplaceAll(alphaProject, "alpha", "orders"),
				"orders/uv.lock":        strings.ReplaceAll(alphaLock, "alpha", "orders"),
			})
			testfiles.Write(t, root, map[string]string{
				manifestFileName: "apps:\n  - name: orders\n    path: linked/orders\n",
			})
			ok(t, os.Symlink(shared, filepath.Join(root, "linked")))
			t.Chdir(root)

			h := newRunHarness(t)
			var mu sync.Mutex
			var served []protocol.App
			reloads := 0
			session := func() protocol.SessionResponse {
				return protocol.SessionResponse{
					Name: "gentle-otter-482", UID: sessionUID, Apps: served, Revision: "1",
					Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}},
				}
			}
			h.control.on(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var input struct {
					Apps     []protocol.App `json:"apps"`
					Revision string         `json:"revision"`
				}
				ok(t, json.NewDecoder(r.Body).Decode(&input))
				switch toolName(r) {
				case protocol.ToolCreateSession:
					served = input.Apps
				case protocol.ToolGetSession:
					if input.Revision == "1" {
						mu.Unlock()
						<-r.Context().Done()
						mu.Lock()
					}
				}
				writeJSON(w, session())
			}, protocol.ToolCreateSession, protocol.ToolGetSession, protocol.ToolRenewSession)
			h.control.on(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, json.RawMessage(servedContract))
			}, protocol.ToolGetAppContract)
			h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, _ *http.Request) {
				mu.Lock()
				reloads++
				mu.Unlock()
				writeJSON(w, protocol.ReloadAppResult{Output: installed})
			})
			h.startSynced(t)

			_, stderr, stop := startDev(t, h.run)
			defer func() { _ = stop() }()
			await := func(check func() bool) {
				t.Helper()
				for range 200 {
					synctest.Wait()
					if check() {
						return
					}
					time.Sleep(time.Second)
				}
				t.Fatalf("condition not met; stderr=%q", stderr.String())
			}
			await(func() bool { return strings.Contains(stderr.String(), "Watching for changes.") })

			h.files.save(t, shared, map[string]string{"orders/tools.py": "second"})
			await(func() bool {
				mu.Lock()
				defer mu.Unlock()
				return reloads >= 2
			})
		})
	})

	t.Run("child dev adopts newly created child holon.yaml and persists effective session record", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			root := must(filepath.EvalSymlinks(t.TempDir()))(t)
			testfiles.Write(t, root, map[string]string{
				manifestFileName:        "apps:\n  - name: orders\n    path: orders\n",
				"orders/server.json":    `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders"}`,
				"orders/server.py":      "app = None",
				"orders/pyproject.toml": strings.ReplaceAll(alphaProject, "alpha", "orders"),
				"orders/uv.lock":        strings.ReplaceAll(alphaLock, "alpha", "orders"),
			})
			ordersDir := filepath.Join(root, "orders")
			t.Chdir(ordersDir)

			h := newRunHarness(t)
			var mu sync.Mutex
			var served []protocol.App
			revision := 1
			changed := make(chan struct{})
			creates, renews := 0, 0
			session := func() protocol.SessionResponse {
				return protocol.SessionResponse{
					Name: "gentle-otter-482", UID: sessionUID, Apps: served, Revision: strconv.Itoa(revision),
					Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}},
				}
			}
			h.control.on(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var input struct {
					Apps    []protocol.App `json:"apps"`
					Desired struct {
						Apps []protocol.App `json:"apps"`
					} `json:"desired"`
					Revision string `json:"revision"`
				}
				ok(t, json.NewDecoder(r.Body).Decode(&input))
				switch toolName(r) {
				case protocol.ToolCreateSession:
					creates++
					served = input.Apps
				case protocol.ToolRenewSession:
					renews++
				case protocol.ToolUpdateSession:
					served = input.Desired.Apps
					revision++
					close(changed)
					changed = make(chan struct{})
				case protocol.ToolGetSession:
					for input.Revision == strconv.Itoa(revision) && r.Context().Err() == nil {
						ch := changed
						mu.Unlock()
						select {
						case <-ch:
						case <-r.Context().Done():
						}
						mu.Lock()
					}
				}
				writeJSON(w, session())
			}, protocol.ToolCreateSession, protocol.ToolGetSession, protocol.ToolRenewSession, protocol.ToolUpdateSession)
			h.control.on(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, json.RawMessage(servedContract))
			}, protocol.ToolGetAppContract)
			h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, protocol.ReloadAppResult{Output: installed})
			})
			h.startSynced(t)

			_, stderr, stop := startDev(t, h.run)
			await := func(out *observedOutput, check func() bool) {
				t.Helper()
				for range 200 {
					synctest.Wait()
					if check() {
						return
					}
					time.Sleep(time.Second)
				}
				t.Fatalf("condition not met; stderr=%q", out.String())
			}
			await(stderr, func() bool { return strings.Contains(stderr.String(), "Watching for changes.") })

			h.files.save(t, ordersDir, map[string]string{
				manifestFileName: "apps:\n  - name: orders\n    path: .\n    mount: /custom\n",
			})
			await(stderr, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(served) == 1 && served[0].Mount == "/custom"
			})
			ok(t, stop())

			_, stderr2, stop2 := startDev(t, h.run)
			defer func() { _ = stop2(); time.Sleep(time.Second); synctest.Wait() }()
			await(stderr2, func() bool { return strings.Contains(stderr2.String(), "Watching for changes.") })
			mu.Lock()
			gotCreates, gotRenews := creates, renews
			mu.Unlock()
			if gotCreates != 1 || gotRenews < 1 {
				t.Fatalf("restart after adopting child manifest: creates=%d renews=%d, want 1 create and >=1 renew", gotCreates, gotRenews)
			}
		})
	})

	t.Run("manifestless dev adopting origin-only holon.yaml reuses session on restart", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			root := must(filepath.EvalSymlinks(t.TempDir()))(t)
			testfiles.Write(t, root, map[string]string{
				"alpha/server.json":    `{"name":"io.github.acme/alpha","version":"1.0.0","description":"Alpha"}`,
				"alpha/server.py":      "app = None",
				"alpha/pyproject.toml": alphaProject,
				"alpha/uv.lock":        alphaLock,
			})
			t.Chdir(root)

			h := newRunHarness(t)
			var mu sync.Mutex
			var served []protocol.App
			creates, renews := 0, 0
			session := func() protocol.SessionResponse {
				return protocol.SessionResponse{
					Name: "gentle-otter-482", UID: sessionUID, Apps: served, Revision: "1",
					Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}},
				}
			}
			h.control.on(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var input struct {
					Apps    []protocol.App `json:"apps"`
					Desired struct {
						Apps []protocol.App `json:"apps"`
					} `json:"desired"`
					Revision string `json:"revision"`
				}
				ok(t, json.NewDecoder(r.Body).Decode(&input))
				switch toolName(r) {
				case protocol.ToolCreateSession:
					creates++
					served = input.Apps
				case protocol.ToolRenewSession:
					renews++
				case protocol.ToolUpdateSession:
					served = input.Desired.Apps
				case protocol.ToolGetSession:
					if input.Revision == "1" {
						mu.Unlock()
						<-r.Context().Done()
						mu.Lock()
					}
				}
				writeJSON(w, session())
			}, protocol.ToolCreateSession, protocol.ToolGetSession, protocol.ToolRenewSession, protocol.ToolUpdateSession)
			h.control.on(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, json.RawMessage(servedContract))
			}, protocol.ToolGetAppContract)
			h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, protocol.ReloadAppResult{Output: installed})
			})
			h.startSynced(t)

			_, stderr, stop := startDev(t, h.run)
			await := func(out *observedOutput, check func() bool) {
				t.Helper()
				for range 200 {
					synctest.Wait()
					if check() {
						return
					}
					time.Sleep(time.Second)
				}
				t.Fatalf("condition not met; stderr=%q", out.String())
			}
			await(stderr, func() bool { return strings.Contains(stderr.String(), "Watching for changes.") })

			h.files.save(t, root, map[string]string{
				manifestFileName: "origin: " + h.origin() + "\n",
			})
			synctest.Wait()
			time.Sleep(time.Second)
			synctest.Wait()
			ok(t, stop())

			_, stderr2, stop2 := startDev(t, h.run)
			defer func() { _ = stop2(); time.Sleep(time.Second); synctest.Wait() }()
			await(stderr2, func() bool { return strings.Contains(stderr2.String(), "Watching for changes.") })
			mu.Lock()
			gotCreates, gotRenews := creates, renews
			mu.Unlock()
			if gotCreates != 1 || gotRenews < 1 {
				t.Fatalf("restart after adopting origin-only manifest: creates=%d renews=%d, want 1 create and >=1 renew", gotCreates, gotRenews)
			}
		})
	})

	t.Run("child manifest targeting another installation is rejected without deploying", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			root := must(filepath.EvalSymlinks(t.TempDir()))(t)
			h := newRunHarness(t)
			testfiles.Write(t, root, map[string]string{
				manifestFileName:        "origin: " + h.origin() + "\napps:\n  - name: orders\n    path: orders\n",
				"orders/server.json":    `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders"}`,
				"orders/server.py":      "app = None",
				"orders/pyproject.toml": strings.ReplaceAll(alphaProject, "alpha", "orders"),
				"orders/uv.lock":        strings.ReplaceAll(alphaLock, "alpha", "orders"),
				"extra/server.json":     `{"name":"io.github.acme/extra","version":"1.0.0","description":"Extra"}`,
				"extra/server.py":       "app = None",
				"extra/pyproject.toml":  strings.ReplaceAll(alphaProject, "alpha", "extra"),
				"extra/uv.lock":         strings.ReplaceAll(alphaLock, "alpha", "extra"),
			})
			ordersDir := filepath.Join(root, "orders")
			t.Chdir(ordersDir)

			var mu sync.Mutex
			var served []protocol.App
			updates := 0
			session := func() protocol.SessionResponse {
				return protocol.SessionResponse{
					Name: "gentle-otter-482", UID: sessionUID, Apps: served, Revision: "1",
					Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}},
				}
			}
			h.control.on(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var input struct {
					Apps    []protocol.App `json:"apps"`
					Desired struct {
						Apps []protocol.App `json:"apps"`
					} `json:"desired"`
					Revision string `json:"revision"`
				}
				ok(t, json.NewDecoder(r.Body).Decode(&input))
				switch toolName(r) {
				case protocol.ToolCreateSession:
					served = input.Apps
				case protocol.ToolUpdateSession:
					updates++
					served = input.Desired.Apps
				case protocol.ToolGetSession:
					if input.Revision == "1" {
						mu.Unlock()
						<-r.Context().Done()
						mu.Lock()
					}
				}
				writeJSON(w, session())
			}, protocol.ToolCreateSession, protocol.ToolGetSession, protocol.ToolRenewSession, protocol.ToolUpdateSession)
			h.control.on(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, json.RawMessage(servedContract))
			}, protocol.ToolGetAppContract)
			h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, protocol.ReloadAppResult{Output: installed})
			})
			h.startSynced(t)

			_, stderr, stop := startDev(t, h.run)
			defer func() { _ = stop(); time.Sleep(time.Second); synctest.Wait() }()
			await := func(check func() bool) {
				t.Helper()
				for range 200 {
					synctest.Wait()
					if check() {
						return
					}
					time.Sleep(time.Second)
				}
				t.Fatalf("condition not met; stderr=%q", stderr.String())
			}
			await(func() bool { return strings.Contains(stderr.String(), "Watching for changes.") })

			h.files.save(t, ordersDir, map[string]string{
				manifestFileName: "origin: team-b.holon.tools\napps:\n  - name: orders\n    path: .\n  - name: extra\n    path: ../extra\n",
			})
			await(func() bool { return strings.Contains(stderr.String(), "installation changed") && strings.Contains(stderr.String(), "restart holon dev") })
			mu.Lock()
			gotUpdates := updates
			gotServed := slices.Clone(served)
			mu.Unlock()
			if gotUpdates != 0 || len(gotServed) != 1 || gotServed[0].Name != "orders" {
				t.Fatalf("wrong-installation manifest updated session: updates=%d served=%+v", gotUpdates, gotServed)
			}
		})
	})

	t.Run("removing and restoring an ancestor manifest reloads its configuration", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			root := must(filepath.EvalSymlinks(t.TempDir()))(t)
			const rootManifest = "apps:\n  - name: orders\n    path: apps/orders\n    mount: /custom\n"
			testfiles.Write(t, root, map[string]string{
				".git/HEAD":                  "ref: refs/heads/main\n",
				manifestFileName:             rootManifest,
				"apps/orders/server.json":    `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders"}`,
				"apps/orders/server.py":      "app = None",
				"apps/orders/pyproject.toml": strings.ReplaceAll(alphaProject, "alpha", "orders"),
				"apps/orders/uv.lock":        strings.ReplaceAll(alphaLock, "alpha", "orders"),
			})
			t.Chdir(filepath.Join(root, "apps", "orders"))

			h := newRunHarness(t)
			var mu sync.Mutex
			var served []protocol.App
			revision := 1
			changed := make(chan struct{})
			session := func() protocol.SessionResponse {
				return protocol.SessionResponse{
					Name: "gentle-otter-482", UID: sessionUID, Apps: served, Revision: strconv.Itoa(revision),
					Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}},
				}
			}
			h.control.on(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var input struct {
					Apps    []protocol.App `json:"apps"`
					Desired struct {
						Apps []protocol.App `json:"apps"`
					} `json:"desired"`
					Revision string `json:"revision"`
				}
				ok(t, json.NewDecoder(r.Body).Decode(&input))
				switch toolName(r) {
				case protocol.ToolCreateSession:
					served = input.Apps
				case protocol.ToolUpdateSession:
					served = input.Desired.Apps
					revision++
					close(changed)
					changed = make(chan struct{})
				case protocol.ToolGetSession:
					for input.Revision == strconv.Itoa(revision) && r.Context().Err() == nil {
						ch := changed
						mu.Unlock()
						select {
						case <-ch:
						case <-r.Context().Done():
						}
						mu.Lock()
					}
				}
				writeJSON(w, session())
			}, protocol.ToolCreateSession, protocol.ToolGetSession, protocol.ToolRenewSession, protocol.ToolUpdateSession)
			h.control.on(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, json.RawMessage(servedContract))
			}, protocol.ToolGetAppContract)
			h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, protocol.ReloadAppResult{Output: installed})
			})
			h.startSynced(t)

			_, stderr, stop := startDev(t, h.run)
			defer func() { _ = stop(); time.Sleep(time.Second); synctest.Wait() }()
			await := func(check func() bool) {
				t.Helper()
				for range 200 {
					synctest.Wait()
					if check() {
						return
					}
					time.Sleep(time.Second)
				}
				t.Fatalf("condition not met; stderr=%q", stderr.String())
			}
			await(func() bool { return strings.Contains(stderr.String(), "Watching for changes.") })
			mu.Lock()
			if len(served) != 1 || served[0].Mount != "/custom" {
				mu.Unlock()
				t.Fatalf("initial served = %+v, want mount /custom", served)
			}
			mu.Unlock()

			ok(t, os.Remove(filepath.Join(root, manifestFileName)))
			h.files.mu.Lock()
			h.files.watcher <- fsnotify.Event{Name: filepath.Join(root, manifestFileName), Op: fsnotify.Remove}
			h.files.mu.Unlock()
			await(func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(served) == 1 && served[0].Mount == ""
			})

			h.files.save(t, root, map[string]string{manifestFileName: rootManifest})
			await(func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(served) == 1 && served[0].Mount == "/custom"
			})
		})
	})

	t.Run("watcher started at git root does not watch parent directory", func(t *testing.T) {
		parent := must(filepath.EvalSymlinks(t.TempDir()))(t)
		repo := filepath.Join(parent, "orders")
		testfiles.Write(t, repo, map[string]string{
			".git/HEAD":      "ref: refs/heads/main\n",
			manifestFileName: "apps:\n  - name: orders\n    path: .\n",
			"server.json":    `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders"}`,
		})
		rec := &recordingWatcher{ev: make(chan fsnotify.Event, 4), errs: make(chan error)}
		out, _ := newProgressOutput(io.Discard, io.Discard, false)
		w, err := newDevWatcher(manifestSpec{
			file:     filepath.Join(repo, manifestFileName),
			baseDir:  repo,
			startDir: repo,
		}, func() (fileWatcher, error) { return rec, nil }, out)
		ok(t, err)
		defer func() { _ = w.Close() }()
		if !rec.has(repo) {
			t.Fatalf("watcher did not watch git root %s; watched=%v", repo, rec.list())
		}
		if rec.has(parent) {
			t.Fatalf("watcher escaped git root to parent %s; watched=%v", parent, rec.list())
		}
	})

	t.Run("exported HOLON_ORIGIN keeps manifest reload on the overridden installation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			root := must(filepath.EvalSymlinks(t.TempDir()))(t)
			testfiles.Write(t, root, map[string]string{
				manifestFileName:       "origin: team-b.holon.tools\napps:\n  - name: alpha\n    path: alpha\n",
				"alpha/server.json":    `{"name":"io.github.acme/alpha","version":"1.0.0","description":"Alpha"}`,
				"alpha/server.py":      "app = None",
				"alpha/pyproject.toml": alphaProject,
				"alpha/uv.lock":        alphaLock,
			})
			t.Chdir(root)

			h := newRunHarness(t)
			t.Setenv("HOLON_ORIGIN", h.origin())
			var mu sync.Mutex
			var served []protocol.App
			revision := 1
			changed := make(chan struct{})
			session := func() protocol.SessionResponse {
				return protocol.SessionResponse{
					Name: "gentle-otter-482", UID: sessionUID, Apps: served, Revision: strconv.Itoa(revision),
					Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}},
				}
			}
			h.control.on(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var input struct {
					Apps    []protocol.App `json:"apps"`
					Desired struct {
						Apps []protocol.App `json:"apps"`
					} `json:"desired"`
					Revision string `json:"revision"`
				}
				ok(t, json.NewDecoder(r.Body).Decode(&input))
				switch toolName(r) {
				case protocol.ToolCreateSession:
					served = input.Apps
				case protocol.ToolUpdateSession:
					served = input.Desired.Apps
					revision++
					close(changed)
					changed = make(chan struct{})
				case protocol.ToolGetSession:
					for input.Revision == strconv.Itoa(revision) && r.Context().Err() == nil {
						ch := changed
						mu.Unlock()
						select {
						case <-ch:
						case <-r.Context().Done():
						}
						mu.Lock()
					}
				}
				writeJSON(w, session())
			}, protocol.ToolCreateSession, protocol.ToolGetSession, protocol.ToolRenewSession, protocol.ToolUpdateSession)
			h.control.on(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, json.RawMessage(servedContract))
			}, protocol.ToolGetAppContract)
			h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, protocol.ReloadAppResult{Output: installed})
			})
			h.startSynced(t)

			ctx, cancel := context.WithCancel(t.Context())
			stderr := &observedOutput{}
			done := make(chan error, 1)
			go func() {
				cmd := sharedcli.NewCommand("dev", nil, h.run.Auth.AppContracts)
				cmd.AddCommand(newCommands(h.run)...)
				cmd.SetArgs([]string{"dev"})
				cmd.SetOut(io.Discard)
				cmd.SetErr(stderr)
				done <- cmd.ExecuteContext(ctx)
			}()
			defer func() { cancel(); _ = <-done; time.Sleep(time.Second); synctest.Wait() }()

			await := func(check func() bool) {
				t.Helper()
				for range 200 {
					synctest.Wait()
					if check() {
						return
					}
					time.Sleep(time.Second)
				}
				t.Fatalf("condition not met; stderr=%q", stderr.String())
			}
			await(func() bool { return strings.Contains(stderr.String(), "Watching for changes.") })

			h.files.save(t, root, map[string]string{
				manifestFileName: "origin: team-b.holon.tools\napps:\n  - name: alpha\n    path: alpha\n    mount: /custom\n",
			})
			await(func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(served) == 1 && served[0].Mount == "/custom"
			})
		})
	})
}

type recordingWatcher struct {
	mu      sync.Mutex
	watched []string
	ev      chan fsnotify.Event
	errs    chan error
}

func (r *recordingWatcher) Add(p string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.watched = append(r.watched, p)
	return nil
}

func (r *recordingWatcher) Close() error {
	close(r.ev)
	return nil
}

func (r *recordingWatcher) events() (<-chan fsnotify.Event, <-chan error) { return r.ev, r.errs }

func (r *recordingWatcher) has(p string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.watched, p)
}

func (r *recordingWatcher) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.watched)
}
