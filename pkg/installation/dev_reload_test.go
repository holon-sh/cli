package installation

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	alphaProject   = "[project]\nname = \"alpha\"\nversion = \"1\"\n"
	alphaManifest  = "apps:\n- name: alpha\n  path: ./alpha\n"
	betaApp        = "- name: beta\n  path: ./beta\n"
	alphaLock      = "version = 1\n\n[[package]]\nname = \"alpha\"\nversion = \"1\"\nsource = { virtual = \".\" }\n"
	gammaManifest  = alphaManifest + "- name: gamma\n  path: ./gamma\n"
	installed      = "added 1 package\n"
	installFailure = `{"error":{"code":"invalid_request","message":"npm install: exit status 1"},"output":"npm error 404\n\n1\n2\n3\n4\n5\n6\n7\n8\n9\nnot found\n"}`
	failureTail    = "  1\n  2\n  3\n  4\n  5\n  6\n  7\n  8\n  9\n  not found\n"
	sessionUID     = "5b0c2f1e-7d4a-4c8e-9a61-2f3b8e0d4c71"
	roundTrip      = time.Second // of each request while requested looks on
)

type reloadFixture struct {
	t                          *testing.T
	root                       string
	harness                    *runHarness
	stdout, stderr             *observedOutput
	stop                       func() error
	mu                         sync.Mutex
	ready, ambiguous, failSave bool
	puts                       []http.HandlerFunc // answer the next uploads in the registry's place
	reload                     http.HandlerFunc   // answers the next reload in the pod's place
	onReload                   func(context.Context, sentSource)
	runs                       func(sentSource) bool
	outage                     map[string]bool
	outside                    string
	updates, creates, revision int
	served                     []protocol.App
	changed                    chan struct{}
	reads, contracts           int
	lastRead, unready          string
	reloads                    []sentSource
	running                    map[string]sentSource
	requests                   []request
	saved                      time.Time     // when save last changed files
	link                       time.Duration // the round trip that each request takes
	carries                    int64         // how large an overlay a reload may bring
}

// request is one that holon dev made of the installation or its registry, so long after a save.
type request struct {
	what  string
	size  int64
	after time.Duration
}

type sentSource struct {
	Session, App string
	runtimecontract.Reload
	pushed []overlayEntry // what Source holds
	tree   map[string]overlayEntry
	files  map[string][]byte // what each path of tree holds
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
	h.grantHost = "dev." + testHost
	f := &reloadFixture{t: t, root: must(filepath.EvalSymlinks(t.TempDir()))(t), harness: h, ready: ready, changed: make(chan struct{}), carries: 45 << 10, outside: servedContract}
	for _, some := range files {
		testfiles.Write(t, f.root, some)
	}
	h.registry.onRequest = func(w http.ResponseWriter, r *http.Request) bool {
		var answer http.HandlerFunc
		f.lock(func() {
			if r.Method == http.MethodPut && len(f.puts) != 0 {
				answer, f.puts = f.puts[0], f.puts[1:]
			}
		})
		if answer != nil {
			_, _ = io.Copy(io.Discard, r.Body)
			answer(w, r)
		}
		return answer != nil
	}
	h.control.on(func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, "dev."+testHost)
		app := toolArgs(r)["app"].(string)
		f.mu.Lock()
		f.contracts++
		running, runningOK := f.running[app]
		binding := slices.ContainsFunc(f.served, func(s protocol.App) bool { return s.Name == app && s.Binding })
		inherited, outside := slices.ContainsFunc(f.served, func(s protocol.App) bool { return s.Name == app && s.Inherited }), f.outside
		f.mu.Unlock()
		if binding {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"code":"forbidden","message":"`+app+` is a binding provider and admits only the platform controller"}}`)
			return
		}
		if inherited {
			writeJSON(w, json.RawMessage(outside))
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
			condition = protocol.Condition{Type: protocol.ConditionReady, Status: "False", Reason: cmp.Or(f.unready, "Provisioning")}
		}
		return protocol.SessionResponse{
			Name: "gentle-otter-482", UID: sessionUID, Apps: f.served, Revision: strconv.Itoa(f.revision),
			Endpoints: []protocol.SessionEndpoint{{Name: "alpha"}}, Conditions: []protocol.Condition{condition}, MaxReloadOverlay: f.carries,
		}
	}
	h.control.on(func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, "dev."+testHost)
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
			f.running = map[string]sentSource{}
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
		assertOrigin(t, r, "dev."+testHost)
		request := readSourceRequest[runtimecontract.ReloadRequest](t, r)
		sent := sentSource{Session: r.PathValue("id"), App: r.PathValue("app"), Reload: request.Reload}
		if request.Overlay != nil {
			h.registry.add("holon/upload/"+sent.App, "blobs", runtimecontract.OverlayMediaType, request.Overlay)
		}
		sent.pushed = readOverlay(t, h.registry.blob(t, sent.App, sent.Source))
		if sent.Base == "" {
			sent.tree = map[string]overlayEntry{}
			for _, entry := range sent.pushed {
				sent.tree[entry.Name] = entry
			}
		} else {
			sent.tree = layOver(t, readOverlay(t, h.registry.blob(t, sent.App, sent.Base)), sent.pushed)
		}
		sent.files = map[string][]byte{}
		for name, entry := range sent.tree {
			sent.files[name] = entry.held
		}
		f.mu.Lock()
		onReload := f.onReload
		f.mu.Unlock()
		if onReload != nil {
			onReload(r.Context(), sent)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reloads = append(f.reloads, sent)
		if answer := f.reload; answer != nil {
			f.reload = nil
			answer(w, r)
			return
		}
		if f.runs != nil && !f.runs(sent) {
			failInstall(w, r)
			return
		}
		f.running[sent.App] = sent
		writeJSON(w, protocol.ReloadAppResult{Output: installed})
	})
	h.start(t)
	f.record(h.run.Auth.HTTPClient)
	f.record(h.run.RegistryHTTPClient)
	return f
}

// record notes what client is asked for, except for the reads and renewals of a session, which go on beside saves.
func (f *reloadFixture) record(client *http.Client) {
	inner := client.Transport
	client.Transport = clientutil.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		var after, link time.Duration
		f.lock(func() { after, link = time.Since(f.saved), f.link })
		if link != 0 {
			select {
			case <-time.After(link):
			case <-r.Context().Done():
			}
		}
		response, err := inner.RoundTrip(r)
		what, method := toolName(r), r.Header.Get("Mcp-Method")
		if repository, _, upload := strings.Cut(r.URL.Path, "/blobs/uploads/"); upload {
			what = r.Method + " " + path.Base(repository) + " upload"
		} else if what == "" {
			what = r.Method + " " + path.Base(r.URL.Path)
		}
		if response != nil && what != protocol.ToolGetSession && what != protocol.ToolRenewSession && method != "notifications/cancelled" {
			f.lock(func() {
				f.requests = append(f.requests, request{fmt.Sprint(what, " ", response.StatusCode), r.ContentLength, after})
			})
		}
		return response, err
	})
}

// requested returns what holon dev asks for while it does something, when each request takes a roundTrip.
func (f *reloadFixture) requested(something func()) (made []request) {
	f.lock(func() { f.requests, f.link = nil, roundTrip })
	something()
	f.lock(func() { made, f.link = slices.Clone(f.requests), 0 })
	return made
}

func (f *reloadFixture) start(args ...string) {
	f.t.Helper()
	f.dev(append([]string{"--file", filepath.Join(f.root, manifestFileName)}, args...)...)
}

func (f *reloadFixture) dev(args ...string) {
	f.t.Helper()
	ctx, cancel := context.WithCancel(f.t.Context())
	f.stdout, f.stderr = &observedOutput{}, &observedOutput{}
	done := make(chan error, 1)
	go func() {
		done <- executeCommand(ctx, append([]string{"dev"}, args...), f.stdout, f.stderr, f.harness.run)
	}()
	f.stop = sync.OnceValue(func() error { cancel(); return <-done })
}

func (f *reloadFixture) await(step time.Duration, check func() bool) {
	f.t.Helper()
	for range 400 {
		synctest.Wait()
		if check() {
			return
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
	f.lock(func() { f.saved = time.Now() })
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

func failInstall(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusBadRequest)
	_, _ = io.WriteString(w, installFailure)
}

func unconfirmed(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusServiceUnavailable)
}

func expired(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }

func stalled(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

// answers has the next reloads answered in turn, in the pod's place.
func (f *reloadFixture) answers(in ...http.HandlerFunc) {
	if f.reload = nil; len(in) > 0 {
		f.reload = func(w http.ResponseWriter, r *http.Request) { f.answers(in[1:]...); in[0](w, r) }
	}
}

func TestDevSaves(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rule, want *protocol.AppAccess
		inherited  bool
		puts       []http.HandlerFunc
		reload     []http.HandlerFunc
		saves      []map[string]string
		lines      []string
		reloads    int
	}{
		{name: "files an editor writes while saving do nothing", saves: []map[string]string{{"alpha/.tools.py.swp": "swap", "alpha/tools.py~": "first", manifestFileName: alphaManifest + "# comment\n"}, {"alpha/tools.py": "second"}}, lines: []string{"", "alpha: ready"}, reloads: 1},
		{name: "a failed reload is reported, and the source before it is sent again", reload: []http.HandlerFunc{failInstall}, saves: []map[string]string{{"alpha/tools.py": "second"}, {"alpha/tools.py": "first"}}, lines: []string{"alpha: failed", "alpha: ready"}, reloads: 2},
		{name: "a save the installation could not confirm is sent once more", reload: []http.HandlerFunc{unconfirmed}, saves: []map[string]string{{"alpha/tools.py": "second"}}, lines: []string{"alpha: ready"}, reloads: 2},
		{name: "a source whose upload grant expires is sent with a new one", puts: []http.HandlerFunc{expired}, saves: []map[string]string{{"alpha/tools.py": "second"}}, lines: []string{"alpha: ready"}, reloads: 1},
		{name: "a source whose upload stalls fails, and the next save is sent", puts: []http.HandlerFunc{stalled}, saves: []map[string]string{{"alpha/tools.py": "second"}, {"alpha/tools.py": "third"}}, lines: []string{"alpha: failed", "alpha: ready"}, reloads: 1},
		{name: "a holon.yaml change keeps the session's rule, whose tool rule for a tool the app stops listing is reported", rule: &protocol.AppAccess{Server: &protocol.AccessRule{}, Tools: map[string]protocol.AccessRule{"lookup_first": {}}}, want: &protocol.AppAccess{Server: &protocol.AccessRule{}, Tools: map[string]protocol.AccessRule{"lookup_first": {}}}, saves: []map[string]string{{manifestFileName: alphaManifest + "# comment\n"}, {"alpha/tools.py": "second"}}, lines: []string{"alpha: ready", "lookup_first"}, reloads: 1},
		{name: "a holon.yaml change sends an app the session only inherits with the sign-in default, not production's rule", rule: &protocol.AppAccess{Server: &protocol.AccessRule{}}, inherited: true, want: &protocol.AppAccess{Server: &protocol.AccessRule{OAuth: &protocol.OAuthRequirement{}}}, saves: []map[string]string{{manifestFileName: alphaManifest + "  mount: /notes\n"}}, lines: []string{"alpha: ready"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withReload(t, true, nil, func(t *testing.T, f *reloadFixture) {
				started := len(f.reloadRequests())
				var updates int
				f.update(func() {
					f.answers(tc.reload...)
					if f.puts, updates = tc.puts, f.updates; f.puts != nil {
						f.carries = 0
					}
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
				f.mu.Lock()
				defer f.mu.Unlock()
				if len(f.puts) != 0 {
					t.Fatalf("%d uploads were not made", len(f.puts))
				}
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

// pagedApp is what the app alpha has beside its server when holon-ui builds a page for it: the page, and a hook.
var pagedApp = map[string]string{
	"alpha/server.py": "import mcp\n", "alpha/hooks/pre-deploy.py": "def run():\n    pass\n", "alpha/ui/index.html": "first", "alpha/ui/old.ts": "first",
	"alpha/package.json":   `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-ui":"0.0.1"}}`,
	"alpha/vite.config.ts": "import { holon } from \"holon-ui/vite\";\n",
}

// asks lists what each of reloads (for app, or all apps when empty) asks of a pod: to run the hook, and to build the page or serve it at a mount.
func asks(reloads []sentSource, app string) string {
	var all []string
	for _, r := range reloads {
		if app != "" && r.App != app {
			continue
		}
		var steps []string
		if r.Hook {
			steps = append(steps, "hook")
		}
		if r.Page {
			steps = append(steps, "page"+r.Mount)
		}
		all = append(all, "["+strings.Join(steps, " ")+"]")
	}
	return strings.Join(all, " ")
}

func TestDevHasThePodServeThePage(t *testing.T) {
	const manifest, tools, config = manifestFileName, "alpha/tools.py", "alpha/vite.config.ts"
	for _, tc := range []struct {
		name        string
		files, save map[string]string
		start, asks string
	}{
		{name: "at the app's name", start: "[hook] [page/alpha/]", save: map[string]string{tools: "second"}, asks: "[hook page/alpha/] [page/alpha/]"},
		{
			name: "at the app's mount", files: map[string]string{manifest: alphaManifest + "  mount: /docs\n"}, start: "[hook] [page/docs/]",
			save: map[string]string{manifest: alphaManifest + "  mount: /\n"}, asks: "[page/]",
		},
		{name: "but not if something else than holon-ui builds it", files: map[string]string{config: "export default {};\n"}, start: "[hook] [page]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withReload(t, true, []map[string]string{pagedApp, tc.files}, func(t *testing.T, f *reloadFixture) {
				started := f.reloadRequests()
				if got := asks(started, ""); got != tc.start || !strings.Contains(f.stdout.String(), "\nReady\n") {
					t.Fatalf("the start asked for %s, want %s; stdout=%q", got, tc.start, f.stdout.String())
				}
				if tc.save == nil {
					return
				}
				f.save(tc.save, "alpha: ready")
				sent := f.reloadRequests()[len(started):]
				if got := asks(sent, ""); got != tc.asks {
					t.Fatalf("a save of %v asked for %s, want %s; stderr=%q", tc.save, got, tc.asks, f.stderr.String())
				}
				f.lock(func() {
					if pod := f.running["alpha"]; pod.Source != sent[len(sent)-1].Source {
						t.Fatalf("after a save of %v the pod runs %q", tc.save, pod.files)
					}
				})
			})
		})
	}
}

func TestDevLeavesTheAppAloneWhenOnlyItsPageChanges(t *testing.T) {
	const updating, building = "alpha: updating page\nalpha: ready ", "alpha: building\n"
	client := func(f *reloadFixture) string {
		data, _ := os.ReadFile(filepath.Join(f.root, "alpha/generated/holon-ui/index.mjs"))
		return string(data)
	}
	withBeta := []map[string]string{{manifestFileName: alphaManifest + betaApp}, pagedApp, pythonApp("beta", "beta", "")}
	t.Run("that the pod serves", func(t *testing.T) {
		withReload(t, true, withBeta, func(t *testing.T, f *reloadFixture) {
			const page, all = "[page/alpha/]", "[hook page/alpha/]"
			for _, step := range []struct {
				files        map[string]string
				removed      []string
				asks, prints string
			}{
				{files: map[string]string{"alpha/ui/index.html": "second"}, asks: page, prints: updating},
				{files: map[string]string{"alpha/ui/index.html": "third", "alpha/tools.py": "second"}, asks: all + " " + page, prints: building},
				{files: map[string]string{"alpha/ui/main.ts": "first", "alpha/vite.config.ts": pagedApp["alpha/vite.config.ts"] + "\n"}, removed: []string{"alpha/ui/old.ts"}, asks: page, prints: updating},
				{files: map[string]string{"alpha/uipage.py": "first"}, asks: all, prints: building},
			} {
				var contracts int
				f.lock(func() { contracts = f.contracts })
				sent, printed := len(f.reloadRequests()), len(f.stderr.String())
				f.save(step.files, "alpha: ready", step.removed...)
				if got, output := asks(f.reloadRequests()[sent:], ""), f.stderr.String()[printed:]; got != step.asks || !strings.HasPrefix(output, step.prints) {
					t.Fatalf("a save of %v asked for %s, want %s, and printed %q", step.files, got, step.asks, output)
				}
				f.lock(func() {
					if read := f.contracts != contracts; read != (step.prints == building) {
						t.Fatalf("a save of %v had contracts read: %t", step.files, read)
					}
					pod := f.running["alpha"].files
					for name, content := range step.files {
						if string(pod[strings.TrimPrefix(name, "alpha/")]) != content {
							t.Fatalf("after a save of %s the pod runs %q", name, pod)
						}
					}
					if _, held := pod["ui/old.ts"]; held && step.removed != nil {
						t.Fatal("the pod still holds a page file that was removed")
					}
				})
			}
			if !strings.Contains(client(f), "lookup_second") {
				t.Fatalf("the page's client is %s", client(f))
			}
		})
	})
	t.Run("but generates types that were removed", func(t *testing.T) {
		withReload(t, true, []map[string]string{pagedApp}, func(t *testing.T, f *reloadFixture) {
			ok(t, os.RemoveAll(filepath.Join(f.root, "alpha/generated/holon-ui")))
			f.save(nil, "", "alpha/generated")
			if client(f) == "" {
				t.Fatal("the page has no client")
			}
		})
	})
}

// onDisk describes what dir holds in the way that an overlayEntry does.
func onDisk(t *testing.T, dir string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	ok(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		entry := overlayEntry{Header: &tar.Header{Mode: 0o644}}
		switch info := must(d.Info())(t); info.Mode().Type() {
		case fs.ModeDir:
			entry.Typeflag = tar.TypeDir
		case fs.ModeSymlink:
			entry.Typeflag, entry.held = tar.TypeSymlink, []byte(must(os.Readlink(p))(t))
		default:
			if entry.held = must(os.ReadFile(p))(t); info.Mode()&0o100 != 0 {
				entry.Mode = 0o755
			}
		}
		tree[must(filepath.Rel(dir, p))(t)] = entry.String()
		return nil
	}))
	return tree
}

func noise(kilobytes int) string {
	data := make([]byte, kilobytes<<10)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(data)
	return string(data)
}

func TestDevSendsOnlyWhatChanged(t *testing.T) {
	const tools = "tools.py"
	write := func(name, content string) func(*testing.T, string) {
		return func(t *testing.T, dir string) { testfiles.Write(t, dir, map[string]string{name: content}) }
	}
	remove := func(names ...string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			for _, name := range names {
				ok(t, os.RemoveAll(filepath.Join(dir, name)))
			}
		}
	}
	type save struct {
		change func(t *testing.T, dir string)
		sends  []string // the entries of its overlay; a whole one if there are none
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		saves []save
	}{
		{name: "a changed file", saves: []save{{write(tools, "second"), []string{tools}}, {write("script", "second"), []string{"script", tools}}}},
		{name: "a change that is taken back", saves: []save{{write("script", "second"), []string{"script", tools}}, {write("script", "first"), []string{tools}}}},
		{name: "a file in a new folder", saves: []save{{write("notes/today/x.md", "first"), []string{"notes", "notes/today", "notes/today/x.md", tools}}}},
		{name: "a removed file", saves: []save{{remove("docs/a.md"), []string{"docs/.wh.a.md", tools}}, {write("docs/a.md", "first"), []string{tools}}}},
		{name: "a removed folder", saves: []save{{remove("docs/deep", "script"), []string{".wh.script", "docs/.wh.deep", tools}}}},
		{name: "a folder in place of a file", saves: []save{{func(t *testing.T, dir string) { remove("script")(t, dir); write("script/run", "first")(t, dir) }, []string{"script", "script/run", tools}}}},
		{name: "a file in place of a folder", saves: []save{{func(t *testing.T, dir string) { remove("docs")(t, dir); write("docs", "first")(t, dir) }, []string{"docs", tools}}}},
		{name: "a link in place of a folder", saves: []save{{func(t *testing.T, dir string) {
			remove("docs/deep")(t, dir)
			ok(t, os.Symlink("../script", filepath.Join(dir, "docs/deep")))
		}, []string{"docs/deep", tools}}}},
		{name: "a folder in place of a link", saves: []save{{func(t *testing.T, dir string) { remove("latest")(t, dir); write("latest/a.md", "second")(t, dir) }, []string{"latest", "latest/a.md", tools}}}},
		{name: "a link that points elsewhere", saves: []save{{func(t *testing.T, dir string) {
			remove("latest")(t, dir)
			ok(t, os.Symlink("docs/deep", filepath.Join(dir, "latest")))
		}, []string{"latest", tools}}}},
		{name: "a file that becomes executable", saves: []save{{func(t *testing.T, dir string) { ok(t, os.Chmod(filepath.Join(dir, "script"), 0o700)) }, []string{"script", tools}}}},
		{name: "but not a file or folder that is named as a whiteout is", files: map[string]string{"alpha/.wh.x": "first", "alpha/.wh.y/z": "first"}, saves: []save{
			{write("script", "second"), []string{"script", tools}}, {write(".wh.x", "second"), nil}, {write("script", "third"), []string{"script", tools}},
			{write(".wh.y/z", "second"), nil}, {remove(".wh.x"), nil},
		}},
		{name: "but not when so much differs that a new whole source is worth it", files: map[string]string{"alpha/image": noise(2 << 10)}, saves: []save{
			{write("big", noise(300)), []string{"big", tools}}, {write("big", noise(600)), nil}, {write("script", "second"), []string{"script", tools}},
		}},
		{name: "and small changes however small the source is", saves: []save{{write("big", noise(30)), []string{"big", tools}}, {write("big", noise(60)), nil}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newReloadFixture(t, true, map[string]string{
					manifestFileName: alphaManifest, "alpha/docs/a.md": "first", "alpha/docs/deep/b.md": "first", "alpha/docs/deep/c/d.md": "first", "alpha/script": "first",
				}, pythonApp("alpha", "alpha", ""), tc.files)
				dir := filepath.Join(f.root, "alpha")
				ok(t, os.Symlink("docs", filepath.Join(dir, "latest")))
				f.start()
				defer func() { _ = f.stop() }()
				f.watching()
				base := f.reloadRequests()[0]
				for i, save := range tc.saves {
					save.change(t, dir)
					content := strconv.Itoa(i)
					if save.sends != nil && !slices.Contains(save.sends, tools) {
						content = "first"
					}
					f.save(map[string]string{"alpha/" + tools: content}, "alpha: ready")
					reloads := f.reloadRequests()
					sent, want := reloads[len(reloads)-1], base.Source
					if save.sends == nil {
						base, want = sent, ""
					} else {
						var sends []string
						for _, entry := range sent.pushed {
							sends = append(sends, entry.Name)
						}
						if !slices.Equal(sends, save.sends) {
							t.Errorf("save %d sent %q, want %q", i, sends, save.sends)
						}
					}
					if len(reloads) != i+2 || sent.Base != want {
						t.Errorf("after save %d there were %d reloads, the last over %q, want %q", i, len(reloads), sent.Base, want)
					}
					tree := map[string]string{}
					for name, entry := range sent.tree {
						tree[name] = entry.String()
					}
					if disk := onDisk(t, dir); !reflect.DeepEqual(tree, disk) {
						t.Errorf("after save %d the pod holds %q, want %q", i, tree, disk)
					}
				}
			})
		})
	}
}

func TestDevSendsSmallChangesWithTheReload(t *testing.T) {
	withReload(t, true, []map[string]string{{"alpha/image": noise(60)}}, func(t *testing.T, f *reloadFixture) {
		restart := func() { ok(t, f.stop()); f.start(); f.watching() }
		save := func(content string) { f.save(map[string]string{"alpha/tools.py": content}, "alpha: ready") }
		for _, step := range []struct {
			name  string
			do    func()
			asks  string
			again bool // for what the pod runs already, which it answers at once
		}{
			{name: "a run after one without a save", do: restart, asks: "POST source 200", again: true},
			{name: "a save", do: func() { save("second") }, asks: "POST source 200"},
			{name: "a run after one with a save", do: restart, asks: "POST source 200", again: true},
			{name: "a save whose base is gone", do: func() { f.answers(lost); save("third") }, asks: "POST source 404, PUT alpha upload 201, POST source 200"},
		} {
			before := f.reloadRequests()
			var asks []string
			for _, r := range f.requested(step.do) {
				if strings.HasPrefix(r.what, "PUT ") || strings.HasPrefix(r.what, "POST source") {
					asks = append(asks, r.what)
				}
			}
			again := f.reloadRequests()[len(before)].Reload == before[len(before)-1].Reload
			if got := strings.Join(asks, ", "); got != step.asks || again != step.again {
				t.Errorf("%s makes the requests %s, want %s; it asks for what runs already: %t", step.name, got, step.asks, again)
			}
		}
	})
}

func lost(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"the app's repository holds no such base"}}`)
}

func TestDevFindsOutWhetherPodsTakeABase(t *testing.T) {
	const over, again = "over/alpha/", "over/alpha/, whole/alpha/"
	t.Run("as they do, until the registry loses the base", func(t *testing.T) {
		withReload(t, true, []map[string]string{pagedApp}, func(t *testing.T, f *reloadFixture) {
			sent := 0
			sends := func() string {
				var all []string
				for _, r := range f.reloadRequests()[sent:] {
					kind := "whole"
					if r.Base != "" {
						kind = "over"
					}
					all = append(all, kind+r.Mount)
				}
				sent += len(all)
				return strings.Join(all, ", ")
			}
			if got := sends(); got != "whole, "+over {
				t.Fatalf("the start sent %s", got)
			}
			for i, save := range []struct {
				answers     []http.HandlerFunc
				line, sends string
			}{
				{nil, "alpha: ready", over},
				{[]http.HandlerFunc{failInstall}, "alpha: failed", over},
				{nil, "alpha: ready", over},
				{[]http.HandlerFunc{lost}, "alpha: ready", again},
				{nil, "alpha: ready", over},
				{[]http.HandlerFunc{lost, lost}, "alpha: failed", again},
			} {
				f.update(func() { f.answers(save.answers...) })
				f.save(map[string]string{"alpha/ui/index.html": strconv.Itoa(i)}, save.line)
				if got := sends(); got != save.sends {
					t.Fatalf("save %d sent %s, want %s", i, got, save.sends)
				}
			}
		})
	})
	t.Run("but not for a session that outlives the command", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newReloadFixture(t, true, map[string]string{manifestFileName: alphaManifest}, pythonApp("alpha", "alpha", ""), pagedApp)
			f.start("--detach")
			f.await(time.Second, func() bool { return strings.Contains(f.stdout.String(), "\nReady\n") })
			ok(t, f.stop())
			if reloads := f.reloadRequests(); asks(reloads, "") != "[hook] [page]" || reloads[0].Base != "" || reloads[1].Base != "" {
				t.Fatalf("holon dev --detach sent %+v", reloads)
			}
		})
	})
}

func TestDevSavesCostLittle(t *testing.T) {
	withReload(t, true, []map[string]string{pagedApp, {"alpha/docs/image.png": noise(1024)}}, func(t *testing.T, f *reloadFixture) {
		for _, content := range []string{"second", "third"} {
			// The base is from before the page's client was generated, so each save sends that too. It waits for the debounce
			// and then only for the reload, not for the end of the session read that it cuts short.
			made := f.requested(func() { f.save(map[string]string{"alpha/ui/index.html": content}, "alpha: ready in 1.0 s") })
			if len(made) != 1 || made[0].what != "POST source 200" || made[0].after != 50*time.Millisecond || made[0].size > 4<<10 {
				t.Errorf("a save of one short file made the requests %+v", made)
			}
		}
	})
}

func TestDevPicksUpTheSessionAnEarlierRunLeft(t *testing.T) {
	for _, tc := range []struct {
		name    string
		between func(*reloadFixture)
	}{
		{name: "a reload that fails is not reported ready", between: func(f *reloadFixture) { f.reload = failInstall }},
		{name: "an app that no longer runs is started", between: func(f *reloadFixture) { f.running = map[string]sentSource{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withReload(t, true, nil, func(t *testing.T, f *reloadFixture) {
				ok(t, f.stop())
				f.update(func() { tc.between(f) })
				sent := len(f.reloadRequests())
				f.start()
				f.watching()
				ok(t, f.stop())
				if sources := len(f.reloadRequests()) - sent; sources != 1 {
					t.Fatalf("sources sent = %d, want 1", sources)
				}
				f.lock(func() {
					if f.creates != 1 {
						t.Fatalf("creates = %d, want 1; stderr=%q", f.creates, f.stderr.String())
					}
				})
				if apps := f.serving(); apps != "alpha linear" {
					t.Fatalf("session apps = %s", apps)
				}
				failed := strings.Contains(f.stderr.String(), "alpha: failed")
				if failed == strings.Contains(f.stderr.String(), "alpha: ready") || failed == strings.Contains(f.stdout.String(), "\nReady\n") {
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
		if before, after := resume("first"); len(after) != 1 || fmt.Sprint(after[0].tree) != fmt.Sprint(before[len(before)-1].tree) {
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
	withReload(t, true, []map[string]string{pythonApp("beta", "beta", "")}, func(t *testing.T, f *reloadFixture) {
		for _, step := range []struct {
			files        map[string]string
			fail         bool
			line, served string
		}{
			{files: map[string]string{manifestFileName: alphaManifest + betaApp}, fail: true, line: "manifest: ", served: "alpha linear"},
			{files: map[string]string{"alpha/tools.py": "second"}, line: "beta: ready", served: "alpha beta linear"},
			{files: map[string]string{manifestFileName: alphaManifest, "beta/hooks/pre-deploy.py": "def run():\n    pass\n"}, line: "beta: removed", served: "alpha linear"},
			{files: map[string]string{"alpha/server.ts": "import { McpServer } from \"@modelcontextprotocol/server\";\n"}, line: "alpha: failed", served: "alpha linear"},
			{files: map[string]string{manifestFileName: alphaManifest + betaApp}, line: "beta: ready", served: "alpha beta linear"},
		} {
			f.update(func() { f.failSave = step.fail })
			f.save(step.files, step.line)
			if apps := f.serving(); apps != step.served {
				t.Fatalf("session apps = %s, want %s", apps, step.served)
			}
		}
		sent := len(f.reloadRequests())
		f.update(func() { f.served = nil })
		f.save(map[string]string{"alpha/tools.py": "third"}, "alpha: failed")
		if !strings.Contains(f.stdout.String(), "/mcp/beta") || len(f.reloadRequests()) != sent {
			t.Fatalf("sources sent to an app removed from the session = %d; stdout=%q", len(f.reloadRequests())-sent, f.stdout.String())
		}
	})
}

func TestDevLeavesInstalledDependenciesOut(t *testing.T) {
	installed := func(version string) map[string]string {
		return map[string]string{"alpha/.venv/lib/mcp.py": version, "alpha/node_modules/left-pad/index.js": version, "alpha/web/node_modules/left-pad/index.js": version}
	}
	const source = "package.json pyproject.toml server.py tools.py uv.lock web web/index.js"
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{name: "of a project without ignore files", want: source},
		{name: "of a project whose ignore files name them", files: map[string]string{"alpha/.gitignore": "node_modules\n.venv\n"}, want: ".gitignore " + source},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withReload(t, true, []map[string]string{{"alpha/package.json": `{"private":true}`, "alpha/web/index.js": "first"}, installed("first"), tc.files}, func(t *testing.T, f *reloadFixture) {
				started := len(f.reloadRequests())
				f.save(installed("second"), "")
				if sent := len(f.reloadRequests()) - started; sent != 0 {
					t.Fatalf("changed dependencies were sent %d times", sent)
				}
				f.save(map[string]string{"alpha/web/index.js": "second"}, "alpha: ready")
				if files := strings.Join(slices.Sorted(maps.Keys(f.reloadRequests()[started].files)), " "); files != tc.want {
					t.Fatalf("a save sent %s, want %s", files, tc.want)
				}
			})
		})
	}
}

func TestDevSessionLifecycle(t *testing.T) {
	withReload(t, true, []map[string]string{pythonApp("beta", "beta", ""), {manifestFileName: alphaManifest + betaApp}}, func(t *testing.T, f *reloadFixture) {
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
		if f.updates != 0 || len(requests) != 3 || req.Session != "gentle-otter-482" || req.App != "alpha" || string(req.files["tools.py"]) != "second" || strings.Count(f.stdout.String(), "Ready\n") != 1 {
			t.Fatalf("updates = %d, sources sent = %d, the last to %s %s; stdout=%q", f.updates, len(requests), req.Session, req.App, f.stdout.String())
		}
		f.mu.Unlock()
		f.harness.registry.mu.Lock()
		for name := range f.harness.registry.items {
			if strings.Contains(name, "/manifests/") {
				t.Errorf("holon dev wrote %s, but the pod alone records what a session runs", name)
			}
		}
		f.harness.registry.mu.Unlock()
		testfiles.Write(t, config, map[string]string{"config.json": `{"origin":"` + testOrigin + `"}`})
		f.update(func() { f.ambiguous = true })
		f.start("--detach")
		f.await(time.Second, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.creates == 2 })
		if err := f.stop(); err == nil {
			t.Fatalf("ambiguous creation succeeded")
		}
	})
}

// TestDevStartsAnAppOnceInANewSession is of sessions after one in which the app ran.
func TestDevStartsAnAppOnceInANewSession(t *testing.T) {
	const paged = "export default {};\n"
	for _, tc := range []struct {
		name, tools, config, asks string
		fails                     int
	}{
		{name: "that serves the same", tools: "first", asks: "[hook page/alpha/]"},
		{name: "unless it serves something else", tools: "second", asks: "[hook page/alpha/] [page/alpha/]"},
		{name: "or does not start with what it served before", tools: "second", fails: 1, asks: "[hook page/alpha/] [hook] [page/alpha/]"},
		{name: "or its page is not built with that", tools: "second", config: paged, fails: 1, asks: "[hook page] [hook] [page]"},
		{name: "or does not start at all", tools: "second", config: paged, fails: 2, asks: "[hook page] [hook]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := map[string]string{"alpha/vite.config.ts": cmp.Or(tc.config, pagedApp["alpha/vite.config.ts"])}
			withReload(t, true, []map[string]string{pagedApp, config}, func(t *testing.T, f *reloadFixture) {
				ok(t, f.stop())
				for _, record := range must(filepath.Glob(filepath.Join(f.harness.run.Auth.ConfigDir, "*", "*.dev-session")))(t) {
					ok(t, os.Remove(record))
				}
				testfiles.Write(t, f.root, map[string]string{"alpha/tools.py": tc.tools})
				f.update(func() { f.answers(slices.Repeat([]http.HandlerFunc{failInstall}, tc.fails)...) })
				before, runs := len(f.reloadRequests()), tc.fails < 2
				f.start()
				f.watching()
				reloads := f.reloadRequests()[before:]
				if got := asks(reloads, ""); got != tc.asks || hasClient(reloads[len(reloads)-1].files, "generated/holon-ui", "lookup_"+tc.tools) != runs || strings.Contains(f.stdout.String(), "\nReady\n") != runs {
					t.Fatalf("a new session asked for %s, want %s; stdout=%q stderr=%q", got, tc.asks, f.stdout.String(), f.stderr.String())
				}
			})
		})
	}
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
				manifestFileName: gammaManifest + betaApp, "beta/server.json": serverJSON("beta", `"requires":{"alpha":{}}`),
				"beta/server.ts": "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n", "beta/package.json": `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`,
				"gamma/server.json": serverJSON("gamma", `"requires":{"beta":{},"linear":{}}`),
				"gamma/server.ts":   "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n", "gamma/package.json": `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-sh":"0.0.1","holon-ui":"0.0.1"}}`,
			},
			want: send{clients: true, page: true},
		},
		{
			name: "a server starts and detaches with the clients it can read when a required app's contract cannot be read", app: "gamma", slot: "generated/holon-sh",
			files: map[string]string{
				manifestFileName: gammaManifest, "gamma/server.json": serverJSON("gamma", `"requires":{"alpha":{},"delta":{}}`),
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
						sends = append(sends, send{clients: hasClient(reload.files, tc.slot, "lookup"), page: reload.Page})
					}
				}
				_, err := os.Stat(filepath.Join(f.root, tc.app, tc.slot, "index.mjs"))
				if len(sends) == 0 || sends[0].clients != tc.want.clients || sends[len(sends)-1] != tc.want || (err == nil) != tc.want.clients || strings.Count(f.stderr.String(), tc.app+": ready") != 1 {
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
				alphaSends = append(alphaSends, reload.files)
			case "beta":
				betaSends = append(betaSends, reload.files)
			}
		}
		if len(betaSends) == 0 || !bytes.Contains(betaSends[0]["generated/holon-sh/index.mjs"], []byte(`"beta"`)) || !bytes.Contains(betaSends[0]["package.json"], []byte(`"#holon-sh"`)) {
			t.Fatalf("beta sends = %d, want generated/holon-sh own client on first send", len(betaSends))
		}
		if data, err := os.ReadFile(filepath.Join(f.root, "beta", "generated", "holon-sh", "tools", "beta", "index.d.mts")); err != nil || !bytes.Contains(data, []byte("lookup")) {
			t.Fatalf("beta local own client missing served tools: %q, %v", data, err)
		}
		if len(alphaSends) < 2 || len(alphaSends[0]["holon/apps/__init__.py"]) == 0 || alphaSends[0]["holon/apps/alpha/__init__.py"] != nil || !hasClient(alphaSends[len(alphaSends)-1], "holon/apps", "lookup") {
			t.Fatalf("alpha sends = %d, want unread holon/apps client on first send and lookup on last send", len(alphaSends))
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
		}, "caller: ready")
		before := len(f.reloadRequests())
		f.save(map[string]string{
			manifestFileName: "apps:\n- name: alpha\n  path: ./alpha-v2\n- name: caller\n  image: " + v2Image + "\n",
		}, "caller: ready")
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
		manifestFileName:         gammaManifest + "- name: catalog\n  path: ./catalog\n",
		"alpha/server.py":        "import mcp\n",
		"catalog/server.py":      "import mcp\n",
		"catalog/pyproject.toml": alphaProject,
		"catalog/uv.lock":        alphaLock,
		"catalog/server.json":    `{"name":"example.com/catalog","version":"1.0.0"}`,
	}, pythonApp("gamma", "gamma", `"requires":{"catalog":{}}`)}, func(t *testing.T, f *reloadFixture) {
		f.await(time.Second, func() bool {
			return strings.Contains(f.stderr.String(), "alpha: ready") && strings.Contains(f.stderr.String(), "catalog: failed") && strings.Contains(f.stderr.String(), "gamma: failed: it requires catalog")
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

func TestDevSyncsIndependentAppsConcurrently(t *testing.T) {
	t.Run("independent apps overlap and dependents start as soon as their dependency finishes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			files := map[string]string{
				manifestFileName:       gammaManifest + betaApp,
				"alpha/server.py":      "import mcp\nfrom holon.apps import apps\n",
				"alpha/tools.py":       "first",
				"alpha/pyproject.toml": alphaProject + "dependencies = [\"holon-sh\"]\n",
				"alpha/uv.lock":        alphaLock,
				"beta/server.ts":       "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n",
				"beta/package.json":    `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`,
				"beta/tools.py":        "first",
				"gamma/server.json":    serverJSON("gamma", `"requires":{"alpha":{}}`),
				"gamma/server.ts":      "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n",
				"gamma/package.json":   `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`,
				"gamma/tools.py":       "first",
			}
			f := newReloadFixture(t, true, files)
			type barrier struct {
				betaStarted, gammaStarted chan struct{}
				betaOnce, gammaOnce       sync.Once
				alphaSeen                 int
				wantTool                  string
			}
			var mu sync.Mutex
			var state *barrier
			arm := func(tool string) {
				mu.Lock()
				state = &barrier{betaStarted: make(chan struct{}), gammaStarted: make(chan struct{}), wantTool: tool}
				mu.Unlock()
			}
			arm("lookup_first")
			waitFor := func(ctx context.Context, ch <-chan struct{}, msg string) {
				select {
				case <-ch:
				case <-ctx.Done():
				case <-time.After(10 * time.Second):
					t.Error(msg)
				}
			}
			f.onReload = func(ctx context.Context, s sentSource) {
				mu.Lock()
				b := state
				if s.App == "alpha" {
					b.alphaSeen++
				}
				seen := b.alphaSeen
				mu.Unlock()
				switch s.App {
				case "alpha":
					if seen == 1 {
						waitFor(ctx, b.betaStarted, "alpha did not overlap with independent app beta")
					}
				case "beta":
					b.betaOnce.Do(func() { close(b.betaStarted) })
					waitFor(ctx, b.gammaStarted, "dependent app gamma did not start while unrelated app beta was still in flight")
				case "gamma":
					f.lock(func() {
						if !hasClient(f.running["alpha"].files, "holon/apps", b.wantTool) {
							t.Errorf("gamma started before alpha completed with %s", b.wantTool)
						}
					})
					if !hasClient(s.files, "generated/holon-sh", b.wantTool) {
						t.Errorf("gamma reload lacked alpha's generated client for %s", b.wantTool)
					}
					b.gammaOnce.Do(func() { close(b.gammaStarted) })
				}
			}
			f.start()
			defer func() { _ = f.stop() }()
			f.watching()
			if !strings.Contains(f.stdout.String(), "\nReady\n") || strings.Contains(f.stderr.String(), "failed") {
				t.Fatalf("startup failed: stdout=%q stderr=%q", f.stdout.String(), f.stderr.String())
			}
			arm("lookup_second")
			f.save(map[string]string{"alpha/tools.py": "second", "beta/tools.py": "second"}, "gamma: ready")
			if strings.Contains(f.stderr.String(), "failed") {
				t.Fatalf("concurrent save failed: stderr=%q", f.stderr.String())
			}
		})
	})

	t.Run("apps sharing a source directory serialize while an unrelated app overlaps", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			files := map[string]string{
				manifestFileName:      "apps:\n- name: alpha\n  path: ./shared\n- name: beta\n  path: ./shared\n- name: gamma\n  path: ./gamma\n",
				"shared/server.ts":    "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n",
				"shared/package.json": `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`,
				"shared/tools.py":     "first",
				"gamma/server.ts":     "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n",
				"gamma/package.json":  `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`,
				"gamma/tools.py":      "first",
			}
			f := newReloadFixture(t, true, files)
			sharedStarted, gammaStarted := make(chan struct{}), make(chan struct{})
			var sharedOnce, gammaOnce sync.Once
			var mu sync.Mutex
			sharedInFlight := 0
			f.onReload = func(ctx context.Context, s sentSource) {
				if s.App == "gamma" {
					select {
					case <-sharedStarted:
					case <-ctx.Done():
					case <-time.After(10 * time.Second):
						t.Error("gamma did not overlap with shared-directory app")
					}
					select {
					case <-time.After(roundTrip):
					case <-ctx.Done():
					}
					gammaOnce.Do(func() { close(gammaStarted) })
					return
				}
				mu.Lock()
				sharedInFlight++
				if sharedInFlight > 1 {
					t.Errorf("apps sharing a source directory overlapped (%d in flight)", sharedInFlight)
				}
				mu.Unlock()
				sharedOnce.Do(func() { close(sharedStarted) })
				select {
				case <-gammaStarted:
				case <-ctx.Done():
				case <-time.After(10 * time.Second):
					t.Error("unrelated app gamma did not overlap with shared-directory app")
				}
				mu.Lock()
				sharedInFlight--
				mu.Unlock()
			}
			f.start()
			defer func() { _ = f.stop() }()
			f.watching()
			if !strings.Contains(f.stdout.String(), "\nReady\n") || strings.Contains(f.stderr.String(), "failed") {
				t.Fatalf("shared-path startup failed: stdout=%q stderr=%q", f.stdout.String(), f.stderr.String())
			}
		})
	})
}

func TestDevBuildsWhatASaveCallsFor(t *testing.T) {
	type save struct {
		files map[string]string
		line  string
	}
	needs := func(app, slot, tool string) func(*reloadFixture, sentSource) bool {
		return func(_ *reloadFixture, s sentSource) bool { return s.App != app || hasClient(s.files, slot, tool) }
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		runs  func(*reloadFixture, sentSource) bool
		saves []save
		want  string

		client string
	}{
		{
			name: "an app after the one it calls", files: map[string]string{"alpha/server.json": serverJSON("alpha", `"requires":{"beta":{}}`)},
			runs:  needs("alpha", "holon/apps/beta", "lookup_second"),
			saves: []save{{map[string]string{"alpha/tools.py": "second", "beta/tools.py": "second"}, "alpha: ready"}}, want: "beta[] alpha[] alpha[]",
		},
		{
			name:  "an app again with the new types of an app outside the project, and its page with the app's own",
			files: map[string]string{"alpha/server.json": serverJSON("alpha", `"requires":{"linear":{}}`), "alpha/package.json": `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-ui":"0.0.1"}}`},
			runs: func(f *reloadFixture, s sentSource) bool {
				return needs("alpha", "holon/apps/linear", "lookup_outside")(f, s) && (!s.Page || hasClient(s.files, "generated/holon-ui", "lookup_second"))
			},
			saves: []save{{map[string]string{"alpha/tools.py": "second"}, "alpha: ready"}}, want: "alpha[page] alpha[] alpha[page] alpha[] alpha[page]",
		},
		{
			name:  "a server alone once when its page does not build",
			files: map[string]string{"alpha/hooks/pre-deploy.py": "def run():\n    pass\n", "alpha/package.json": `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-ui":"0.0.1"}}`},
			runs:  func(_ *reloadFixture, s sentSource) bool { return !s.Page },
			saves: []save{{map[string]string{"alpha/tools.py": "second"}, "alpha: failed"}, {map[string]string{"alpha/notes": "second"}, "alpha: failed"}},
			want:  "alpha[hook page] alpha[hook] alpha[page] alpha[hook page] alpha[hook]", client: "lookup_second",
		},
		{
			name: "a caller of an app that no longer builds", files: map[string]string{"beta/server.json": serverJSON("beta", `"requires":{"alpha":{}}`), "alpha/package.json": pagedApp["alpha/package.json"], "alpha/vite.config.ts": pagedApp["alpha/vite.config.ts"]},
			runs:  func(_ *reloadFixture, s sentSource) bool { return s.App != "alpha" },
			saves: []save{{map[string]string{"alpha/tools.py": "second"}, "alpha: failed"}, {map[string]string{"beta/tools.py": "second"}, "beta: ready"}}, want: "alpha[page/alpha/] beta[]",
		},
		{
			name: "a failed app again after one it uses, not after another", files: map[string]string{"alpha/server.json": serverJSON("alpha", `"bindings":["db"]`), manifestFileName: alphaManifest + betaApp + "- name: db\n  path: ./db\n", "alpha/package.json": `{"private":true,"scripts":{"build":"vite build"}}`},
			runs: func(f *reloadFixture, s sentSource) bool {
				return s.App != "alpha" || string(f.running["db"].files["tools.py"]) == "second"
			},
			saves: []save{
				{map[string]string{"alpha/tools.py": "second"}, "alpha: failed"}, {map[string]string{"beta/tools.py": "second"}, "beta: ready"},
				{map[string]string{"db/tools.py": "second"}, "alpha: ready"},
			},
			want: "alpha[page] beta[] db[] alpha[page] alpha[page]",
		},
		{
			name: "an app whose tools differ at each start only when it is saved",
			runs: func(_ *reloadFixture, s sentSource) bool {
				s.files["tools.py"] = []byte(strconv.Itoa(rand.Int()))
				return true
			},
			files: map[string]string{"alpha/package.json": `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-ui":"0.0.1"}}`},
			saves: []save{{map[string]string{"alpha/tools.py": "second"}, "alpha: ready"}, {map[string]string{"beta/tools.py": "second"}, "beta: ready"}}, want: "alpha[page] alpha[page] alpha[page] beta[]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withReload(t, true, []map[string]string{pythonApp("beta", "beta", ""), pythonApp("db", "db", `"binding":true`), {
				manifestFileName: alphaManifest + betaApp, "alpha/server.py": "import mcp\n", "alpha/pyproject.toml": alphaProject + "dependencies = [\"holon-sh\"]\n",
			}, tc.files}, func(t *testing.T, f *reloadFixture) {
				f.update(func() {
					f.outside = strings.ReplaceAll(servedContract, `"lookup"`, `"lookup_outside"`)
					f.runs = func(s sentSource) bool { return tc.runs(f, s) }
				})
				started := len(f.reloadRequests())
				for _, save := range tc.saves {
					f.save(save.files, save.line)
				}
				f.watching()
				var sent []string
				for _, s := range f.reloadRequests()[started:] {
					sent = append(sent, s.App+asks([]sentSource{s}, ""))
				}
				if got := strings.Join(sent, " "); got != tc.want {
					t.Errorf("sent %s, want %s; stderr=%q", got, tc.want, f.stderr.String())
				}
				if client, _ := os.ReadFile(filepath.Join(f.root, "alpha/generated/holon-ui/index.mjs")); !strings.Contains(string(client), tc.client) {
					t.Errorf("the project's client lacks %s: %s", tc.client, client)
				}
				if failed := strings.Contains(f.stderr.String(), "failed"); failed != strings.Contains(tc.saves[0].line, "failed") {
					t.Errorf("a failure is reported = %t; stderr=%q", failed, f.stderr.String())
				}
			})
		})
	}
}

func TestDevShowsReloadDetailsOnlyWhenVerbose(t *testing.T) {
	withReload(t, true, nil, func(t *testing.T, f *reloadFixture) {
		f.save(map[string]string{"alpha/tools.py": "second"}, "alpha: ready")
		f.update(func() { f.reload = failInstall })
		f.save(map[string]string{"alpha/tools.py": "third"}, "alpha: failed: npm install: exit status 1\n"+failureTail)
		ok(t, f.stop())
		for _, hidden := range []string{installed, "npm error 404", "Timing ", "grant-secret", "alpha starting up"} {
			if output := f.stdout.String() + f.stderr.String(); strings.Contains(output, hidden) {
				t.Fatalf("quiet dev showed %q in %q", hidden, output)
			}
		}
		testfiles.Write(t, f.root, map[string]string{manifestFileName: alphaManifest + "- name: unused\n  path: ./not-checked-out\n"})
		f.start("--verbose", "alpha", "delta=https://delta.example/mcp", "alpha")
		f.await(time.Second, func() bool {
			out := f.stderr.String()
			return strings.Contains(out, installed) && strings.Contains(out, "Timing ") && strings.Contains(f.stdout.String(), "alpha starting up")
		})
		if apps := f.serving(); apps != "alpha delta linear" || !strings.Contains(f.stdout.String(), "/mcp/delta") {
			t.Fatalf("session apps = %s; stdout=%q", apps, f.stdout.String())
		}
		f.update(func() { f.answers(failInstall, failInstall) })
		f.save(map[string]string{"alpha/tools.py": "fourth"}, "alpha: failed: npm install: exit status 1\n  npm error 404\n"+failureTail)
		ok(t, f.stop())
		f.update(func() { f.answers(failInstall) })
		f.start("--detach", "--json", "--session", "gentle-otter-482", "alpha")
		reported, _ := json.Marshal(appChange{App: "alpha", State: "failed", Reason: "npm install: exit status 1", Output: strings.TrimSpace(strings.ReplaceAll(failureTail, "\n  ", "\n"))})
		f.await(time.Second, func() bool { return strings.Contains(f.stderr.String(), string(reported)+"\n") })
	})
}

func TestDevStartupInstallsNothingOnThisMachine(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	withReload(t, false, []map[string]string{{manifestFileName: alphaManifest + "  mount: /docs\n"}}, func(t *testing.T, f *reloadFixture) {
		f.await(time.Second, func() bool { return strings.Contains(f.stdout.String(), "Session") })
		f.update(func() { f.ready = true })
		f.watching()
		if stderr := f.stderr.String(); !strings.Contains(stderr, "alpha: building\n") || strings.Index(stderr, "alpha: ready in ") < strings.Index(stderr, "alpha: building\n") {
			t.Fatalf("stderr = %q", stderr)
		}
		if strings.Count(f.stdout.String(), "Browser  https://gentle-otter-482."+testHost+"/docs/\n") != 1 || !strings.Contains(f.stdout.String(), "\nReady\n") {
			t.Fatalf("stdout = %q", f.stdout.String())
		}
		f.harness.files.save(t, f.root, map[string]string{"alpha/package.json": `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`})
		f.await(time.Second, func() bool {
			data, _ := os.ReadFile(filepath.Join(f.root, "alpha", "package.json"))
			return strings.Contains(string(data), `"#holon-sh"`)
		})
	})
}

func TestDevStartsASessionThatRecovers(t *testing.T) {
	withReload(t, false, nil, func(t *testing.T, f *reloadFixture) {
		f.await(time.Second, func() bool { return strings.Contains(f.stdout.String(), "Session") })
		f.update(func() { f.unready = protocol.ReasonProgressDeadline })
		f.await(time.Second, func() bool { return strings.Contains(f.stderr.String(), "remote deployment") })
		f.update(func() { f.ready = true })
		f.await(time.Second, func() bool { return strings.Contains(f.stdout.String(), "\nReady\n") })
	})
}

func TestDevPreDeployHookAndBindings(t *testing.T) {
	files := map[string]string{
		manifestFileName:            gammaManifest + "- name: db\n  path: ./db\n",
		"alpha/server.py":           "import mcp\n",
		"alpha/server.json":         serverJSON("alpha", `"bindings":["db"]`),
		"alpha/package.json":        `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-ui":"0.0.1"}}`,
		"alpha/hooks/pre-deploy.py": "def run():\n    pass\n",
		"gamma/server.json":         serverJSON("gamma", `"requires":{"alpha":{}}`),
		"gamma/server.ts":           "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n",
		"gamma/package.json":        `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`,
		"gamma/hooks/pre-deploy.ts": "export function run() {}\n",
	}
	withReload(t, true, []map[string]string{files, pythonApp("db", "db", `"binding":true`)}, func(t *testing.T, f *reloadFixture) {
		f.mu.Lock()
		alpha := f.served[slices.IndexFunc(f.served, func(a protocol.App) bool { return a.Name == "alpha" })]
		db := f.served[slices.IndexFunc(f.served, func(a protocol.App) bool { return a.Name == "db" })]
		f.mu.Unlock()
		if !slices.Equal(alpha.Bindings, []string{"db"}) || !db.Binding {
			t.Fatalf("session alpha bindings = %v, db binding = %t", alpha.Bindings, db.Binding)
		}
		startup := f.reloadRequests()
		if startup[0].App != "db" {
			t.Fatalf("binding provider db did not start before the app it provides for: reloads=%+v", startup)
		}
		if got := asks(startup, "alpha"); got != "[hook] [page]" {
			t.Fatalf("alpha startup options = %s", got)
		}
		if got := asks(startup, "gamma"); got != "[hook]" {
			t.Fatalf("gamma startup options = %s", got)
		}
		f.save(map[string]string{"alpha/tools.py": "second"}, "gamma: ready")
		after := f.reloadRequests()[len(startup):]
		if got := asks(after, "alpha"); got != "[hook page] [page]" {
			t.Fatalf("alpha reload options = %s", got)
		}
		if got := asks(after, "gamma"); got != "[hook]" {
			t.Fatalf("gamma peer-reload options = %s", got)
		}
		f.save(map[string]string{"db/tools.py": "second"}, "db: ready")
		if strings.Contains(f.stderr.String(), "MCP types") || strings.Contains(f.stderr.String(), "forbidden") {
			t.Fatalf("binding provider failed contract generation: stderr=%q", f.stderr.String())
		}
		started := len(f.reloadRequests())
		f.save(map[string]string{manifestFileName: strings.Replace(files[manifestFileName], "./alpha\n", "./alpha\n  mount: /docs\n", 1)}, "db: ready")
		if got := asks(f.reloadRequests()[started:], "db"); got != "[]" {
			t.Fatalf("db reload options after its pod may have changed = %s", got)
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

import holon "github.com/holon-sh/sdk-go"

var app = holon.NewApp(holon.AppConfig{PageDir: "dist"})
`,
		"plain/go.mod":      goMod,
		"plain/server.json": `{"name":"io.github.acme/plain","version":"0.1.0","description":"Plain"}`,
		"plain/server.go":   "package main\n\nimport holon \"github.com/holon-sh/sdk-go\"\n\nvar app = holon.NewApp(holon.AppConfig{})\n",
	}}, func(t *testing.T, f *reloadFixture) {
		asked, client := map[string][]bool{}, false
		for _, r := range f.reloadRequests() {
			asked[r.App] = append(asked[r.App], r.Page)
			if r.App == "orders" {
				client = hasClient(r.files, "generated/holon-ui", "lookup")
			}
		}
		if want := map[string][]bool{"orders": {false, true}, "plain": {false}}; !reflect.DeepEqual(asked, want) {
			t.Errorf("reloads that ask for the page = %v, want %v", asked, want)
		}
		if !client {
			t.Error("the page build lacks its typed client")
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
			f.save(map[string]string{"shared/orders/tools.py": "second"}, "orders: ready")
		})
	})
}
