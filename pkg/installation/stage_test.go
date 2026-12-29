package installation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/holon-sh/cli/internal/manifest"
	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/recipe"
	"github.com/holon-sh/protocol/runtimecontract"
)

func newDirectDevLoop(t *testing.T, dir string) (*devLoop, manifestApp, *[]sentSource) {
	var reloads []sentSource
	onSource := func(w http.ResponseWriter, r *http.Request) {
		if t == nil {
			_, _ = io.Copy(io.Discard, r.Body)
		} else {
			raw := must(io.ReadAll(r.Body))(t)
			sent := sentSource{Digest: digest.FromBytes(raw).String(), Mount: r.URL.Query().Get("mount"), files: map[string][]byte{}}
			for _, e := range readOverlay(t, raw) {
				name := strings.TrimSuffix(e.Name, "/")
				if name == runtimecontract.SourcePlanPath {
					ok(t, json.Unmarshal(e.held, &sent.plan))
				} else {
					sent.entries = append(sent.entries, e)
					sent.files[name] = e.held
				}
			}
			reloads = append(reloads, sent)
		}
		writeJSON(w, runtimecontract.SyncReply{})
	}
	client := httpClient(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		onSource(rec, r)
		return rec.Result(), nil
	})
	output, _ := newProgressOutput(io.Discard, io.Discard, false, false)
	return &devLoop{
		buildOptions: buildOptions{manager: &Client{baseURL: testOrigin, httpClient: client}, host: protocol.DevHost, output: output},
		session:      protocol.SessionResponse{Name: "test-session", Apps: []protocol.App{{Name: "alpha", Source: true}}},
		attached:     true, sent: map[string]heldSource{}, dirty: map[string]bool{}, failed: map[string]bool{}, contracts: map[string]heldContract{}, digests: &digestCache{},
	}, manifestApp{App: manifest.App{Name: "alpha", Path: dir}, resolved: resolvedApp{App: protocol.App{Name: "alpha", Source: true}}}, &reloads
}

func TestDevReloadStagingContracts(t *testing.T) {
	dir, past := must(filepath.EvalSymlinks(t.TempDir()))(t), time.Now().Add(-time.Minute)
	writeOld := func(d string, files map[string]string) {
		testfiles.Write(t, d, files)
		for rel := range files {
			ok(t, os.Chtimes(filepath.Join(d, rel), past, past))
		}
	}
	basePy := map[string]string{"server.py": "import mcp\n", "pyproject.toml": alphaProject, "uv.lock": alphaLock}
	writeOld(dir, basePy)
	writeOld(dir, map[string]string{"tools.py": "aaaaa", "run.sh": "x"})
	loop, app, reloads := newDirectDevLoop(t, dir)
	loop2, app2, reloads2 := newDirectDevLoop(t, dir)
	if !must(loop.reloadApp(t.Context(), app, nil))(t) || !must(loop2.reloadApp(t.Context(), app2, nil))(t) || (*reloads)[0].Digest != (*reloads2)[0].Digest {
		t.Fatalf("determinism: %q != %q", (*reloads)[0].Digest, (*reloads2)[0].Digest)
	}

	toolsPath := filepath.Join(dir, "tools.py")
	writeInPlace := func(p, s string, mtime time.Time) {
		f := must(os.OpenFile(p, os.O_WRONLY|os.O_TRUNC, 0))(t)
		_, err := io.WriteString(f, s)
		ok(t, errors.Join(err, f.Close()))
		if !mtime.IsZero() {
			ok(t, os.Chtimes(p, mtime, mtime))
		}
	}
	var freshMtime time.Time
	for _, step := range []struct {
		mutate  func()
		want    string
		wantMod int64
	}{
		{func() {
			rep := filepath.Join(t.TempDir(), "rep.py")
			ok(t, errors.Join(os.WriteFile(rep, []byte("ddddd"), 0o644), os.Chtimes(rep, past, past), os.Rename(rep, toolsPath)))
		}, "ddddd", 0},
		{func() { writeInPlace(toolsPath, "eeeee", past); loop.digests.invalidate(toolsPath) }, "eeeee", 0},
		{func() {
			writeInPlace(toolsPath, "fffff", past)
			w := must(newDevWatcher(manifestSpec{Apps: []manifestApp{app}}, watchFiles, loop.output, loop.digests))(t)
			ok(t, w.Close())
		}, "fffff", 0},
		{func() { writeInPlace(toolsPath, "bbbbb", time.Time{}); freshMtime = must(os.Stat(toolsPath))(t).ModTime() }, "bbbbb", 0},
		{func() { writeInPlace(toolsPath, "ccccc", freshMtime) }, "ccccc", 0},
		{func() { ok(t, os.Chmod(filepath.Join(dir, "run.sh"), 0o755)) }, "ccccc", 0o755},
	} {
		before := len(*reloads)
		step.mutate()
		if !must(loop.reloadApp(t.Context(), app, nil))(t) || len(*reloads) != before+1 {
			t.Fatalf("reloadApp len=%d, want %d", len(*reloads), before+1)
		}
		got := (*reloads)[len(*reloads)-1]
		runMode := got.entries[slices.IndexFunc(got.entries, func(e overlayEntry) bool { return e.Name == "run.sh" })].Mode
		if string(got.files["tools.py"]) != step.want || (step.wantMod != 0 && runMode != step.wantMod) {
			t.Fatalf("tools=%q mode=%o", got.files["tools.py"], runMode)
		}
	}

	for _, tc := range []struct {
		name, wantErr, link, target string
		files                       map[string]string
		wantFiles                   []string
	}{
		{"dockerignore negation", "", "", "", map[string]string{".dockerignore": "*\n!server.py\n!pyproject.toml\n!uv.lock\n!a/b/c.py\n", "a/skip.py": "x", "a/b/c.py": "y"}, []string{"a", "a/b", "a/b/c.py", "pyproject.toml", "server.py", "uv.lock"}},
		{"duplicate entry via linked src dir", "found server.py and src/server.py", "src", "backend", map[string]string{"backend/server.py": "import mcp\n"}, nil},
		{"excluded symlink target", "targets an excluded file", "bad", "ign", map[string]string{".gitignore": "ign\n", "ign": "x"}, nil},
		{"symlink server entry", "must be a regular file", "server.py", "real.py", map[string]string{"real.py": "import mcp\n"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := must(filepath.EvalSymlinks(t.TempDir()))(t)
			testfiles.Write(t, d, basePy)
			testfiles.Write(t, d, tc.files)
			if tc.link != "" {
				_ = os.Remove(filepath.Join(d, tc.link))
				ok(t, os.Symlink(tc.target, filepath.Join(d, tc.link)))
			}
			l, a, rs := newDirectDevLoop(t, d)
			if _, err := l.reloadApp(t.Context(), a, nil); tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
			} else if ok(t, err); !slices.Equal(slices.Sorted(maps.Keys((*rs)[0].files)), tc.wantFiles) {
				t.Fatalf("files = %v, want %v", slices.Sorted(maps.Keys((*rs)[0].files)), tc.wantFiles)
			}
		})
	}

	t.Run("generated client slot pruning and validation", func(t *testing.T) {
		d := must(filepath.EvalSymlinks(t.TempDir()))(t)
		testfiles.Write(t, d, map[string]string{
			"server.py": "import mcp\n", "uv.lock": alphaLock,
			"pyproject.toml":                 "[project]\nname = \"alpha\"\nversion = \"1\"\ndependencies = [\"holon-sh\"]\n",
			"holon/apps/__pycache__/old.pyc": "stale",
		})
		l, a, rs := newDirectDevLoop(t, d)
		for i, writeLocal := range []bool{false, true} {
			if !writeLocal {
				l.contracts["alpha"] = heldContract{served: new(typegen.Served)}
			} else {
				delete(l.contracts, "alpha")
				delete(l.sent, "alpha")
			}
			if !must(l.reloadApp(t.Context(), a, nil))(t) {
				t.Fatalf("writeLocal=%t did not restart", writeLocal)
			}
			if got := (*rs)[i]; got.files["holon/apps/__pycache__/old.pyc"] != nil || !slices.Equal(got.plan.Generated, []string{"holon/apps/__init__.py"}) || typegen.IsFile(filepath.Join(d, "holon/apps/__init__.py")) != writeLocal {
				t.Fatalf("writeLocal=%t files=%v plan=%v", writeLocal, slices.Sorted(maps.Keys(got.files)), got.plan.Generated)
			}
		}
		prep := must(typegen.Prepare(t.Context(), []typegen.Consumer{{Name: "alpha", Dir: d, Targets: []string{typegen.TargetPy}}}, typegen.Options{}))(t)
		testfiles.Write(t, d, map[string]string{"holon/apps/mine.py": "x = 1\n"})
		if _, _, _, err := stageDevSource(t.Context(), a, prep, false, l.digests); err == nil || !strings.Contains(err.Error(), "no generated-code header") {
			t.Fatalf("handwritten slot file err = %v", err)
		}
	})

	t.Run("restage on mid-reload edit", func(t *testing.T) {
		d := must(filepath.EvalSymlinks(t.TempDir()))(t)
		writeOld(d, basePy)
		writeOld(d, map[string]string{"package.json": `{"private":true,"scripts":{"build":"vite build"}}`, "vite.config.ts": "export default {}"})
		l, a, rs := newDirectDevLoop(t, d)
		var own typegen.Served
		ok(t, json.Unmarshal([]byte(servedContract), &own))
		if !must(l.reloadApp(t.Context(), a, &own))(t) || (*rs)[0].Mount != "" {
			t.Fatalf("initial mount = %q, want empty", (*rs)[0].Mount)
		}
		writeInPlace(filepath.Join(d, "vite.config.ts"), "// holon-ui/vite\n", past)
		if _, _, _, err := stageDevSource(t.Context(), a, nil, false, l.digests); !errors.Is(err, errSourceChanged) {
			t.Fatalf("stale vite.config.ts stageDevSource err = %v, want %v", err, errSourceChanged)
		}
		if !must(l.reloadApp(t.Context(), a, &own))(t) || (*rs)[1].Mount != "/alpha/" || string((*rs)[1].files["vite.config.ts"]) != "// holon-ui/vite\n" {
			t.Fatalf("restaged vite.config.ts mount=%q content=%q", (*rs)[1].Mount, (*rs)[1].files["vite.config.ts"])
		}
		writeInPlace(filepath.Join(d, "server.py"), "import sys\n", past)
		delete(l.sent, "alpha")
		if !must(l.reloadApp(t.Context(), a, &own))(t) || string((*rs)[2].files["server.py"]) != "import sys\n" {
			t.Fatalf("restaged server.py = %q", (*rs)[2].files["server.py"])
		}
		newView := func() *stagedFS {
			staged, _, _, err := stageDevSource(t.Context(), a, nil, false, &digestCache{})
			ok(t, err)
			return &stagedFS{pathResolver: must(typegen.ValidateSource(a.Name, d))(t).(pathResolver), files: staged}
		}
		if _, err := os.Stat(filepath.Join(d, "PACKAGE.JSON")); err == nil {
			ok(t, os.Rename(filepath.Join(d, "package.json"), filepath.Join(d, "Package.json")))
			v := newView()
			rep := filepath.Join(t.TempDir(), "Package.json")
			ok(t, errors.Join(os.WriteFile(rep, []byte(`{"private":true,"scripts":{"build":"vite build --dev"}}`), 0o644), os.Rename(rep, filepath.Join(d, "Package.json"))))
			if _, err := fs.ReadFile(v, "package.json"); !errors.Is(err, errSourceChanged) || !v.changed {
				t.Fatalf("APFS rename Package.json err=%v changed=%t", err, v.changed)
			}
			ok(t, os.Rename(filepath.Join(d, "Package.json"), filepath.Join(d, "package.json")))
		}
		view := newView()
		ok(t, errors.Join(os.Remove(filepath.Join(d, "vite.config.ts")), os.Remove(filepath.Join(d, "server.py"))))
		ok(t, checkSourceEntry(a, view))
		_, _ = recipe.Read(view, recipe.Development)
		if _, err := view.Open("server.py"); !view.changed || !errors.Is(err, errSourceChanged) {
			t.Fatalf("unlinked view changed=%t open=%v", view.changed, err)
		}
	})

	files := must(listSource(dir))(t)
	f := files["tools.py"]
	f.held = digest.FromString("ccccc").String()
	files["tools.py"] = f
	for _, mutate := range []func(){
		func() { writeInPlace(toolsPath, "zzzzz", time.Time{}) },
		func() { ok(t, errors.Join(os.Remove(toolsPath), os.Symlink("run.sh", toolsPath))) },
		func() { ok(t, errors.Join(os.Remove(toolsPath), syscall.Mkfifo(toolsPath, 0o600))) },
		func() { ok(t, os.Remove(toolsPath)) },
	} {
		mutate()
		if ar, err := packSourceArchive(t.Context(), files, true); !errors.Is(err, errSourceChanged) {
			ar.remove()
			t.Fatalf("packSourceArchive err = %v, want %v", err, errSourceChanged)
		}
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if _, _, _, err := stageDevSource(canceled, app, nil, false, loop.digests); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled stageDevSource err = %v", err)
	}
}

func BenchmarkDevReload(b *testing.B) {
	body, past := strings.Repeat("export const line = 'hello world from holon bench source file';\n", 60), time.Now().Add(-time.Minute)
	check := func(err error) {
		if err != nil {
			b.Fatal(err)
		}
	}
	for _, nFiles := range []int{10, 500, 1500} {
		dir, _ := filepath.EvalSymlinks(b.TempDir())
		write := func(rel, data string) {
			p := filepath.Join(dir, rel)
			check(errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(data), 0o644), os.Chtimes(p, past, past)))
		}
		for rel, s := range map[string]string{"server.py": "import mcp\n", "pyproject.toml": alphaProject, "uv.lock": alphaLock, ".gitignore": "node_modules/\n.venv/\n", "package.json": `{"private":true,"scripts":{"build":"vite build"}}`, "ui/index.html": "<html>hello</html>"} {
			write(rel, s)
		}
		for i := range nFiles {
			write(fmt.Sprintf("src/pkg%02d/mod_%04d.py", i%20, i), fmt.Sprintf("# file %d\n%s", i, body))
		}
		for _, mode := range []string{"cold_initial", "warm_delta"} {
			b.Run(fmt.Sprintf("files=%d/%s", nFiles, mode), func(b *testing.B) {
				loop, app, _ := newDirectDevLoop(nil, dir)
				if mode == "warm_delta" {
					_, err := loop.reloadApp(b.Context(), app, nil)
					check(err)
				}
				b.ReportAllocs()
				for i := 0; b.Loop(); i++ {
					b.StopTimer()
					if mode == "cold_initial" {
						loop, app, _ = newDirectDevLoop(nil, dir)
					} else {
						check(os.WriteFile(filepath.Join(dir, "ui/index.html"), []byte("<html>"+strconv.Itoa(i)+"</html>"), 0o644))
					}
					b.StartTimer()
					_, err := loop.reloadApp(b.Context(), app, nil)
					check(err)
				}
			})
		}
	}
}
