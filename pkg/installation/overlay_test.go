package installation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/holon-sh/cli/internal/manifest"
	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

func newDirectDevLoop(dir string, onSource http.HandlerFunc) (*devLoop, manifestApp, *imageRegistry) {
	reg, mux := &imageRegistry{items: map[string]registryItem{}}, http.NewServeMux()
	mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", onSource)
	rt := func(h http.Handler) *http.Client {
		return httpClient(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			return rec.Result(), nil
		})
	}
	output, _ := newProgressOutput(io.Discard, io.Discard, false, false)
	loop := &devLoop{
		buildOptions: buildOptions{manager: &Client{baseURL: testOrigin, httpClient: rt(mux), info: protocol.Info{ImageRepositoryPrefix: testRegistry + "/holon/upload"}}, host: protocol.DevHost, HTTPClient: rt(reg), output: output},
		session:      protocol.SessionResponse{Name: "test-session", Apps: []protocol.App{{Name: "alpha", Source: true}}, MaxReloadOverlay: 45 << 10},
		attached:     true, bases: map[string]baseOverlay{}, sent: map[string]heldSource{}, dirty: map[string]bool{}, failed: map[string]bool{}, contracts: map[string]heldContract{},
		digests: newDigestCache(),
	}
	return loop, manifestApp{App: manifest.App{Name: "alpha", Path: dir}, resolved: resolvedApp{App: protocol.App{Name: "alpha", Source: true}}}, reg
}

func TestDevReloadOverlayContracts(t *testing.T) {
	record := func(t *testing.T, dir string) (*devLoop, manifestApp, *[]sentSource, *imageRegistry) {
		var reloads []sentSource
		var reg *imageRegistry
		loop, app, r := newDirectDevLoop(dir, func(w http.ResponseWriter, r *http.Request) {
			req := readSourceRequest[runtimecontract.ReloadRequest](t, r)
			sent := sentSource{Reload: req.Reload}
			if req.Overlay != nil {
				reg.add("holon/upload/alpha", "blobs", runtimecontract.OverlayMediaType, req.Overlay)
			}
			sent.pushed = readOverlay(t, reg.blob(t, "alpha", sent.Source))
			sent.tree = map[string]overlayEntry{}
			if sent.Base == "" {
				for _, e := range sent.pushed {
					sent.tree[e.Name] = e
				}
			} else {
				sent.tree = layOver(t, readOverlay(t, reg.blob(t, "alpha", sent.Base)), sent.pushed)
			}
			reloads = append(reloads, sent)
			writeJSON(w, protocol.ReloadAppResult{})
		})
		reg = r
		return loop, app, &reloads, reg
	}

	dir, outside := must(filepath.EvalSymlinks(t.TempDir()))(t), filepath.Join(t.TempDir(), "secret")
	ok(t, os.WriteFile(outside, []byte("x"), 0o644))
	initial := map[string]string{"server.py": "import mcp\n", "pyproject.toml": alphaProject, "uv.lock": alphaLock, "tools.py": "aaaaa", "run.sh": "x"}
	testfiles.Write(t, dir, initial)
	past := time.Now().Add(-time.Minute)
	for rel := range initial {
		ok(t, os.Chtimes(filepath.Join(dir, rel), past, past))
	}
	loop, app, reloads, reg1 := record(t, dir)
	if restarted, err := loop.reloadApp(t.Context(), app, nil); err != nil || !restarted {
		t.Fatalf("initial reloadApp = (%t, %v)", restarted, err)
	}
	loop2, app2, reloads2, reg2 := record(t, dir)
	if restarted, err := loop2.reloadApp(t.Context(), app2, nil); err != nil || !restarted {
		t.Fatalf("second reloadApp = (%t, %v)", restarted, err)
	}
	if s1, s2 := (*reloads)[0].Source, (*reloads2)[0].Source; s1 != s2 || !bytes.Equal(reg1.blob(t, "alpha", s1), reg2.blob(t, "alpha", s2)) {
		t.Fatalf("nondeterministic overlay: %s != %s", s1, s2)
	}
	loop2.digests.limit = len(initial) - 1
	if _, err := loop2.reloadApp(t.Context(), app2, nil); err != nil || len(loop2.digests.entries) != len(initial) {
		t.Fatalf("zero-insert reload evicted warm cache: err=%v entries=%d", err, len(loop2.digests.entries))
	}
	bounded, bApp, _, _ := record(t, dir)
	bounded.digests.limit = 3
	for range 2 {
		if _, err := bounded.reloadApp(t.Context(), bApp, nil); err != nil || len(bounded.digests.entries) != 3 {
			t.Fatalf("bounded digest cache err=%v entries=%d, want 3", err, len(bounded.digests.entries))
		}
	}

	writeInPlace := func(s string) {
		f := must(os.OpenFile(filepath.Join(dir, "tools.py"), os.O_WRONLY|os.O_TRUNC, 0))(t)
		_, err := io.WriteString(f, s)
		ok(t, errors.Join(err, f.Close()))
	}
	var freshMtime time.Time
	for _, step := range []struct {
		mutate  func()
		want    string
		wantMod int64
	}{
		{func() {
			rep := filepath.Join(t.TempDir(), "rep.py")
			ok(t, os.WriteFile(rep, []byte("ddddd"), 0o644))
			ok(t, os.Chtimes(rep, past, past))
			ok(t, os.Rename(rep, filepath.Join(dir, "tools.py")))
		}, "ddddd", 0},
		{func() {
			writeInPlace("bbbbb")
			freshMtime = must(os.Stat(filepath.Join(dir, "tools.py")))(t).ModTime()
		}, "bbbbb", 0},
		{func() {
			writeInPlace("ccccc")
			ok(t, os.Chtimes(filepath.Join(dir, "tools.py"), freshMtime, freshMtime))
		}, "ccccc", 0},
		{func() { ok(t, os.Chmod(filepath.Join(dir, "run.sh"), 0o755)) }, "ccccc", 0o755},
	} {
		before := len(*reloads)
		step.mutate()
		if restarted, err := loop.reloadApp(t.Context(), app, nil); err != nil || !restarted || len(*reloads) != before+1 {
			t.Fatalf("reloadApp = (%t, %v), len=%d", restarted, err, len(*reloads))
		}
		got := (*reloads)[len(*reloads)-1]
		if got.Base == "" || string(got.tree["tools.py"].held) != step.want || (step.wantMod != 0 && got.tree["run.sh"].Mode != step.wantMod) {
			t.Fatalf("delta base=%q tools=%q mode=%o", got.Base, got.tree["tools.py"].held, got.tree["run.sh"].Mode)
		}
	}

	basePy := map[string]string{"server.py": "import mcp\n", "pyproject.toml": alphaProject, "uv.lock": alphaLock}
	for _, tc := range []struct {
		name, wantErr string
		files         map[string]string
		setup         func(string)
		wantFiles     []string
	}{
		{"dockerignore negation", "", map[string]string{".dockerignore": "*\n!server.py\n!pyproject.toml\n!uv.lock\n!a/b/c.py\n", "server.py": "import mcp\n", "pyproject.toml": alphaProject, "uv.lock": alphaLock, "a/skip.py": "x", "a/b/c.py": "y"}, nil, []string{"a", "a/b", "a/b/c.py", "pyproject.toml", "server.py", "uv.lock"}},
		{"symlink into skipped checkout", "open package.json: file does not exist", map[string]string{"server.js": "export const mcp = 1\n", "frontend/.git/HEAD": "ref: refs/heads/main\n", "frontend/package.json": `{"private":true,"scripts":{"start":"node index.js"}}`, "pyproject.toml": alphaProject, "uv.lock": alphaLock}, func(d string) { ok(t, os.Symlink("frontend/package.json", filepath.Join(d, "package.json"))) }, nil},
		{"duplicate entry via linked src dir", "found server.py and src/server.py", map[string]string{"server.py": "import mcp\n", "backend/server.py": "import mcp\n", "pyproject.toml": alphaProject, "uv.lock": alphaLock}, func(d string) { ok(t, os.Symlink("backend", filepath.Join(d, "src"))) }, nil},
		{"escaping symlink", "escapes application", basePy, func(d string) { ok(t, os.Symlink(outside, filepath.Join(d, "bad"))) }, nil},
		{"excluded symlink target", "targets an excluded file", map[string]string{"server.py": "import mcp\n", "pyproject.toml": alphaProject, "uv.lock": alphaLock, ".gitignore": "ign\n", "ign": "x"}, func(d string) { ok(t, os.Symlink("ign", filepath.Join(d, "bad"))) }, nil},
		{"symlink server entry", "must be a regular file", map[string]string{"real.py": "import mcp\n", "pyproject.toml": alphaProject, "uv.lock": alphaLock}, func(d string) { ok(t, os.Symlink("real.py", filepath.Join(d, "server.py"))) }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := must(filepath.EvalSymlinks(t.TempDir()))(t)
			testfiles.Write(t, d, tc.files)
			if tc.setup != nil {
				tc.setup(d)
			}
			l, a, rs, _ := record(t, d)
			if _, err := l.reloadApp(t.Context(), a, nil); tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
			} else if ok(t, err); !reflect.DeepEqual(slices.Sorted(maps.Keys((*rs)[0].tree)), tc.wantFiles) {
				t.Fatalf("files = %v, want %v", slices.Sorted(maps.Keys((*rs)[0].tree)), tc.wantFiles)
			}
		})
	}

	files := must(listSource(dir))(t)
	f := files["tools.py"]
	f.held = digest.FromString("ccccc").String()
	files["tools.py"] = f
	writeInPlace("zzzzz")
	if ov, err := packOverlay(t.Context(), files); !errors.Is(err, errSourceChanged) {
		ov.remove()
		t.Fatalf("packOverlay err = %v, want %v", err, errSourceChanged)
	}
	toolsPath := filepath.Join(dir, "tools.py")
	ok(t, os.Remove(toolsPath))
	ok(t, syscall.Mkfifo(toolsPath, 0o600))
	if err := hashFile(nil, &regularTarget{path: toolsPath, info: f.info}, time.Now()); !errors.Is(err, errSourceChanged) {
		t.Fatalf("hashFile fifo err = %v, want %v", err, errSourceChanged)
	}
	if ov, err := packOverlay(t.Context(), files); !errors.Is(err, errSourceChanged) {
		ov.remove()
		t.Fatalf("packOverlay fifo err = %v, want %v", err, errSourceChanged)
	}
}

func BenchmarkDevReload(b *testing.B) {
	discard := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		writeJSON(w, protocol.ReloadAppResult{})
	}
	body := strings.Repeat("export const line = 'hello world from holon bench source file';\n", 60)
	for _, nFiles := range []int{10, 500, 1500} {
		populate := func() string {
			dir := b.TempDir()
			if r, err := filepath.EvalSymlinks(dir); err == nil {
				dir = r
			}
			past := time.Now().Add(-time.Minute)
			write := func(rel string, data []byte) {
				p := filepath.Join(dir, rel)
				if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, data, 0o644), os.Chtimes(p, past, past)); err != nil {
					b.Fatal(err)
				}
			}
			for rel, content := range map[string]string{"server.py": "import mcp\n", "pyproject.toml": alphaProject, "uv.lock": alphaLock, ".gitignore": "node_modules/\n.venv/\n", "package.json": `{"private":true,"scripts":{"build":"vite build"}}`, "ui/index.html": "<html>hello</html>"} {
				write(rel, []byte(content))
			}
			for i := range nFiles {
				write(fmt.Sprintf("src/pkg%02d/mod_%04d.py", i%20, i), fmt.Appendf(nil, "# file %d\n%s", i, body))
			}
			return dir
		}
		b.Run(fmt.Sprintf("files=%d/cold_initial", nFiles), func(b *testing.B) {
			dir := populate()
			b.ReportAllocs()
			for b.ResetTimer(); b.Loop(); {
				b.StopTimer()
				loop, app, _ := newDirectDevLoop(dir, discard)
				b.StartTimer()
				if _, err := loop.reloadApp(context.Background(), app, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("files=%d/warm_delta", nFiles), func(b *testing.B) {
			dir := populate()
			loop, app, _ := newDirectDevLoop(dir, discard)
			if _, err := loop.reloadApp(context.Background(), app, nil); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; b.Loop(); i++ {
				b.StopTimer()
				if err := os.WriteFile(filepath.Join(dir, "ui/index.html"), []byte("<html>"+strconv.Itoa(i)+"</html>"), 0o644); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if _, err := loop.reloadApp(context.Background(), app, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
