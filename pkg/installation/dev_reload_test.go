package installation

import (
	"archive/tar"
	"bytes"
	"cmp"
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
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"oras.land/oras-go/v2/registry/remote"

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
	opens, puts                []http.HandlerFunc // answer the next requests to open and to fill an upload in the registry's place
	reload                     http.HandlerFunc   // answers the next reload in the pod's place
	mountless, baseless        bool               // the pods are from before reloads had a mount, or a base
	outage                     map[string]bool
	updates, creates, revision int
	served                     []protocol.App
	changed                    chan struct{}
	reads, contracts           int
	lastRead                   string
	reloads                    []sentSource
	running                    map[string]sentSource
	requests                   []request
	saved                      time.Time     // when save last changed files
	link                       time.Duration // the round trip that each request takes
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
	h.grantHost = "dev." + h.baseHost
	f := &reloadFixture{t: t, root: must(filepath.EvalSymlinks(t.TempDir()))(t), harness: h, ready: ready, changed: make(chan struct{})}
	for _, some := range files {
		testfiles.Write(t, f.root, some)
	}
	h.registry.onRequest = func(w http.ResponseWriter, r *http.Request) bool {
		var answer http.HandlerFunc
		f.lock(func() {
			answers := map[string]*[]http.HandlerFunc{http.MethodPost: &f.opens, http.MethodPut: &f.puts}[r.Method]
			if answers != nil && len(*answers) != 0 {
				answer, *answers = (*answers)[0], (*answers)[1:]
			}
		})
		if answer != nil {
			_, _ = io.Copy(io.Discard, r.Body)
			answer(w, r)
		}
		return answer != nil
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
		assertOrigin(t, r, "dev."+h.baseHost)
		sent := sentSource{Session: r.PathValue("id"), App: r.PathValue("app"), Reload: readSourceRequest[runtimecontract.Reload](t, r)}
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
		defer f.mu.Unlock()
		f.reloads = append(f.reloads, sent)
		if answer := f.reload; answer != nil {
			f.reload = nil
			answer(w, r)
			return
		}
		if f.mountless && sent.Mount != "" || f.baseless && sent.Base != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":"invalid_request","message":"json: unknown field"}}`)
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

// requested returns what holon dev asks for while it does something, when each request takes a roundTrip. Requests that
// start together are in the order of their names.
func (f *reloadFixture) requested(something func()) (made []request) {
	f.lock(func() { f.requests, f.link = nil, roundTrip })
	something()
	f.lock(func() { made, f.link = slices.Clone(f.requests), 0 })
	slices.SortFunc(made, func(a, b request) int { return cmp.Or(cmp.Compare(a.after, b.after), strings.Compare(a.what, b.what)) })
	return made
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
	for range 400 {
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

// answers has the next reloads answered in turn, in the pod's place.
func (f *reloadFixture) answers(in ...http.HandlerFunc) {
	if f.reload = nil; len(in) > 0 {
		f.reload = func(w http.ResponseWriter, r *http.Request) { f.answers(in[1:]...); in[0](w, r) }
	}
}

func TestDevSaves(t *testing.T) {
	expired := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }
	stalled := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	for _, tc := range []struct {
		name       string
		files      map[string]string
		rule, want *protocol.AppAccess
		inherited  bool
		puts       []http.HandlerFunc
		reload     []http.HandlerFunc
		saves      []map[string]string
		lines      []string
		reloads    int
	}{
		{name: "files an editor writes while saving do nothing", saves: []map[string]string{{"alpha/.tools.py.swp": "swap", "alpha/tools.py~": "first", manifestFileName: alphaManifest + "# comment\n"}, {"alpha/tools.py": "second"}}, lines: []string{"", "alpha ready"}, reloads: 1},
		{name: "a failed reload is reported, and the source before it is sent again", reload: []http.HandlerFunc{failInstall, failInstall}, saves: []map[string]string{{"alpha/tools.py": "second"}, {"alpha/tools.py": "first"}}, lines: []string{"alpha failed", "alpha ready"}, reloads: 3},
		{name: "a save the installation could not confirm is sent once more", reload: []http.HandlerFunc{unconfirmed}, saves: []map[string]string{{"alpha/tools.py": "second"}}, lines: []string{"alpha ready"}, reloads: 2},
		{name: "a source whose upload grant expires is sent whole with a new one", puts: []http.HandlerFunc{expired, expired}, saves: []map[string]string{{"alpha/tools.py": "second"}}, lines: []string{"alpha ready"}, reloads: 1},
		{name: "a source whose upload stalls fails, and the next save is sent", puts: []http.HandlerFunc{stalled}, saves: []map[string]string{{"alpha/tools.py": "second"}, {"alpha/tools.py": "third"}}, lines: []string{"alpha failed", "alpha ready"}, reloads: 1},
		{name: "a holon.yaml change keeps the session's rule, whose tool rule for a tool the app stops listing is reported", rule: &protocol.AppAccess{Server: &protocol.AccessRule{}, Tools: map[string]protocol.AccessRule{"lookup_first": {}}}, want: &protocol.AppAccess{Server: &protocol.AccessRule{}, Tools: map[string]protocol.AccessRule{"lookup_first": {}}}, saves: []map[string]string{{manifestFileName: alphaManifest + "# comment\n"}, {"alpha/tools.py": "second"}}, lines: []string{"alpha ready", "lookup_first"}, reloads: 1},
		{name: "a holon.yaml change sends an app the session only inherits with the sign-in default, not production's rule", rule: &protocol.AppAccess{Server: &protocol.AccessRule{}}, inherited: true, want: &protocol.AppAccess{Server: &protocol.AccessRule{OAuth: &protocol.OAuthRequirement{}}}, saves: []map[string]string{{manifestFileName: alphaManifest + "  mount: /notes\n"}}, lines: []string{"alpha ready"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withReload(t, true, []map[string]string{tc.files}, func(t *testing.T, f *reloadFixture) {
				started := len(f.reloadRequests())
				var updates int
				f.update(func() {
					f.answers(tc.reload...)
					f.puts, updates = tc.puts, f.updates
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

// asks lists what each of reloads asks of a pod: to run the hook, and to build the page or serve it at a mount.
func asks(reloads []sentSource) string {
	var all []string
	for _, r := range reloads {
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
	otherPage := map[string]string{config: "export default {};\n"}
	type save struct {
		file, content string
		failures      []http.HandlerFunc
		asks          string
	}
	for _, tc := range []struct {
		name      string
		files     map[string]string
		args      []string
		mountless bool
		asks      string
		saves     []save
	}{
		{name: "at the app's name", asks: "[hook] [page/alpha/]", saves: []save{{file: tools, content: "second", asks: "[hook page/alpha/] [page/alpha/]"}}},
		{
			name: "at the app's mount", files: map[string]string{manifest: alphaManifest + "  mount: /docs\n"}, asks: "[hook] [page/docs/]",
			saves: []save{{file: manifest, content: alphaManifest + "  mount: /\n", asks: "[page/]"}},
		},
		{name: "but not in a session that outlives the command", args: []string{"--detach"}, asks: "[hook] [page]"},
		{name: "but not if something else than holon-ui builds it", files: otherPage, asks: "[hook] [page]"},
		{
			name: "but not once a pod took a save only without a mount", mountless: true, asks: "[hook] [page/alpha/] [page/alpha/] [page]",
			saves: []save{{file: tools, content: "second", asks: "[hook page] [page]"}, {file: tools, content: "third", failures: []http.HandlerFunc{failInstall}, asks: "[hook page]"}},
		},
		{
			name: "and tries a save that fails without a mount too, but only until one with a mount succeeds", files: otherPage, asks: "[hook] [page]",
			saves: []save{
				{file: config, content: pagedApp[config], failures: []http.HandlerFunc{failInstall, failInstall}, asks: "[hook page/alpha/] [hook page]"},
				{file: tools, content: "second", failures: []http.HandlerFunc{unconfirmed, unconfirmed}, asks: "[hook page/alpha/] [hook page/alpha/]"},
				{file: tools, content: "third", asks: "[hook page/alpha/] [page/alpha/]"},
				{file: tools, content: "fourth", failures: []http.HandlerFunc{failInstall}, asks: "[hook page/alpha/]"},
				{file: tools, content: "fifth", asks: "[hook page/alpha/] [page/alpha/]"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newReloadFixture(t, true, map[string]string{manifest: alphaManifest}, pythonApp("alpha", "alpha", ""), pagedApp, tc.files)
				f.mountless = tc.mountless
				f.start(tc.args...)
				defer func() { _ = f.stop() }()
				f.await(time.Second, func() bool { return strings.Contains(f.stdout.String(), "\nReady\n") })
				if got := asks(f.reloadRequests()); got != tc.asks {
					t.Fatalf("the start asked for %s, want %s", got, tc.asks)
				}
				for _, save := range tc.saves {
					line, before := "alpha ready", f.reloadRequests()
					if save.failures != nil {
						line = "alpha failed"
					}
					f.update(func() { f.answers(save.failures...) })
					f.save(map[string]string{save.file: save.content}, line)
					after := f.reloadRequests()
					if got := asks(after[len(before):]); got != save.asks {
						t.Fatalf("%s as %q asked for %s, want %s; stderr=%q", save.file, save.content, got, save.asks, f.stderr.String())
					}
					f.lock(func() {
						if pod := f.running["alpha"]; (save.failures == nil) != (pod.Source == after[len(after)-1].Source) {
							t.Fatalf("after %s as %q, for which holon dev printed %q, the pod runs %q", save.file, save.content, line, pod.files)
						}
					})
				}
			})
		})
	}
}

func TestDevLeavesTheAppAloneWhenOnlyItsPageChanges(t *testing.T) {
	const updating, building = "alpha updating page\nalpha ready ", "alpha building\n"
	client := func(f *reloadFixture) string {
		data, _ := os.ReadFile(filepath.Join(f.root, "alpha/generated/holon-ui/index.mjs"))
		return string(data)
	}
	for _, tc := range []struct {
		name      string
		mountless bool
		mount     string
	}{
		{name: "that the pod serves", mount: "/alpha/"},
		{name: "that the pod builds", mountless: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newReloadFixture(t, true, map[string]string{manifestFileName: alphaManifest + betaApp}, pythonApp("alpha", "alpha", ""), pagedApp, pythonApp("beta", "beta", ""))
				f.mountless = tc.mountless
				f.start()
				defer func() { _ = f.stop() }()
				f.watching()
				page := "[page" + tc.mount + "]"
				for _, step := range []struct {
					files        map[string]string
					removed      []string
					asks, prints string
				}{
					{files: map[string]string{"alpha/ui/index.html": "second"}, asks: page, prints: updating},
					{files: map[string]string{"alpha/ui/index.html": "third", "alpha/tools.py": "second"}, asks: "[hook page" + tc.mount + "] " + page, prints: building},
					{files: map[string]string{"alpha/ui/main.ts": "first", "alpha/vite.config.ts": pagedApp["alpha/vite.config.ts"] + "\n"}, removed: []string{"alpha/ui/old.ts"}, asks: page, prints: updating},
					{files: map[string]string{"alpha/uipage.py": "first"}, asks: "[hook page" + tc.mount + "]", prints: building},
				} {
					var contracts int
					f.lock(func() { contracts = f.contracts })
					sent, printed := len(f.reloadRequests()), len(f.stderr.String())
					f.save(step.files, "alpha ready", step.removed...)
					if got, output := asks(f.reloadRequests()[sent:]), f.stderr.String()[printed:]; got != step.asks || !strings.HasPrefix(output, step.prints) {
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
	}
	t.Run("but generates types that were removed", func(t *testing.T) {
		withReload(t, true, []map[string]string{pagedApp}, func(t *testing.T, f *reloadFixture) {
			ok(t, os.RemoveAll(filepath.Join(f.root, "alpha/generated/holon-ui")))
			f.save(nil, "", "alpha/generated")
			if client(f) == "" {
				t.Fatal("the page has no client")
			}
		})
	})
	t.Run("but generates the types that an earlier save left out of date", func(t *testing.T) {
		withReload(t, true, []map[string]string{{manifestFileName: alphaManifest + betaApp}, pagedApp, pythonApp("beta", "beta", "")}, func(t *testing.T, f *reloadFixture) {
			f.save(map[string]string{"alpha/tools.py": "second"}, "beta failed", "beta/uv.lock")
			if strings.Contains(client(f), "lookup_second") {
				t.Fatal("types were generated while an app failed")
			}
			f.save(map[string]string{"alpha/ui/index.html": "second"}, "alpha ready")
			if !strings.Contains(client(f), "lookup_second") {
				t.Fatalf("the page's client is %s", client(f))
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

func TestDevSendsOnlyWhatChanged(t *testing.T) {
	const tools = "tools.py"
	noise := func(kilobytes int) string {
		data := make([]byte, kilobytes<<10)
		_, _ = rand.NewChaCha8([32]byte{1}).Read(data)
		return string(data)
	}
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
		{name: "nothing, once everything is as it was", saves: []save{{write("script", "second"), []string{"script", tools}}, {write("script", "first"), []string{}}}},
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
		{name: "and small changes however small the source is", saves: []save{{write("big", noise(200)), []string{"big", tools}}, {write("big", noise(300)), nil}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withReload(t, true, []map[string]string{{"alpha/docs/a.md": "first", "alpha/docs/deep/b.md": "first", "alpha/docs/deep/c/d.md": "first", "alpha/script": "first"}, tc.files}, func(t *testing.T, f *reloadFixture) {
				dir := filepath.Join(f.root, "alpha")
				ok(t, os.Symlink("docs", filepath.Join(dir, "latest")))
				ok(t, f.stop())
				f.start()
				f.watching()
				base := f.reloadRequests()[1]
				if base.Base != "" {
					t.Fatal("the run began over a base")
				}
				for i, save := range tc.saves {
					save.change(t, dir)
					content := strconv.Itoa(i)
					if save.sends != nil && !slices.Contains(save.sends, tools) {
						content = "first"
					}
					f.save(map[string]string{"alpha/" + tools: content}, "alpha ready")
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
					if len(reloads) != i+3 || sent.Base != want {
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

func TestDevFindsOutWhetherPodsTakeABase(t *testing.T) {
	broken := []http.HandlerFunc{failInstall}
	lost := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"the app's repository holds no such base"}}`)
	}
	type save struct {
		failures []http.HandlerFunc
		// survives says that the app is ready in spite of the failures.
		survives bool
		sends    string
	}
	for _, tc := range []struct {
		name                string
		mountless, baseless bool
		start               string
		saves               []save
	}{
		{name: "as they do", start: "whole, over/alpha/", saves: []save{{sends: "over/alpha/"}, {failures: broken, sends: "over/alpha/"}, {sends: "over/alpha/"}}},
		{name: "as they do, until the registry loses the base", start: "whole, over/alpha/", saves: []save{
			{sends: "over/alpha/"}, {failures: []http.HandlerFunc{lost}, survives: true, sends: "over/alpha/, whole/alpha/"}, {sends: "over/alpha/"},
			{failures: []http.HandlerFunc{lost, lost}, sends: "over/alpha/, whole/alpha/"},
		}},
		{name: "as they do, but no mount", mountless: true, start: "whole, over/alpha/, whole/alpha/, whole", saves: []save{{sends: "over"}, {failures: broken, sends: "over"}}},
		{name: "as they do not", baseless: true, start: "whole, over/alpha/, whole/alpha/", saves: []save{{sends: "whole/alpha/"}, {failures: broken, sends: "whole/alpha/"}}},
		{name: "as they do not, and no mount", mountless: true, baseless: true, start: "whole, over/alpha/, whole/alpha/, whole", saves: []save{{sends: "over, whole"}, {sends: "whole"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newReloadFixture(t, true, map[string]string{manifestFileName: alphaManifest}, pythonApp("alpha", "alpha", ""), pagedApp)
				f.mountless, f.baseless = tc.mountless, tc.baseless
				f.start()
				defer func() { _ = f.stop() }()
				f.watching()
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
				if got := sends(); got != tc.start {
					t.Fatalf("the start sent %s, want %s", got, tc.start)
				}
				for i, save := range tc.saves {
					line := "alpha ready"
					if save.failures != nil && !save.survives {
						line = "alpha failed"
					}
					f.update(func() { f.answers(save.failures...) })
					f.save(map[string]string{"alpha/ui/index.html": strconv.Itoa(i)}, line)
					if got := sends(); got != save.sends {
						t.Fatalf("save %d sent %s, want %s", i, got, save.sends)
					}
				}
			})
		})
	}
	t.Run("but not for a session that outlives the command", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newReloadFixture(t, true, map[string]string{manifestFileName: alphaManifest}, pythonApp("alpha", "alpha", ""), pagedApp)
			f.start("--detach")
			f.await(time.Second, func() bool { return strings.Contains(f.stdout.String(), "\nReady\n") })
			ok(t, f.stop())
			if reloads := f.reloadRequests(); len(reloads) != 2 || reloads[0].Base != "" || reloads[1].Base != "" {
				t.Fatalf("holon dev --detach sent %+v", reloads)
			}
			f.harness.registry.mu.Lock()
			defer f.harness.registry.mu.Unlock()
			if open := len(f.harness.registry.open); open != 0 {
				t.Fatalf("holon dev --detach left %d uploads open", open)
			}
		})
	})
}

func TestDevSavesCostLittle(t *testing.T) {
	image := make([]byte, 1<<20)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(image)
	withReload(t, true, []map[string]string{pagedApp, {"alpha/docs/image.png": string(image)}}, func(t *testing.T, f *reloadFixture) {
		for _, content := range []string{"second", "third"} {
			requests := f.requested(func() { f.save(map[string]string{"alpha/ui/index.html": content}, "alpha ready in 2.0 s") })
			var made []string
			for _, r := range requests {
				// The base is from before the page's client was generated, so each save sends that too.
				if made = append(made, fmt.Sprint(r.what, " after ", r.after)); r.size > 4<<10 {
					t.Errorf("a save of one short file sent %d bytes with %s", r.size, r.what)
				}
			}
			// It waits for the debounce and then only to send the source and to have the pod take it, not for the end of the
			// session read that it cuts short. The upload that it opens is for the next save, as its own was open.
			if want := []string{"PUT alpha upload 201 after 50ms", "POST alpha upload 202 after 1.05s", "POST source 200 after 1.05s"}; !slices.Equal(made, want) {
				t.Errorf("a save made the requests %q, want %q", made, want)
			}
		}
	})
}

func TestDevRepeatsWhatItHasToOfAPush(t *testing.T) {
	const (
		signIn = "issue_upload_grant 200, POST alpha upload 401, "
		open   = "POST alpha upload 202, "
		push   = "PUT alpha upload 201, POST alpha upload 202 beside POST source 200"
	)
	refuse := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
	}
	stalled := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	elsewhere := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://elsewhere.example/v2/holon/upload/alpha/blobs/uploads/1")
		w.WriteHeader(http.StatusAccepted)
	}
	created := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://"+testRegistry+"/v2/holon/upload/alpha/blobs/sha256:abc")
		w.WriteHeader(http.StatusCreated)
	}
	type save struct {
		after       time.Duration
		opens, puts []http.HandlerFunc
		line        string
		asks        string
	}
	for _, tc := range []struct {
		name   string
		grant  func(*protocol.UploadGrant)
		tokens bool // the registry hands out tokens, as the platform's does
		saves  []save
	}{
		{name: "all, with a new grant, for each save whose grant the registry refuses", saves: []save{
			{
				puts: []http.HandlerFunc{refuse(http.StatusForbidden), refuse(http.StatusForbidden)}, line: "alpha ready",
				asks: "PUT alpha upload 403, " + open + "PUT alpha upload 403, " + signIn + open + push,
			},
			{
				puts: []http.HandlerFunc{refuse(http.StatusUnauthorized), refuse(http.StatusUnauthorized)}, line: "alpha ready",
				asks: "PUT alpha upload 401, " + open + "PUT alpha upload 401, " + signIn + open + push,
			},
			{line: "alpha ready", asks: push},
		}},
		{name: "all, with a new grant, after a save that it could not push", saves: []save{
			{
				puts: []http.HandlerFunc{refuse(http.StatusInternalServerError), refuse(http.StatusInternalServerError)}, line: "alpha failed",
				asks: "PUT alpha upload 500, " + open + "PUT alpha upload 500",
			},
			{line: "alpha ready", asks: signIn + open + push + ", get_app_contract 200"},
		}},
		{
			name:  "all, with a new grant, once its grant is about to expire",
			grant: func(g *protocol.UploadGrant) { g.ExpiresAt = time.Now().Add(10 * time.Minute).Format(time.RFC3339) },
			saves: []save{{after: 9 * time.Minute, line: "alpha ready", asks: push}, {after: 45 * time.Second, line: "alpha ready", asks: signIn + open + push}, {line: "alpha ready", asks: push}},
		},
		{
			name:  "all, with a new grant, for every save if its grants do not say when they expire",
			grant: func(g *protocol.UploadGrant) { g.ExpiresAt = "" },
			saves: []save{
				{line: "alpha ready", asks: signIn + open + "PUT alpha upload 201, POST source 200"},
				{line: "alpha ready", asks: signIn + open + "PUT alpha upload 201, POST source 200"},
			},
		},
		{name: "what sends the source, if its token expired since it opened the upload", tokens: true, saves: []save{
			{line: "alpha ready", asks: push},
			{after: tokenLife, line: "alpha ready", asks: "PUT alpha upload 401, GET token 200, " + push},
			{line: "alpha ready", asks: push},
		}},
		{name: "the upload, if the registry no longer knows the one that is open", saves: []save{
			{puts: []http.HandlerFunc{refuse(http.StatusNotFound)}, line: "alpha ready", asks: "PUT alpha upload 404, " + open + push},
			{line: "alpha ready", asks: push},
		}},
		{name: "opening the upload, if the registry opened none, has not answered yet, names another host, or does not answer 202", saves: []save{
			{opens: []http.HandlerFunc{refuse(http.StatusInternalServerError)}, line: "alpha ready", asks: "PUT alpha upload 201, POST alpha upload 500 beside POST source 200"},
			{opens: []http.HandlerFunc{nil, stalled}, line: "alpha ready", asks: open + "PUT alpha upload 201, POST source 200"},
			{opens: []http.HandlerFunc{nil, elsewhere}, line: "alpha ready", asks: open + push},
			{opens: []http.HandlerFunc{nil, created}, line: "alpha ready", asks: open + "PUT alpha upload 201, POST alpha upload 201 beside POST source 200"},
			{line: "alpha ready", asks: open + push},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newReloadFixture(t, true, map[string]string{manifestFileName: alphaManifest}, pythonApp("alpha", "alpha", ""), pagedApp)
				f.harness.onGrant = tc.grant
				if tc.tokens {
					f.harness.registry.handOutTokens()
				}
				f.start()
				defer func() { _ = f.stop() }()
				f.watching()
				for i, save := range tc.saves {
					time.Sleep(save.after)
					f.update(func() { f.opens, f.puts = save.opens, save.puts })
					var asks string
					var last time.Duration
					for _, r := range f.requested(func() { f.save(map[string]string{"alpha/ui/index.html": strconv.Itoa(i)}, save.line) }) {
						if r.after == last {
							asks += " beside "
						} else if asks != "" {
							asks += ", "
						}
						asks, last = asks+r.what, r.after
					}
					if asks != save.asks {
						t.Errorf("save %d made the requests %s, want %s", i, asks, save.asks)
					}
				}
			})
		})
	}
	t.Run("openUpload honors PlainHTTP and requires 202", func(t *testing.T) {
		repo := must(remote.NewRepository("registry.local/holon/upload/alpha"))(t)
		repo.PlainHTTP = true
		for _, tc := range []struct {
			status         int
			location, want string
		}{
			{http.StatusAccepted, "/v2/holon/upload/alpha/blobs/uploads/1", "http://registry.local/v2/holon/upload/alpha/blobs/uploads/1"},
			{http.StatusCreated, "/v2/holon/upload/alpha/blobs/sha256:abc", "<nil>"},
			{http.StatusAccepted, "https://registry.local/v2/holon/upload/alpha/blobs/uploads/1", "<nil>"},
		} {
			repo.Client = httpClient(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": {tc.location}}, Body: http.NoBody, Request: r}, nil
			})
			if got := fmt.Sprint(openUpload(t.Context(), repo)); got != tc.want {
				t.Errorf("openUpload(%d, %q) = %s, want %s", tc.status, tc.location, got, tc.want)
			}
		}
	})
	t.Run("waits for an in-flight pre-opened upload when dev stops", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newReloadFixture(t, true, map[string]string{manifestFileName: alphaManifest}, pythonApp("alpha", "alpha", ""), pagedApp)
			started, release, stopped := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			var intercept atomic.Bool
			inner := f.harness.run.RegistryHTTPClient.Transport
			f.harness.run.RegistryHTTPClient.Transport = clientutil.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/blobs/uploads/") && intercept.CompareAndSwap(true, false) {
					close(started)
					<-r.Context().Done()
					<-release
					return nil, r.Context().Err()
				}
				return inner.RoundTrip(r)
			})
			f.start()
			f.watching()
			intercept.Store(true)
			f.save(map[string]string{"alpha/ui/index.html": "second"}, "alpha ready")
			<-started
			go func() { stopped <- f.stop() }()
			synctest.Wait()
			select {
			case err := <-stopped:
				t.Fatalf("dev exited while openNext was still in flight: %v", err)
			default:
			}
			close(release)
			ok(t, <-stopped)
		})
	})
}

func TestDevPicksUpTheSessionAnEarlierRunLeft(t *testing.T) {
	for _, tc := range []struct {
		name    string
		between func(*testing.T, *reloadFixture)
		creates int
	}{
		{name: "a reload that fails is not reported ready", creates: 1, between: func(_ *testing.T, f *reloadFixture) { f.reload = failInstall }},
		{name: "an app that no longer runs is started", creates: 1, between: func(_ *testing.T, f *reloadFixture) { f.running = map[string]sentSource{} }},
		{name: "the same apps from another directory start their own session", creates: 2, between: func(t *testing.T, f *reloadFixture) {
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
				if uploads != 1 {
					t.Fatalf("uploads = %d, want 1", uploads)
				}
				f.mu.Lock()
				creates := f.creates
				f.mu.Unlock()
				if creates != tc.creates {
					t.Fatalf("creates = %d, want %d; stderr=%q", creates, tc.creates, f.stderr.String())
				}
				if apps := f.serving(); apps != "alpha linear" {
					t.Fatalf("session apps = %s", apps)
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
			{files: map[string]string{manifestFileName: alphaManifest + betaApp}, fail: true, line: "manifest ", served: "alpha linear"},
			{files: map[string]string{"alpha/tools.py": "second"}, line: "beta ready", served: "alpha beta linear"},
			{files: map[string]string{manifestFileName: alphaManifest}, line: "beta removed", served: "alpha linear"},
		} {
			f.update(func() { f.failSave = step.fail })
			f.save(step.files, step.line)
			if apps := f.serving(); apps != step.served {
				t.Fatalf("session apps = %s, want %s", apps, step.served)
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
				f.save(map[string]string{"alpha/web/index.js": "second"}, "alpha ready")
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
		if len(alphaSends) < 2 || !bytes.Contains(alphaSends[0]["holon/apps/__init__.py"], []byte("_Unread()")) || !hasClient(alphaSends[len(alphaSends)-1], "holon/apps", "lookup") {
			t.Fatalf("alpha sends = %d, want _Unread() on first send and lookup on last send", len(alphaSends))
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
		f.save(map[string]string{"alpha/tools.py": "second"}, "alpha ready")
		f.update(func() { f.reload = failInstall })
		f.save(map[string]string{"alpha/tools.py": "third"}, "alpha failed: npm install: exit status 1\n"+failureTail)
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
		"alpha/server.py":           "import mcp\n",
		"alpha/server.json":         serverJSON("alpha", `"bindings":["db"]`),
		"alpha/package.json":        `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-ui":"0.0.1"}}`,
		"alpha/hooks/pre-deploy.py": "def run():\n    pass\n",
		"gamma/server.json":         serverJSON("gamma", `"requires":{"alpha":{}}`),
		"gamma/server.ts":           "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n",
		"gamma/package.json":        `{"private":true,"dependencies":{"holon-sh":"0.0.1"}}`,
		"gamma/hooks/pre-deploy.ts": "export function run() {}\n",
	}
	type options struct{ page, hook bool }
	asked := func(reloads []sentSource, app string) (out []options) {
		for _, r := range reloads {
			if r.App == app {
				out = append(out, options{r.Page, r.Hook})
			}
		}
		return out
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
		if !slices.ContainsFunc(startup, func(r sentSource) bool { return r.App == "db" }) {
			t.Fatalf("binding provider db was not uploaded: reloads=%+v", startup)
		}
		if got := asked(startup, "alpha"); !slices.Equal(got, []options{{hook: true}, {page: true}}) {
			t.Fatalf("alpha startup options = %+v", got)
		}
		if got := asked(startup, "gamma"); !slices.Equal(got, []options{{hook: true}}) {
			t.Fatalf("gamma startup options = %+v", got)
		}
		f.save(map[string]string{"alpha/tools.py": "second"}, "gamma ready")
		after := f.reloadRequests()[len(startup):]
		if got := asked(after, "alpha"); !slices.Equal(got, []options{{page: true, hook: true}, {page: true}}) {
			t.Fatalf("alpha reload options = %+v", got)
		}
		if got := asked(after, "gamma"); !slices.Equal(got, []options{{hook: true}}) {
			t.Fatalf("gamma peer-reload options = %+v", got)
		}
		f.save(map[string]string{"db/tools.py": "second"}, "db ready")
		if strings.Contains(f.stderr.String(), "MCP types") || strings.Contains(f.stderr.String(), "forbidden") {
			t.Fatalf("binding provider failed contract generation: stderr=%q", f.stderr.String())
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

var app = holon.MustNewApp(holon.AppConfig{PageDir: "dist"})
`,
		"plain/go.mod":      goMod,
		"plain/server.json": `{"name":"io.github.acme/plain","version":"0.1.0","description":"Plain"}`,
		"plain/server.go":   "package main\n\nimport holon \"github.com/holon-sh/sdk-go\"\n\nvar app = holon.MustNewApp(holon.AppConfig{})\n",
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
			f.save(map[string]string{"shared/orders/tools.py": "second"}, "orders ready")
		})
	})
}
