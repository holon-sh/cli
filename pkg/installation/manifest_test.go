package installation

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
)

const manifestFixture = `
apps:
  - name: alpha
    access: {server: {}}
    path: ./alpha
  - name: beta
    access: {server: {}}
    path: ./beta
`

func TestManifestRejectsInvalidDeclarations(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, fields string }{
		{name: "missing source", fields: "path: ''"},
		{name: "absolute path", fields: "path: /app"},
		{name: "registry source", fields: "registry: {name: io.github.acme/app, version: '1.0.0'}"},
		{name: "remote source", fields: "remote: {url: https://mcp.example/mcp}"},
		{name: "tagged image", fields: "image: ghcr.io/acme/alpha:latest\nport: 3000"},
	} {
		t.Run(test.name, func(t *testing.T) {
			manifest := "apps:\n  - name: alpha\n    access: {server: {}}\n    " +
				strings.ReplaceAll(test.fields, "\n", "\n    ")
			if _, err := parseManifest([]byte(manifest), "fixture"); err == nil {
				t.Fatal("accepted an invalid declaration")
			}
		})
	}
	if _, err := parseManifest([]byte(strings.Replace(manifestFixture, "name: alpha", "name: api", 1)), "fixture"); err == nil {
		t.Fatal("accepted a reserved app name")
	}
}

func TestManifestFileDefaults(t *testing.T) {
	for _, test := range []struct {
		files []string
		want  string
	}{
		{files: []string{manifestFileName, "holon.yml"}, want: manifestFileName},
		{files: []string{"holon.yml"}, want: "holon.yml"},
	} {
		t.Run(test.want, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			for _, file := range test.files {
				testfiles.Write(t, root, map[string]string{file: manifestFixture})
			}
			manifest, err := resolveManifestFile("")
			if err != nil || filepath.Base(manifest.file) != test.want {
				t.Fatalf("read %q: %v, want %s", manifest.file, err, test.want)
			}
		})
	}
}
