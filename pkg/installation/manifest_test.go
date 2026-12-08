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
	for _, test := range []struct{ name, fields, want string }{
		{name: "missing source", fields: "path: ''", want: "declare exactly one of path or image"},
		{name: "absolute path", fields: "path: /app", want: "relative directory"},
		{name: "registry source", fields: "path: ./alpha\nregistry: {name: io.github.acme/app, version: '1.0.0'}", want: "unknown field registry"},
		{name: "remote source", fields: "path: ./alpha\nremote: {url: https://mcp.example/mcp}", want: "unknown field remote"},
		{name: "run field", fields: "path: ./alpha\nrun: {transport: {type: stdio}}", want: "unknown field run"},
		{name: "headers field", fields: "path: ./alpha\nheaders: {Authorization: secret}", want: "unknown field headers"},
		{name: "oauth field", fields: "path: ./alpha\noauth: {clientID: id}", want: "unknown field oauth"},
		{name: "tagged image", fields: "image: ghcr.io/acme/alpha:latest\nport: 3000", want: "sha256 digest"},
		{name: "registry that is not HTTPS", fields: "path: ./alpha\nregistries: ['http://registry.example']", want: "HTTPS"},
		{name: "env without image", fields: "path: ./alpha\nenv: {API_KEY: {secret: API_KEY}}", want: "env requires image"},
		{name: "env secret named for another variable", fields: "image: ghcr.io/acme/alpha@sha256:" + strings.Repeat("a", 64) + "\nenv: {API_KEY: {secret: TOKEN}}", want: "env.API_KEY secret must be API_KEY"},
	} {
		t.Run(test.name, func(t *testing.T) {
			manifest := "apps:\n  - name: alpha\n    access: {server: {}}\n    " +
				strings.ReplaceAll(test.fields, "\n", "\n    ")
			if _, err := parseManifest([]byte(manifest), "fixture"); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("parseManifest = %v, want %q", err, test.want)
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
