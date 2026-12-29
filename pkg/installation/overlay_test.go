package installation

import (
	"bytes"
	"context"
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
	"testing"
	"time"

	"github.com/holon-sh/cli/internal/manifest"
	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

func newDirectDevLoop(dir string, maxInline int64, sourceHandler http.HandlerFunc) (*devLoop, manifestApp, *imageRegistry) {
	reg := &imageRegistry{items: map[string]registryItem{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", sourceHandler)
	client := &Client{
		baseURL: testOrigin,
		httpClient: httpClient(func(r *http.Request) (*http.Response, error) {
			rec := &responseRecorder{header: make(http.Header)}
			mux.ServeHTTP(rec, r)
			return rec.result(), nil
		}),
		info: protocol.Info{ImageRepositoryPrefix: testRegistry + "/holon/upload"},
	}
	regClient := httpClient(func(r *http.Request) (*http.Response, error) {
		rec := &responseRecorder{header: make(http.Header)}
		reg.ServeHTTP(rec, r)
		return rec.result(), nil
	})
	output, _ := newProgressOutput(io.Discard, io.Discard, false, false)
	loop := &devLoop{
		buildOptions: buildOptions{manager: client, host: protocol.DevHost, HTTPClient: regClient, output: output},
		session: protocol.SessionResponse{
			Name:             "test-session",
			Apps:             []protocol.App{{Name: "alpha", Source: true}},
			MaxReloadOverlay: maxInline,
		},
		attached:  true,
		bases:     map[string]baseOverlay{},
		sent:      map[string]heldSource{},
		dirty:     map[string]bool{},
		failed:    map[string]bool{},
		contracts: map[string]heldContract{},
	}
	app := manifestApp{
		App:      manifest.App{Name: "alpha", Path: dir},
		resolved: resolvedApp{App: protocol.App{Name: "alpha", Source: true}},
	}
	return loop, app, reg
}

func newRecordingDevLoop(t *testing.T, dir string, maxInline int64) (*devLoop, manifestApp, *[]sentSource) {
	t.Helper()
	var reloads []sentSource
	var reg *imageRegistry
	loop, app, r := newDirectDevLoop(dir, maxInline, func(w http.ResponseWriter, r *http.Request) {
		req := readSourceRequest[runtimecontract.ReloadRequest](t, r)
		sent := sentSource{Session: r.PathValue("id"), App: r.PathValue("app"), Reload: req.Reload}
		if req.Overlay != nil {
			reg.add("holon/upload/"+sent.App, "blobs", runtimecontract.OverlayMediaType, req.Overlay)
		}
		sent.pushed = readOverlay(t, reg.blob(t, sent.App, sent.Source))
		if sent.Base == "" {
			sent.tree = map[string]overlayEntry{}
			for _, entry := range sent.pushed {
				sent.tree[entry.Name] = entry
			}
		} else {
			sent.tree = layOver(t, readOverlay(t, reg.blob(t, sent.App, sent.Base)), sent.pushed)
		}
		sent.files = map[string][]byte{}
		for name, entry := range sent.tree {
			sent.files[name] = entry.held
		}
		reloads = append(reloads, sent)
		writeJSON(w, protocol.ReloadAppResult{})
	})
	reg = r
	return loop, app, &reloads
}

type responseRecorder struct {
	code   int
	header http.Header
	body   bytes.Buffer
}

func (r *responseRecorder) Header() http.Header         { return r.header }
func (r *responseRecorder) WriteHeader(code int)        { r.code = code }
func (r *responseRecorder) Write(p []byte) (int, error) { return r.body.Write(p) }
func (r *responseRecorder) result() *http.Response {
	code := r.code
	if code == 0 {
		code = http.StatusOK
	}
	return &http.Response{
		StatusCode: code,
		Status:     http.StatusText(code),
		Header:     r.header,
		Body:       io.NopCloser(bytes.NewReader(r.body.Bytes())),
	}
}

func TestDevReloadDetectsInPlaceAndMetadataEdits(t *testing.T) {
	dir := must(filepath.EvalSymlinks(t.TempDir()))(t)
	testfiles.Write(t, dir, map[string]string{
		"server.py":      "import mcp\n",
		"pyproject.toml": alphaProject,
		"uv.lock":        alphaLock,
		"tools.py":       "aaaaa",
		"script.sh":      "#!/bin/sh\n",
	})
	replacement := filepath.Join(t.TempDir(), "older.py")
	ok(t, os.WriteFile(replacement, []byte("ddddd"), 0o644))
	past := time.Now().Add(-time.Minute)
	for _, p := range []string{
		filepath.Join(dir, "server.py"),
		filepath.Join(dir, "pyproject.toml"),
		filepath.Join(dir, "uv.lock"),
		filepath.Join(dir, "tools.py"),
		filepath.Join(dir, "script.sh"),
		replacement,
	} {
		ok(t, os.Chtimes(p, past, past))
	}
	origNow := overlayNow
	overlayNow = func() time.Time { return time.Now().Add(time.Minute) }
	t.Cleanup(func() { overlayNow = origNow })

	loop, app, reloads := newRecordingDevLoop(t, dir, 45<<10)
	ctx := t.Context()
	restarted, err := loop.reloadApp(ctx, app, nil)
	ok(t, err)
	if !restarted || len(*reloads) != 1 || string((*reloads)[0].files["tools.py"]) != "aaaaa" {
		t.Fatalf("initial reload = %t, len=%d, tools=%q", restarted, len(*reloads), (*reloads)[0].files["tools.py"])
	}

	writeInPlace := func(content string, keepMtime bool) {
		t.Helper()
		p := filepath.Join(dir, "tools.py")
		orig := must(os.Stat(p))(t)
		f := must(os.OpenFile(p, os.O_WRONLY|os.O_TRUNC, 0))(t)
		_, err := io.WriteString(f, content)
		ok(t, err)
		ok(t, f.Close())
		if keepMtime {
			ok(t, os.Chtimes(p, orig.ModTime(), orig.ModTime()))
		}
	}

	for _, step := range []struct {
		name    string
		mutate  func()
		want    string
		wantMod int64
	}{
		{
			name:   "same-size in-place edit",
			mutate: func() { writeInPlace("bbbbb", false) },
			want:   "bbbbb",
		},
		{
			name:   "immediate back-to-back same-size in-place edit",
			mutate: func() { overlayNow = origNow; writeInPlace("ccccc", false) },
			want:   "ccccc",
		},
		{
			name: "same-size in-place edit with preserved mtime",
			mutate: func() {
				overlayNow = func() time.Time { return time.Now().Add(2 * time.Minute) }
				writeInPlace("eeeee", true)
			},
			want: "eeeee",
		},
		{
			name:   "same-size rename replacement with older mtime",
			mutate: func() { ok(t, os.Rename(replacement, filepath.Join(dir, "tools.py"))) },
			want:   "ddddd",
		},
		{
			name:    "executable bit change",
			mutate:  func() { ok(t, os.Chmod(filepath.Join(dir, "script.sh"), 0o755)) },
			want:    "ddddd",
			wantMod: 0o755,
		},
	} {
		t.Run(step.name, func(t *testing.T) {
			before := len(*reloads)
			step.mutate()
			restarted, err := loop.reloadApp(ctx, app, nil)
			ok(t, err)
			if !restarted || len(*reloads) != before+1 {
				t.Fatalf("restarted=%t, reloads=%d, want %d", restarted, len(*reloads), before+1)
			}
			got := (*reloads)[len(*reloads)-1]
			if got.Base == "" {
				t.Fatalf("expected delta over base, got full overlay")
			}
			if string(got.files["tools.py"]) != step.want {
				t.Fatalf("tools.py = %q, want %q", got.files["tools.py"], step.want)
			}
			if step.wantMod != 0 && got.tree["script.sh"].Mode != step.wantMod {
				t.Fatalf("script.sh mode = %o, want %o", got.tree["script.sh"].Mode, step.wantMod)
			}
		})
	}
}

func TestOverlayPackingDeterminismAndSpillBoundary(t *testing.T) {
	dir := must(filepath.EvalSymlinks(t.TempDir()))(t)
	testfiles.Write(t, dir, map[string]string{
		"server.py":    "import mcp\n",
		"nested/a.txt": strings.Repeat("deterministic overlay content\n", 100),
		"bin/run.sh":   "#!/bin/sh\necho hi\n",
	})
	ok(t, os.Chmod(filepath.Join(dir, "bin/run.sh"), 0o755))
	ok(t, os.Symlink("nested/a.txt", filepath.Join(dir, "link.txt")))

	files := must(listSource(dir))(t)
	ok(t, digestFiles(t.Context(), files))
	files["nested/.wh.removed"] = sourceFile{}

	first := must(packOverlay(t.Context(), files))(t)
	defer first.remove()
	firstBytes := must(os.ReadFile(first.file))(t)

	for _, limit := range []int64{0, first.Size - 1, first.Size, first.Size + 1024} {
		ov := must(packOverlayLimit(t.Context(), files, limit))(t)
		var gotBytes []byte
		if ov.file != "" {
			gotBytes = must(os.ReadFile(ov.file))(t)
		} else {
			gotBytes = ov.data
		}
		ov.remove()

		wantInline := limit >= first.Size
		if (ov.file == "") != wantInline {
			t.Fatalf("limit=%d (size=%d): inline=%t, want %t", limit, first.Size, ov.file == "", wantInline)
		}
		if ov.Digest != first.Digest || ov.Size != first.Size || !bytes.Equal(gotBytes, firstBytes) {
			t.Fatalf("limit=%d: digest=%s size=%d != %s %d", limit, ov.Digest, ov.Size, first.Digest, first.Size)
		}
	}

	for _, entry := range files {
		if entry.sourceEntry.key() != fmt.Sprint(entry.sourceEntry) {
			t.Fatalf("key()=%q != Sprint=%q", entry.sourceEntry.key(), fmt.Sprint(entry.sourceEntry))
		}
	}
}

func TestDevReloadStagingEdgeCases(t *testing.T) {
	t.Run("dockerignore negation synthesizes parent dirs and omits dockerignore", func(t *testing.T) {
		dir := must(filepath.EvalSymlinks(t.TempDir()))(t)
		testfiles.Write(t, dir, map[string]string{
			".dockerignore":       "*\n!server.py\n!pyproject.toml\n!uv.lock\n!nested/deep/keep.py\n",
			"server.py":           "import mcp\n",
			"pyproject.toml":      alphaProject,
			"uv.lock":             alphaLock,
			"nested/skip.py":      "skip",
			"nested/deep/keep.py": "keep",
		})
		loop, app, reloads := newRecordingDevLoop(t, dir, 45<<10)
		restarted, err := loop.reloadApp(t.Context(), app, nil)
		ok(t, err)
		if !restarted || len(*reloads) != 1 {
			t.Fatalf("restarted=%t reloads=%d", restarted, len(*reloads))
		}
		got := slices.Sorted(maps.Keys((*reloads)[0].files))
		want := []string{"nested", "nested/deep", "nested/deep/keep.py", "pyproject.toml", "server.py", "uv.lock"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("overlay files = %v, want %v", got, want)
		}
	})

	t.Run("rejects escaping and excluded symlinks and symlink server entry", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "secret.txt")
		ok(t, os.WriteFile(outside, []byte("secret"), 0o644))

		for _, tc := range []struct {
			name    string
			setup   func(dir string)
			wantErr string
		}{
			{
				name: "escaping symlink",
				setup: func(dir string) {
					ok(t, os.Symlink(outside, filepath.Join(dir, "escape.txt")))
				},
				wantErr: "source symlink escapes application",
			},
			{
				name: "symlink to excluded file",
				setup: func(dir string) {
					testfiles.Write(t, dir, map[string]string{".gitignore": "ignored.txt\n", "ignored.txt": "x"})
					ok(t, os.Symlink("ignored.txt", filepath.Join(dir, "link.txt")))
				},
				wantErr: "source symlink targets an excluded file",
			},
			{
				name: "symlink server entry",
				setup: func(dir string) {
					ok(t, os.Remove(filepath.Join(dir, "server.py")))
					testfiles.Write(t, dir, map[string]string{"real.py": "import mcp\n"})
					ok(t, os.Symlink("real.py", filepath.Join(dir, "server.py")))
				},
				wantErr: "server entry must be a regular file",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := must(filepath.EvalSymlinks(t.TempDir()))(t)
				testfiles.Write(t, dir, map[string]string{
					"server.py":      "import mcp\n",
					"pyproject.toml": alphaProject,
					"uv.lock":        alphaLock,
				})
				tc.setup(dir)
				loop, app, _ := newRecordingDevLoop(t, dir, 45<<10)
				if _, err := loop.reloadApp(t.Context(), app, nil); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("reloadApp err = %v, want substring %q", err, tc.wantErr)
				}
			})
		}
	})

	t.Run("detects mid-pack file mutation", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(p string)
		}{
			{"same-size overwrite", func(p string) { ok(t, os.WriteFile(p, []byte("22222"), 0o644)) }},
			{"size change", func(p string) { ok(t, os.WriteFile(p, []byte("longer content"), 0o644)) }},
			{"deletion", func(p string) { ok(t, os.Remove(p)) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := must(filepath.EvalSymlinks(t.TempDir()))(t)
				testfiles.Write(t, dir, map[string]string{"a.txt": "11111"})
				files := must(listSource(dir))(t)
				ok(t, digestFiles(t.Context(), files))
				tc.mutate(filepath.Join(dir, "a.txt"))
				if ov, err := packOverlayLimit(t.Context(), files, 45<<10); err == nil {
					ov.remove()
					t.Fatal("packOverlayLimit succeeded despite mid-pack file mutation")
				}
			})
		}
	})
}

func BenchmarkDevReload(b *testing.B) {
	populate := func(b *testing.B, nFiles int) string {
		b.Helper()
		dir := b.TempDir()
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			dir = resolved
		}
		write := func(rel, content string) {
			p := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				b.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				b.Fatal(err)
			}
		}
		write("server.py", "import mcp\n")
		write("pyproject.toml", alphaProject)
		write("uv.lock", alphaLock)
		write(".gitignore", "node_modules/\n.venv/\n*.log\n")
		write("package.json", `{"private":true,"scripts":{"build":"vite build"}}`)
		write("ui/index.html", "<html><body>hello</body></html>\n")
		body := strings.Repeat("export const line = 'hello world from holon bench source file';\n", 60)
		for i := range nFiles {
			write(filepath.Join(fmt.Sprintf("src/pkg%02d", i%20), fmt.Sprintf("mod_%04d.py", i)), fmt.Sprintf("# file %d\n%s", i, body))
		}
		return dir
	}
	discardReload := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		writeJSON(w, protocol.ReloadAppResult{})
	}

	for _, nFiles := range []int{10, 500, 1500} {
		b.Run(fmt.Sprintf("files=%d/cold_initial", nFiles), func(b *testing.B) {
			dir := populate(b, nFiles)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer()
				loop, app, _ := newDirectDevLoop(dir, 45<<10, discardReload)
				b.StartTimer()
				if _, err := loop.reloadApp(context.Background(), app, nil); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run(fmt.Sprintf("files=%d/warm_delta", nFiles), func(b *testing.B) {
			dir := populate(b, nFiles)
			time.Sleep(2100 * time.Millisecond)
			loop, app, _ := newDirectDevLoop(dir, 45<<10, discardReload)
			if _, err := loop.reloadApp(context.Background(), app, nil); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			i := 0
			for b.Loop() {
				i++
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
