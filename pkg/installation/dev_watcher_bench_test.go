package installation

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/clock"
)

type recordingFileWatcher struct {
	fakeWatcher
	added []string
}

func (w *recordingFileWatcher) open() (fileWatcher, error) {
	w.fakeWatcher = make(fakeWatcher)
	w.added = w.added[:0]
	return w, nil
}

func (w *recordingFileWatcher) Add(path string) error {
	w.added = append(w.added, path)
	return nil
}

type devWatcherClock struct {
	clock.RealClock
	tick chan time.Time
}

func (c devWatcherClock) After(time.Duration) <-chan time.Time { return c.tick }

type devWatcherBenchmark struct {
	files   recordingFileWatcher
	watcher *devWatcher
	clock   devWatcherClock
	ctx     context.Context
}

func startDevWatcherBenchmark(t testing.TB, manifest manifestSpec) *devWatcherBenchmark {
	t.Helper()
	f := &devWatcherBenchmark{clock: devWatcherClock{tick: make(chan time.Time, 1)}}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	f.ctx = ctx
	t.Cleanup(cancel)
	var err error
	f.watcher, err = newDevWatcher(manifest, f.files.open, f.clock, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.watcher.Close() })
	return f
}

func (f *devWatcherBenchmark) change(t testing.TB, event fsnotify.Event, manifest bool, roots sets.Set[string]) {
	t.Helper()
	select {
	case f.files.fakeWatcher <- event:
	case <-f.ctx.Done():
		t.Fatalf("send %v: %v", event, f.ctx.Err())
	}
	f.clock.tick <- time.Time{}
	select {
	case got := <-f.watcher.changes:
		if got.manifest != manifest || !got.contexts.Equal(roots) {
			t.Fatalf("%v changed manifest=%t, roots=%v, want manifest=%t, roots=%v", event, got.manifest, sets.List(got.contexts), manifest, sets.List(roots))
		}
	case <-f.ctx.Done():
		t.Fatalf("wait for %v: %v", event, f.ctx.Err())
	}
}

func BenchmarkDevWatcher(b *testing.B) {
	for _, size := range []int{8, 64, 512} {
		b.Run(fmt.Sprintf("Apps=%d", size), func(b *testing.B) {
			project := b.TempDir()
			benchmarkWatchDir(b, filepath.Join(project, ".git"))
			manifest := manifestSpec{file: filepath.Join(project, manifestFileName)}
			dirs := sets.New(project)
			for i := range size - 1 {
				path := filepath.Join(project, fmt.Sprintf("app-%04d", i))
				benchmarkWatchDir(b, path)
				manifest.Apps = append(manifest.Apps, manifestApp{Path: path})
				dirs.Insert(path)
			}
			outer := manifest.Apps[0].Path
			inner := filepath.Join(outer, "nested")
			benchmarkWatchDir(b, inner)
			if err := os.WriteFile(filepath.Join(inner, "server.json"), nil, 0o644); err != nil {
				b.Fatal(err)
			}
			manifest.Apps = append(manifest.Apps, manifestApp{Path: inner})
			dirs.Insert(inner)
			b.Run("Initialize", func(b *testing.B) { benchmarkWatchInit(b, manifest, dirs) })
			b.Run("Match", func(b *testing.B) {
				f := startDevWatcherBenchmark(b, manifest)
				path := filepath.Join(inner, "server.json")
				roots := sets.New(outer, inner)
				b.ReportAllocs()
				for b.Loop() {
					f.change(b, fsnotify.Event{Name: path, Op: fsnotify.Write}, true, roots)
				}
			})
		})
	}

	for _, size := range []int{32, 256, 2048} {
		b.Run(fmt.Sprintf("Dirs=%d", size), func(b *testing.B) {
			project := b.TempDir()
			benchmarkWatchDir(b, filepath.Join(project, ".git"))
			root := filepath.Join(project, "app")
			parent := filepath.Join(root, "added")
			benchmarkWatchDir(b, parent)
			manifest := manifestSpec{file: filepath.Join(project, manifestFileName), Apps: []manifestApp{{Path: root}}}
			dirs := sets.New(project, root, parent)
			for i := range size {
				path := filepath.Join(root, fmt.Sprintf("dir-%04d", i))
				benchmarkWatchDir(b, path)
				if err := os.WriteFile(filepath.Join(path, "file"), nil, 0o644); err != nil {
					b.Fatal(err)
				}
				dirs.Insert(path)
			}
			b.Run("Initialize", func(b *testing.B) { benchmarkWatchInit(b, manifest, dirs) })
			b.Run("Create", func(b *testing.B) {
				f := startDevWatcherBenchmark(b, manifest)
				created := filepath.Join(parent, "new")
				children := []string{created, filepath.Join(created, "child"), filepath.Join(created, "child", "leaf")}
				benchmarkWatchDir(b, children[len(children)-1])
				if err := os.WriteFile(filepath.Join(children[len(children)-1], "file"), nil, 0o644); err != nil {
					b.Fatal(err)
				}
				roots := sets.New(root)
				b.ReportAllocs()
				for b.Loop() {
					f.files.added = f.files.added[:0]
					f.change(b, fsnotify.Event{Name: created, Op: fsnotify.Create}, false, roots)
					for _, path := range children {
						if !slices.Contains(f.files.added, path) {
							b.Fatalf("missing directory registration for %s", path)
						}
					}
				}
				b.ReportMetric(float64(len(f.files.added)), "watch-adds/op")
			})
		})
	}
}

func benchmarkWatchDir(b *testing.B, path string) {
	b.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		b.Fatal(err)
	}
}

func benchmarkWatchInit(b *testing.B, manifest manifestSpec, want sets.Set[string]) {
	var files recordingFileWatcher
	b.ReportAllocs()
	for b.Loop() {
		w, err := newDevWatcher(manifest, files.open, clock.RealClock{}, nil)
		if err != nil {
			b.Fatal(err)
		}
		if err := w.Close(); err != nil {
			b.Fatal(err)
		}
	}
	if got := sets.New(files.added...); !got.Equal(want) {
		b.Fatalf("registered %v, want %v", sets.List(got), sets.List(want))
	}
	b.ReportMetric(float64(len(files.added)), "watch-adds/op")
}
