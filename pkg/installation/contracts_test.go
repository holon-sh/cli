package installation

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/protocol"
)

// kept lists the files with the given extension that holon dev keeps beside the sign-in.
func (f *reloadFixture) kept(extension string) []string {
	return must(filepath.Glob(filepath.Join(f.harness.run.Auth.ConfigDir, "remotes", "*"+extension)))(f.t)
}

// startCold starts holon dev in a session of its own, and returns what that sends until the apps are ready.
func (f *reloadFixture) startCold(args ...string) []sentSource {
	f.t.Helper()
	for _, record := range f.kept(".dev-session") {
		ok(f.t, os.Remove(record))
	}
	sent := len(f.reloadRequests())
	f.start(args...)
	f.await(time.Second, func() bool { return strings.Contains(f.stdout.String(), "\nReady\n") })
	ok(f.t, f.stop())
	return f.reloadRequests()[sent:]
}

func TestDevStartsAnAppWithTheContractItLastServed(t *testing.T) {
	const first, twice, once = "lookup_first", "[hook] [page/alpha/]", "[hook page/alpha/]"
	write := func(files map[string]string) func(*testing.T, *reloadFixture) {
		return func(t *testing.T, f *reloadFixture) { testfiles.Write(t, f.root, files) }
	}
	rewrite := func(change func(string) string) func(*testing.T, *reloadFixture) {
		return func(t *testing.T, f *reloadFixture) {
			file := f.kept(".dev-contract")[0]
			ok(t, os.WriteFile(file, []byte(change(string(must(os.ReadFile(file))(t)))), 0o600))
		}
	}
	for _, tc := range []struct {
		name       string
		pageless   map[string]string // what the app has in place of its page, if it has none
		between    func(*testing.T, *reloadFixture)
		args       []string
		asks, tool string // what the start after between asks for, and a tool that the app's own client then has
	}{
		{name: "so only once"},
		{name: "so only once after a change to its page", between: write(map[string]string{"alpha/ui/index.html": "second", "alpha/ui/new.ts": "first"})},
		{name: "so only once after its generated clients were removed", between: func(t *testing.T, f *reloadFixture) {
			ok(t, os.RemoveAll(filepath.Join(f.root, "alpha/generated")))
		}},
		{name: "so only once in a detached session", args: []string{"--detach"}, asks: "[hook page]"},
		{
			name: "so only once without a page", asks: "[]",
			pageless: map[string]string{"alpha/server.py": "import mcp\nfrom holon.apps import apps\n", "alpha/pyproject.toml": alphaProject + "dependencies = [\"holon-sh\"]\n"},
		},
		{name: "but not after a change to its source", between: write(map[string]string{"alpha/tools.py": "second"}), asks: twice, tool: "lookup_second"},
		{name: "and again with the one it serves now", between: func(_ *testing.T, f *reloadFixture) {
			f.harness.control.on(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, json.RawMessage(strings.ReplaceAll(servedContract, `"lookup"`, `"lookup_moved"`)))
			}, protocol.ToolGetAppContract)
		}, asks: once + " [page/alpha/]", tool: "lookup_moved"},
		{name: "and without it if it does not start with it", between: func(_ *testing.T, f *reloadFixture) { f.answers(failInstall) }, asks: once + " " + twice},
		{name: "but not if that was lost", between: func(t *testing.T, f *reloadFixture) { ok(t, os.Remove(f.kept(".dev-contract")[0])) }, asks: twice},
		{name: "but not if that was damaged", between: rewrite(func(kept string) string { return kept[:len(kept)/2] }), asks: twice},
		{name: "but not if that is of another format", between: rewrite(func(kept string) string { return strings.Replace(kept, `"format":1`, `"format":0`, 1) }), asks: twice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				files, slot, started, settled := pagedApp, "generated/holon-ui", twice, once
				if tc.pageless != nil {
					files, slot, started, settled = tc.pageless, "holon/apps", "[] []", "[]"
				}
				tool := cmp.Or(tc.tool, first)
				f := newReloadFixture(t, true, map[string]string{manifestFileName: alphaManifest}, pythonApp("alpha", "alpha", ""), files)
				defer func() { _ = f.stop() }()
				start := func(want, tool string, args ...string) sentSource {
					t.Helper()
					sent := f.startCold(args...)
					last := sent[len(sent)-1]
					if got := asks(sent, ""); got != want || !hasClient(last.files, slot, tool) {
						t.Fatalf("the start asked for %s, want %s with a client for %s; stderr=%q", got, want, tool, f.stderr.String())
					}
					if output := f.stderr.String(); strings.Contains(output, "failed") || strings.Count(output, "alpha ready") != 1 {
						t.Fatalf("the start printed %q", output)
					}
					return last
				}
				start(started, first)
				kept := f.kept(".dev-contract")
				if len(kept) != 1 {
					t.Fatalf("holon dev keeps the contracts %q", kept)
				}
				if mode := must(os.Stat(kept[0]))(t).Mode().Perm(); mode != privateFilePerm {
					t.Errorf("the contract is kept with the permissions %o", mode)
				}
				for _, secret := range []string{"access-token", "refresh-token", "grant-secret"} {
					if strings.Contains(string(must(os.ReadFile(kept[0]))(t)), secret) {
						t.Errorf("the contract is kept with the %s", secret)
					}
				}
				if tc.between != nil {
					tc.between(t, f)
				}
				ran := start(cmp.Or(tc.asks, once), tool, tc.args...)
				if next := start(settled, tool); fmt.Sprint(next.tree) != fmt.Sprint(ran.tree) {
					t.Errorf("the next start sent %v, want %v", next.tree, ran.tree)
				}
			})
		})
	}
}

func TestDevKeepsNoContractOfAnAppThatDoesNotStartWithIt(t *testing.T) {
	refuse := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }
	synctest.Test(t, func(t *testing.T) {
		f := newReloadFixture(t, true, map[string]string{manifestFileName: alphaManifest}, pythonApp("alpha", "alpha", ""), pagedApp)
		f.puts = []http.HandlerFunc{nil, refuse, refuse}
		f.start()
		f.await(time.Second, func() bool { return strings.Contains(f.stderr.String(), "alpha failed") })
		ok(t, f.stop())
		if kept := f.kept(".dev-contract"); len(kept) != 0 {
			t.Fatalf("holon dev keeps the contracts %q", kept)
		}
	})
}

func TestDevStartsAnAppWithTheContractsThatOthersServeNow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newReloadFixture(t, true, map[string]string{
			manifestFileName: gammaManifest, "gamma/server.json": serverJSON("gamma", `"requires":{"alpha":{}}`),
			"gamma/server.ts":    "import { apps } from \"#holon-sh\";\nimport { McpServer } from \"@modelcontextprotocol/server\";\n",
			"gamma/package.json": `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-sh":"0.0.1","holon-ui":"0.0.1"}}`,
		}, pythonApp("alpha", "alpha", ""), pagedApp)
		defer func() { _ = f.stop() }()
		for _, step := range []struct{ tools, alpha, gamma string }{
			{"first", "[hook] [page/alpha/]", "[] [page]"},
			{"first", "[hook page/alpha/]", "[page]"},
			{"second", "[hook] [page/alpha/]", "[page]"},
		} {
			testfiles.Write(t, f.root, map[string]string{"alpha/tools.py": step.tools})
			sent := f.startCold()
			if alpha, gamma := asks(sent, "alpha"), asks(sent, "gamma"); alpha != step.alpha || gamma != step.gamma {
				t.Fatalf("with the tools %s the start asked for %s of alpha and %s of gamma, want %s and %s", step.tools, alpha, gamma, step.alpha, step.gamma)
			}
			for _, reload := range sent {
				if reload.App == "gamma" && !hasClient(reload.files, "generated/holon-sh", "lookup_"+step.tools) {
					t.Fatalf("with the tools %s gamma was started with %q", step.tools, reload.files)
				}
			}
		}
	})
}

func TestDevForgetsAContractThatAnAppDoesNotStartWith(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newReloadFixture(t, true, map[string]string{manifestFileName: alphaManifest}, pythonApp("alpha", "alpha", `"requires":{"linear":{}}`), pagedApp)
		defer func() { _ = f.stop() }()
		f.startCold()
		ok(t, os.Remove(f.kept(".dev-session")[0]))
		// By the time that the app is to start without the contract, one that it requires is gone for a while.
		var gone atomic.Bool
		f.harness.control.onMatch(map[string]string{"app": "linear"}, func(w http.ResponseWriter, r *http.Request) {
			if gone.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSON(w, json.RawMessage(servedContract))
		}, protocol.ToolGetAppContract)
		f.answers(func(w http.ResponseWriter, r *http.Request) { gone.Store(true); failInstall(w, r) })
		f.start()
		f.await(time.Second, func() bool { return strings.Contains(f.stderr.String(), "alpha failed: linear is neither") })
		gone.Store(false)
		sent := len(f.reloadRequests())
		f.save(map[string]string{"alpha/tools.py": "second"}, "alpha ready")
		if got := asks(f.reloadRequests()[sent:], ""); got != "[hook] [hook page/alpha/]" {
			t.Fatalf("the save asked for %s; stderr=%q", got, f.stderr.String())
		}
	})
}
