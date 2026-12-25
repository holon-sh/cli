package installation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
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

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/holon-sh/cli/internal/testfiles"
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
	refusal, refused                              int // the status that answers syncs on a platform that takes none, and how many it answered
	outage                                        map[string]bool
	updates, creates, revision                    int
	served                                        []protocol.App
	changed                                       chan struct{}
	reads, contracts                              int
	lastRead                                      string
	reloads                                       []sentSource
	running                                       map[string]runningApp
}

// runningApp is the source an app's runtime holds.
type runningApp struct {
	source string
	files  map[string][]byte
}

// sentSource is an overlay sent to an app: its whole source, unless sync says what the overlay changes.
type sentSource struct {
	Session, App, Digest string
	body                 []byte
	sync                 *runtimecontract.Sync
}

// name is what the app's runtime calls the source once it holds it.
func (s sentSource) name() string {
	if s.sync != nil {
		return s.sync.Source
	}
	return s.Digest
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
		f := newReloadFixture(t, ready, append([]map[string]string{{
			manifestFileName: alphaManifest, "alpha/server.py": "app = None", "alpha/tools.py": "first",
			"alpha/pyproject.toml": alphaProject, "alpha/uv.lock": alphaLock,
		}}, files...)...)
		f.start()
		defer func() { _ = f.stop() }()
		if ready {
			f.watching()
		}
		fn(t, f)
	})
}

func newReloadFixture(t *testing.T, ready bool, files ...map[string]string) *reloadFixture {
	t.Helper()
	h := newRunHarness(t)
	h.grantHost = "dev." + h.baseHost
	f := &reloadFixture{t: t, root: must(filepath.EvalSymlinks(t.TempDir()))(t), harness: h, ready: ready, changed: make(chan struct{})}
	for _, some := range files {
		testfiles.Write(t, f.root, some)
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
		f.contracts++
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
		tools := string(running.files["tools.py"])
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
			f.running = map[string]runningApp{}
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
	h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/{route}", func(w http.ResponseWriter, r *http.Request) {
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
		sent := sentSource{Session: r.PathValue("id"), App: r.PathValue("app"), Digest: digest.FromBytes(body).String(), body: body}
		app, conflict := f.running[sent.App], false
		names, files := unpackOverlay(t, body)
		if r.PathValue("route") == "sync" {
			if f.refusal != 0 {
				f.refused++
				w.WriteHeader(f.refusal)
				return
			}
			sent.sync = &runtimecontract.Sync{}
			if err := protocol.DecodeJSONStrict(files[names[0]], sent.sync); err != nil || names[0] != runtimecontract.SyncFile {
				t.Errorf("a sync begins with %s: %v", names[0], err)
			}
			conflict = sent.name() != app.source && (app.source == "" || sent.sync.Base != app.source)
			delete(files, runtimecontract.SyncFile)
			for name, data := range app.files {
				if _, replaced := files[name]; !replaced && !slices.Contains(sent.sync.Removed, name) {
					files[name] = data
				}
			}
		}
		if sent.name() != "" {
			f.reloads = append(f.reloads, sent)
		}
		switch {
		case conflict:
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":{"code":"conflict","message":"the app runs another source"}}`)
			return
		case f.failNext && sent.name() != "":
			f.failNext = false
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, installFailure)
			return
		case sent.name() != app.source:
			f.running[sent.App] = runningApp{sent.name(), files}
		}
		writeJSON(w, protocol.ReloadAppResult{Output: installed})
	})
	h.start(t)
	return f
}

func (f *reloadFixture) start(args ...string) {
	f.t.Helper()
	f.dev(append([]string{"--file", filepath.Join(f.root, manifestFileName)}, args...)...)
}

func (f *reloadFixture) dev(args ...string) {
	f.t.Helper()
	var stop func() error
	f.stdout, f.stderr, stop = startDev(f.t, f.harness.run, args...)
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

func (f *reloadFixture) save(files map[string]string, line string, removed ...string) {
	f.t.Helper()
	var reads int
	f.await(time.Second, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		reads = f.reads
		return reads > 0 && f.lastRead == strconv.Itoa(f.revision)
	})
	from := len(f.stderr.String())
	f.harness.files.save(f.t, f.root, files, removed...)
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

// serving lists the session's apps, each with its mount and the hosts it reaches.
func (f *reloadFixture) serving() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var apps []string
	for _, a := range f.served {
		app := a.Name + a.Mount
		for _, e := range a.Egress {
			app += ">" + e.Host
		}
		apps = append(apps, app)
	}
	slices.Sort(apps)
	return strings.Join(apps, " ")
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

func TestDevLeavesInstalledDependenciesOut(t *testing.T) {
	sent := []string{".holon", ".holon/plan.json", "modules", "modules/index.js", "pyproject.toml", "server.py", "tools.py", "uv.lock", "web", "web/index.js"}
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{name: "of a project without ignore files", want: sent},
		{name: "of a project whose ignore files name them", files: map[string]string{"alpha/.gitignore": "node_modules\n.venv\n"}, want: append([]string{".gitignore"}, sent...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withReload(t, true, []map[string]string{{
				"alpha/.venv/lib/mcp.py": "first", "alpha/node_modules/left-pad/index.js": "first", "alpha/web/node_modules/left-pad/index.js": "first",
				"alpha/modules/index.js": "first", "alpha/web/index.js": "first",
			}, tc.files}, func(t *testing.T, f *reloadFixture) {
				started := len(f.reloadRequests())
				f.save(map[string]string{"alpha/.venv/lib/mcp.py": "second", "alpha/node_modules/left-pad/index.js": "second", "alpha/web/node_modules/left-pad/index.js": "second"}, "")
				if reloads := len(f.reloadRequests()) - started; reloads != 0 {
					t.Fatalf("changed dependencies were sent %d times", reloads)
				}
				f.save(map[string]string{"alpha/web/index.js": "second"}, "alpha ready")
				f.mu.Lock()
				defer f.mu.Unlock()
				if files := slices.Sorted(maps.Keys(f.running["alpha"].files)); len(f.reloads) != started+1 || !slices.Equal(files, tc.want) {
					t.Fatalf("after %d saves of a file alpha holds %v, want %v", len(f.reloads)-started, files, tc.want)
				}
			})
		})
	}
}

func TestDevSendsTheFilesASaveChanges(t *testing.T) {
	withReload(t, true, []map[string]string{{"alpha/notes/todo.txt": "first", "alpha/tools.py": "first"}}, func(t *testing.T, f *reloadFixture) {
		for _, step := range []struct {
			name    string
			before  func()
			files   map[string]string
			removed []string
			line    string
			sent    []string // the files of each overlay sent, those of a sync after what it removes
		}{
			{name: "a changed file", files: map[string]string{"alpha/tools.py": "second"}, line: "alpha ready", sent: []string{"[] tools.py"}},
			{name: "an unchanged file", files: map[string]string{"alpha/tools.py": "second"}},
			{name: "a new and a removed file", files: map[string]string{"alpha/notes/done.txt": "second"}, removed: []string{"alpha/notes/todo.txt"}, line: "alpha ready", sent: []string{"[notes/todo.txt] notes/done.txt"}},
			{
				name: "a file changed after the runtime restarted with an older source", files: map[string]string{"alpha/tools.py": "third"}, line: "alpha ready",
				before: func() {
					f.running["alpha"] = runningApp{source: "older", files: map[string][]byte{"tools.py": []byte("first")}}
				},
				sent: []string{"[] tools.py", ".holon .holon/plan.json notes notes/done.txt pyproject.toml server.py tools.py uv.lock"},
			},
			{name: "a file changed after the runtime was sent the whole source", files: map[string]string{"alpha/tools.py": "fourth"}, line: "alpha ready", sent: []string{"[] tools.py"}},
			{name: "a file that the app fails to start with", before: func() { f.failNext = true }, files: map[string]string{"alpha/tools.py": "fifth"}, line: "alpha failed", sent: []string{"[] tools.py"}},
			{name: "a file changed after the app failed to start", files: map[string]string{"alpha/tools.py": "sixth"}, line: "alpha ready", sent: []string{".holon .holon/plan.json notes notes/done.txt pyproject.toml server.py tools.py uv.lock"}},
		} {
			requests := f.reloadRequests()
			held := requests[len(requests)-1].name()
			if step.before != nil {
				f.lock(step.before)
			}
			f.save(step.files, step.line, step.removed...)
			var sent []string
			for _, r := range f.reloadRequests()[len(requests):] {
				files := overlayEntries(t, r.body)
				delete(files, runtimecontract.SyncFile)
				names := strings.Join(slices.Sorted(maps.Keys(files)), " ")
				if r.sync != nil {
					names = fmt.Sprint(r.sync.Removed, " ", names)
					if r.sync.Base != held {
						t.Errorf("%s: the sync changes %s, want the source sent last, %s", step.name, r.sync.Base, held)
					}
				}
				held, sent = r.name(), append(sent, names)
			}
			if !slices.Equal(sent, step.sent) {
				t.Errorf("%s: sent %q, want %q", step.name, sent, step.sent)
			}
			for name, want := range step.files {
				f.lock(func() {
					if got := f.running["alpha"].files[strings.TrimPrefix(name, "alpha/")]; step.line == "alpha ready" && string(got) != want {
						t.Errorf("%s: alpha runs with %s = %q, want %q", step.name, name, got, want)
					}
				})
			}
		}
	})
}

func TestDevSendsTheWholeSourceToAPlatformWithoutSyncs(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newReloadFixture(t, true, pythonApp("", "alpha", ""))
				f.refusal = status
				t.Chdir(f.root)
				f.dev()
				defer func() { _ = f.stop() }()
				f.watching()
				started := len(f.reloadRequests())
				for _, tools := range []string{"second", "third"} {
					f.save(map[string]string{"tools.py": tools}, "alpha ready")
				}
				f.lock(func() {
					if len(f.reloads) != started+2 || string(f.running["alpha"].files["tools.py"]) != "third" || f.refused != 1 {
						t.Fatalf("two saves sent %d sources and left alpha with %q, after %d refused syncs", len(f.reloads)-started, f.running["alpha"].files["tools.py"], f.refused)
					}
				})
			})
		})
	}
}

// pageFiles is an app's page in dir, built by holon-ui, whose installed version has a development server for it.
func pageFiles(dir string) map[string]string {
	return map[string]string{
		dir + "/package.json":                       `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-ui":"0.0.1"}}`,
		dir + "/vite.config.ts":                     "import { holon } from \"holon-ui/vite\";\nexport default { plugins: [holon()] };\n",
		dir + "/ui/index.html":                      "first",
		dir + "/node_modules/holon-ui/package.json": `{"name":"holon-ui","bin":{"holon-ui-dev":"dist/dev.js"}}`,
	}
}

func TestDevServesThePageFromItsDevelopmentServer(t *testing.T) {
	served := func(mount string) *runtimecontract.Page {
		return &runtimecontract.Page{Serve: []string{"node_modules/.bin/holon-ui-dev"}, Mount: mount, Paths: []string{"ui", "generated/holon-ui", "vite.config.ts"}}
	}
	build := []string{"npm", "run", "build"}
	compile := []string{"go", "build", "-buildvcs=false", "-trimpath", "-ldflags=-s -w", "-o", ".holon/server", "."}
	for _, tc := range []struct {
		name    string
		files   map[string]string
		removed string
		args    []string
		refusal int
		page    *runtimecontract.Page
		prepare [][]string
	}{
		{name: "at the app's name", page: served("/alpha/")},
		{name: "at the app's mount", files: map[string]string{manifestFileName: alphaManifest + "  mount: /docs\n"}, page: served("/docs/")},
		{name: "at the root", files: map[string]string{manifestFileName: alphaManifest + "  mount: /\n"}, page: served("/")},
		{
			name: "beside a server that is compiled", removed: "alpha/server.py", page: served("/alpha/"), prepare: [][]string{compile},
			files: map[string]string{
				"alpha/go.mod": "module example.com/app\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n", "alpha/server.json": serverJSON("alpha", ""),
				"alpha/server.go": "package main\n\nimport holon \"github.com/holon-sh/sdk-go\"\n\nvar app = holon.MustNewApp(holon.AppConfig{PageDir: \"dist\"})\n",
			},
		},
		{name: "but not in a session that outlives the command", args: []string{"--detach"}, prepare: [][]string{build}},
		{name: "but not on a platform without syncs", refusal: http.StatusNotFound, prepare: [][]string{build}},
		{name: "but not with a holon-ui that has none", files: map[string]string{"alpha/node_modules/holon-ui/package.json": `{"name":"holon-ui"}`}, prepare: [][]string{build}},
		{name: "but not when something else builds it", files: map[string]string{"alpha/vite.config.ts": "export default {};\n"}, prepare: [][]string{build}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newReloadFixture(t, true, map[string]string{
					manifestFileName: alphaManifest, "alpha/server.py": "import mcp\n", "alpha/tools.py": "first", "alpha/pyproject.toml": alphaProject, "alpha/uv.lock": alphaLock,
				}, pageFiles("alpha"), tc.files)
				if tc.removed != "" {
					ok(t, os.Remove(filepath.Join(f.root, tc.removed)))
				}
				f.refusal = tc.refusal
				f.start(tc.args...)
				defer func() { _ = f.stop() }()
				f.await(time.Second, func() bool { return strings.Contains(f.stderr.String(), "alpha ready") })
				f.mu.Lock()
				defer f.mu.Unlock()
				var plan runtimecontract.Plan
				ok(t, json.Unmarshal(f.running["alpha"].files[runtimecontract.PlanFile], &plan))
				if !reflect.DeepEqual(plan.Page, tc.page) || !reflect.DeepEqual(plan.Prepare, tc.prepare) {
					t.Fatalf("alpha serves its page with %+v after preparing %v, want %+v after %v; stderr=%q", plan.Page, plan.Prepare, tc.page, tc.prepare, f.stderr.String())
				}
			})
		})
	}
}

func TestDevLeavesTheServerAloneWhenOnlyThePageChanges(t *testing.T) {
	hook := map[string]string{"alpha/server.py": "import mcp\n", "alpha/hooks/pre-deploy.py": "def run():\n    pass\n"}
	withReload(t, true, []map[string]string{pageFiles("alpha"), hook}, func(t *testing.T, f *reloadFixture) {
		for _, step := range []struct {
			files map[string]string
			want  string // the files sent
			page  bool
		}{
			{files: map[string]string{"alpha/ui/index.html": "second"}, want: "ui/index.html", page: true},
			{files: map[string]string{"alpha/ui/index.html": "third", "alpha/tools.py": "second"}, want: ".holon/plan.json tools.py ui/index.html"},
			{files: map[string]string{"alpha/vite.config.ts": "import { holon } from 'holon-ui/vite';\n", "alpha/ui/main.ts": "first"}, want: "ui/main.ts vite.config.ts", page: true},
			{files: map[string]string{"alpha/uipage.py": "first"}, want: ".holon/plan.json uipage.py"},
		} {
			f.mu.Lock()
			reloads, contracts, printed := len(f.reloads), f.contracts, len(f.stderr.String())
			f.mu.Unlock()
			f.save(step.files, "alpha ready")
			f.mu.Lock()
			sent := overlayEntries(t, f.reloads[reloads].body)
			delete(sent, runtimecontract.SyncFile)
			output := f.stderr.String()[printed:]
			if files := strings.Join(slices.Sorted(maps.Keys(sent)), " "); files != step.want {
				t.Errorf("a save of %v sent %s, want %s", step.files, files, step.want)
			}
			if step.page != (f.contracts == contracts) || step.page != strings.HasPrefix(output, "alpha updating page\n") || step.page == strings.HasPrefix(output, "alpha building\n") {
				t.Errorf("after a save of %v the contract was read %d times and holon dev printed %q", step.files, f.contracts-contracts, output)
			}
			f.mu.Unlock()
		}
	})
}

func TestDevPicksUpTheSessionAnEarlierRunLeft(t *testing.T) {
	for _, tc := range []struct {
		name             string
		between          func(*testing.T, *reloadFixture)
		creates, uploads int
	}{
		{name: "a reload that fails is neither reported ready nor uploaded", creates: 1, between: func(_ *testing.T, f *reloadFixture) { f.failNext = true }},
		{name: "an app that no longer runs is started", creates: 1, uploads: 1, between: func(_ *testing.T, f *reloadFixture) { f.running = map[string]runningApp{} }},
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

func TestDevSessionBelongsToItsFolder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newReloadFixture(t, true, pythonApp("folder", "orders", ""), pythonApp("copy", "orders", ""))
		ok(t, os.Symlink("folder", filepath.Join(f.root, "link")))
		for _, run := range []struct {
			dir     string
			creates int
		}{{"folder", 1}, {"link", 1}, {"copy", 2}} {
			t.Chdir(filepath.Join(f.root, run.dir))
			f.dev()
			f.watching()
			ok(t, f.stop())
			f.lock(func() {
				if f.creates != run.creates {
					t.Fatalf("%s: %d sessions created, want %d", run.dir, f.creates, run.creates)
				}
			})
		}
	})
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
		if before, after := resume("first"); len(after) != 1 || after[0].name() != before[len(before)-1].name() {
			t.Fatalf("a source changed only in its group's and others' permissions was sent %d times, not as it runs", len(after))
		}
		runs := func(tools string) {
			t.Helper()
			resume(tools)
			f.mu.Lock()
			running := f.running["alpha"].files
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
		recorded := func() (tagged ocispec.Manifest, files map[string][]byte) {
			if json.Unmarshal(f.item("manifests/"+sessionUID), &tagged) == nil && len(tagged.Layers) == 1 {
				files = overlayEntries(t, f.item("blobs/"+tagged.Layers[0].Digest.String()))
			}
			return tagged, files
		}
		f.await(0, func() bool { _, files := recorded(); return string(files["tools.py"]) == "second" })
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
		f.mu.Lock()
		running := f.running["alpha"].files
		f.mu.Unlock()
		if tagged, files := recorded(); tagged.ArtifactType != runtimecontract.OverlayMediaType || !maps.EqualFunc(files, running, bytes.Equal) {
			t.Fatalf("the session's tag names %+v with %v, want the source that runs", tagged, slices.Sorted(maps.Keys(files)))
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
	withReload(t, true, []map[string]string{{
		manifestFileName:         alphaManifest + "- name: catalog\n  path: ./catalog\n",
		"alpha/server.py":        "import mcp\n",
		"catalog/server.py":      "import mcp\n",
		"catalog/pyproject.toml": alphaProject,
		"catalog/uv.lock":        alphaLock,
		"catalog/server.json":    `{"name":"example.com/catalog","version":"1.0.0"}`,
	}}, func(t *testing.T, f *reloadFixture) {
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
		if stderr := f.stderr.String(); !strings.Contains(stderr, "alpha building\n") || strings.Index(stderr, "alpha ready in ") < strings.Index(stderr, "alpha building\n") {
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
	const goMod = "module example.com/app\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n"
	withReload(t, true, []map[string]string{{
		manifestFileName:      "apps:\n- name: orders\n  path: ./orders\n- name: plain\n  path: ./plain\n",
		"orders/go.mod":       goMod,
		"orders/server.json":  `{"name":"io.github.acme/orders","version":"0.1.0","description":"Orders"}`,
		"orders/package.json": `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-ui":"^0.0.1"}}`,
		"orders/server.go": `package main

import (
	"embed"

	holon "github.com/holon-sh/sdk-go"
)

//go:embed all:dist/*
var page embed.FS

var app = holon.MustNewApp(holon.AppConfig{Page: page})
`,
		"plain/go.mod":      goMod,
		"plain/server.json": `{"name":"io.github.acme/plain","version":"0.1.0","description":"Plain"}`,
		"plain/server.go":   "package main\n\nimport holon \"github.com/holon-sh/sdk-go\"\n\nvar app = holon.MustNewApp(holon.AppConfig{})\n",
	}}, func(t *testing.T, f *reloadFixture) {
		plans, stubbed, client := map[string][]runtimecontract.Plan{}, []bool{}, false
		for _, r := range f.reloadRequests() {
			files := overlayEntries(t, r.body)
			var plan runtimecontract.Plan
			ok(t, json.Unmarshal(files[runtimecontract.PlanFile], &plan))
			plan.Install.Inputs = ""
			plans[r.App] = append(plans[r.App], plan)
			if r.App == "orders" {
				_, stub := files["dist/stub"]
				stubbed, client = append(stubbed, stub), hasClient(files, "generated/holon-ui", "lookup")
			}
		}
		compile, start := []string{"go", "build", "-buildvcs=false", "-trimpath", "-ldflags=-s -w", "-o", ".holon/server", "."}, []string{".holon/server"}
		download := []string{"go", "mod", "download"}
		withPage := runtimecontract.Install{Commands: [][]string{download, {"npm", "install"}}}
		want := map[string][]runtimecontract.Plan{
			"orders": {
				{Install: withPage, Prepare: [][]string{compile}, Start: start},
				{Install: withPage, Prepare: [][]string{{"npm", "run", "build"}, compile}, Start: start},
			},
			"plain": {{Install: runtimecontract.Install{Commands: [][]string{download}}, Prepare: [][]string{compile}, Start: start}},
		}
		if !reflect.DeepEqual(plans, want) {
			t.Errorf("plans = %+v, want %+v", plans, want)
		}
		if !slices.Equal(stubbed, []bool{true, false}) || !client {
			t.Errorf("embedded page stubbed = %v, want only before its build; typed client in the last upload = %t", stubbed, client)
		}
	})
}

func TestDevReloadWithoutManifest(t *testing.T) {
	type step struct {
		files   map[string]string
		removed []string
		serving string
		line    string
	}
	const originOnly, teamB = "origin: " + testOrigin + "\n", "origin: team-b.holon.tools\n"
	apps := func(name, rest string) string { return "apps:\n  - name: " + name + "\n    path: " + rest + "\n" }
	mounted := map[string]string{manifestFileName: apps("orders", "apps/orders\n    mount: /custom")}
	for _, tc := range []struct {
		name, dir, serving string
		args               []string
		files              []map[string]string
		steps              []step
		exported, restart  bool
	}{
		{
			name: "an edited descriptor is applied", dir: "checkout-123", files: []map[string]string{pythonApp("checkout-123", "orders", "")}, serving: "linear orders",
			steps: []step{{files: map[string]string{"checkout-123/server.json": serverJSON("orders", `"egress":[{"host":"api.example.com","ports":[443]}]`)}, serving: "linear orders>api.example.com"}},
		},
		{
			name: "a sibling the app comes to require is added", args: []string{"alpha"}, serving: "alpha linear",
			files: []map[string]string{{manifestFileName: originOnly}, pythonApp("alpha", "alpha", ""), pythonApp("beta", "beta", "")},
			steps: []step{{files: map[string]string{"alpha/server.json": serverJSON("alpha", `"requires":{"beta":{}}`)}, serving: "alpha beta linear"}},
		},
		{
			name: "a folder that becomes an app is added", files: []map[string]string{{manifestFileName: originOnly, "web/README": ""}, pythonApp("alpha", "alpha", "")}, serving: "alpha linear",
			steps: []step{
				{files: pythonApp("web", "web", ""), serving: "alpha linear web"},
				{files: map[string]string{manifestFileName: originOnly + "# comment\n", "orders/README": ""}, serving: "alpha linear web"},
				{files: pythonApp("orders", "orders", ""), serving: "alpha linear orders web"},
			},
		},
		{
			name: "an app moved into a folder is found", files: []map[string]string{pythonApp("", "orders", ""), {"notes": "hello", "web/src/README": ""}}, serving: "linear orders",
			steps: []step{
				{removed: []string{"notes"}, serving: "linear orders"},
				{files: pythonApp("web", "web", ""), removed: []string{"server.json", "server.py"}, serving: "linear web"},
			},
		},
		{
			name: "a holon.yaml is adopted when created and dropped when removed", files: []map[string]string{pythonApp("alpha", "alpha", "")}, serving: "alpha linear",
			steps: []step{{files: map[string]string{manifestFileName: apps("renamed", "alpha")}, serving: "linear renamed"}, {removed: []string{manifestFileName}, serving: "alpha linear"}},
		},
		{
			name: "an app's own folder follows its new name", dir: "alpha", files: []map[string]string{{manifestFileName: apps("alpha", "alpha")}, pythonApp("alpha", "alpha", "")}, serving: "alpha linear",
			steps: []step{{files: map[string]string{manifestFileName: apps("renamed", "alpha")}, serving: "linear renamed"}},
		},
		{
			name: "an app named on the command line and then renamed is not found by its folder", args: []string{"alpha"}, files: []map[string]string{{manifestFileName: apps("alpha", "alpha")}, pythonApp("alpha", "alpha", "")}, serving: "alpha linear",
			steps: []step{{files: map[string]string{manifestFileName: apps("renamed", "alpha")}, line: `unknown app "alpha"`, serving: "alpha linear"}},
		},
		{
			name: "a holon.yaml created in the app's folder replaces the one above it", dir: "orders", files: []map[string]string{{manifestFileName: apps("orders", "orders")}, pythonApp("orders", "orders", "")}, serving: "linear orders",
			steps: []step{{files: map[string]string{"orders/" + manifestFileName: apps("orders", ".\n    mount: /custom")}, serving: "linear orders/custom"}}, restart: true,
		},
		{
			name: "a holon.yaml that only names the installation keeps the session", files: []map[string]string{pythonApp("alpha", "alpha", "")}, serving: "alpha linear",
			steps: []step{{files: map[string]string{manifestFileName: originOnly}, serving: "alpha linear"}}, restart: true,
		},
		{
			name: "a holon.yaml for another installation is refused", dir: "orders", serving: "linear orders",
			files: []map[string]string{{manifestFileName: originOnly + apps("orders", "orders")}, pythonApp("orders", "orders", ""), pythonApp("extra", "extra", "")},
			steps: []step{{files: map[string]string{"orders/" + manifestFileName: teamB + apps("orders", ".") + "  - name: extra\n    path: ../extra\n"}, line: "restart holon dev", serving: "linear orders"}},
		},
		{
			name: "a holon.yaml above the app is adopted when created, dropped when removed and adopted when restored", dir: "apps/orders", serving: "linear orders",
			files: []map[string]string{{".git/HEAD": "ref: refs/heads/main\n"}, pythonApp("apps/orders", "orders", "")},
			steps: []step{{files: mounted, serving: "linear orders/custom"}, {removed: []string{manifestFileName}, serving: "linear orders"}, {files: mounted, serving: "linear orders/custom"}},
		},
		{
			name: "an exported HOLON_ORIGIN outranks the origin in holon.yaml", exported: true, files: []map[string]string{{manifestFileName: teamB + apps("alpha", "alpha")}, pythonApp("alpha", "alpha", "")}, serving: "alpha linear",
			steps: []step{{files: map[string]string{manifestFileName: teamB + apps("alpha", "alpha\n    mount: /custom")}, serving: "alpha/custom linear"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newReloadFixture(t, true, tc.files...)
				if tc.exported {
					t.Setenv("HOLON_ORIGIN", testOrigin)
				}
				t.Chdir(filepath.Join(f.root, tc.dir))
				f.dev(tc.args...)
				defer func() { _ = f.stop(); time.Sleep(time.Second) }()
				f.watching()
				serving := func(want string) {
					t.Helper()
					f.await(time.Second, func() bool { return f.serving() == want })
				}
				serving(tc.serving)
				for _, step := range tc.steps {
					f.save(step.files, step.line, step.removed...)
					serving(step.serving)
				}
				if tc.restart {
					ok(t, f.stop())
					f.dev(tc.args...)
					f.watching()
					f.lock(func() {
						if f.creates != 1 {
							t.Fatalf("a restart created session %d", f.creates)
						}
					})
				}
			})
		})
	}

	t.Run("an app reached through a symlink is reloaded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newReloadFixture(t, true, map[string]string{"workspace/" + manifestFileName: apps("orders", "linked/orders")}, pythonApp("shared/orders", "orders", ""))
			t.Chdir(filepath.Join(f.root, "workspace"))
			ok(t, os.Symlink("../shared", "linked"))
			f.dev()
			defer func() { _ = f.stop() }()
			f.watching()
			f.save(map[string]string{"shared/orders/tools.py": "second"}, "orders ready")
		})
	})
}
