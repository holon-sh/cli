package installation

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/protocol"
)

func BenchmarkSelectDeclaredApps(b *testing.B) {
	for _, size := range []int{32, 128, 512} {
		b.Run(fmt.Sprintf("apps=%d", size), func(b *testing.B) {
			manifest := manifestSpec{file: manifestFileName}
			var names []string
			for i := range size {
				name := fmt.Sprintf("app-%04d", i)
				manifest.Apps = append(manifest.Apps, manifestApp{Name: name})
				names = append(names, name)
			}
			slices.Reverse(names)

			b.ReportAllocs()
			var selected []string
			for b.Loop() {
				var err error
				selected, err = manifest.selectApps(names)
				if err != nil {
					b.Fatal(err)
				}
			}
			if !slices.Equal(selected, names) {
				b.Fatalf("selected %v, want %v", selected, names)
			}
		})
	}
}

func BenchmarkResolveManifestGraph(b *testing.B) {
	for _, shape := range []struct {
		name    string
		parents int
	}{{"sparse", 1}, {"denser", 16}} {
		for _, size := range []int{32, 128, 512} {
			b.Run(fmt.Sprintf("%s/apps=%d", shape.name, size), func(b *testing.B) {
				b.Chdir(b.TempDir())
				manifest := manifestSpec{access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}
				var names, installed []string
				var dependencies [][]string
				for i := range size {
					name := fmt.Sprintf("app-%04d", i)
					external := fmt.Sprintf("installed-%04d", i)
					required := append(slices.Clone(names[max(0, i-shape.parents):]), external)
					requires := make(map[string]mcpregistry.Requirement, len(required))
					for _, dependency := range required {
						requires[dependency] = mcpregistry.Requirement{}
					}
					document := descriptorDocument(name)
					delete(document, "packages")
					document["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{
						"sh.holon": map[string]any{"requires": requires},
					}}
					data, err := json.Marshal(document)
					if err != nil {
						b.Fatal(err)
					}
					if err := os.Mkdir(name, 0o755); err != nil {
						b.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(name, "server.json"), data, 0o644); err != nil {
						b.Fatal(err)
					}
					manifest.Apps = append(manifest.Apps, manifestApp{Name: name, Path: name})
					names = append(names, name)
					installed = append(installed, external)
					dependencies = append(dependencies, required)
				}
				slices.Reverse(manifest.Apps)

				b.ReportAllocs()
				var resolved manifestSpec
				for b.Loop() {
					var err error
					resolved, err = resolveManifestGraph(b.Context(), manifest)
					if err != nil {
						b.Fatal(err)
					}
				}
				if len(resolved.Apps) != size {
					b.Fatalf("resolved %d apps, want %d", len(resolved.Apps), size)
				}
				for i, app := range resolved.Apps {
					if app.resolved.Name != names[i] || !slices.Equal(app.resolved.Requires, dependencies[i]) {
						b.Fatalf("resolved %s with dependencies %v, want %s with %v",
							app.resolved.Name, app.resolved.Requires, names[i], dependencies[i])
					}
				}
				if got := resolved.installed(); !slices.Equal(got, installed) {
					b.Fatalf("installed %v, want %v", got, installed)
				}
			})
		}
	}
}
