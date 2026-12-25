package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
)

func TestDiscoverApps(t *testing.T) {
	descriptor := func(name string) string { return `{"name":"` + name + `","version":"1.0.0"}` }
	goMod := func(name, sdk string) string {
		return "module example.com/" + name + "\n\ngo 1.27.0\n\nrequire github.com/" + sdk + "\n"
	}
	project := map[string]string{
		"package.json":  `{"name":"@acme/orders_api","dependencies":{"@modelcontextprotocol/server":"^2.6.0"}}`,
		"src/server.ts": "",
	}
	for _, tc := range []struct {
		name, dir     string
		files, links  map[string]string
		want, wantErr string
	}{
		{name: "a descriptor names the app over its folder", dir: "checkout-123", files: map[string]string{"server.json": descriptor("io.github.acme/orders")}, want: "orders:."},
		{name: "a project names an app without a descriptor", dir: "checkout-123", files: project, want: "orders-api:."},
		{name: "a Go module names an app without a descriptor", dir: "checkout-456", files: map[string]string{"go.mod": goMod("orders_api", "holon-sh/sdk-go v0.0.1"), "package.json": `{"name":"web","private":true}`, "server.go": "package main\n"}, want: "orders-api:."},
		{name: "a bare descriptor name", dir: "checkout-1", files: map[string]string{"server.json": descriptor("billing")}, want: "billing:."},
		{name: "a folder names an app whose descriptor cannot", dir: "my-app", files: map[string]string{"server.json": descriptor("io.github.acme/auth")}, want: "my-app:."},
		{name: "a reserved name", dir: "auth", files: map[string]string{"server.json": descriptor("io.github.acme/auth")}, wantErr: "cannot derive a valid app name"},
		{name: "an app in a folder of an app without a descriptor", dir: "orders", files: map[string]string{"other/server.json": descriptor("io.github.acme/other"), "package.json": project["package.json"], "src/server.ts": ""}, wantErr: "list the ones to run"},
		{name: "a symlinked descriptor", dir: "orders", files: map[string]string{"real.json": descriptor("io.github.acme/orders")}, links: map[string]string{"server.json": "real.json"}, wantErr: "regular file"},
		{name: "the server folder of a project", dir: "orders", files: map[string]string{"package.json": `{"type":"module"}`, "server/server.json": descriptor("io.github.acme/orders")}},
		{
			name: "only folders that are apps", dir: "project", want: "alpha:alpha beta:beta delta:delta gamma:gamma",
			files: map[string]string{
				"alpha/server.json":        descriptor("io.github.acme/alpha"),
				"beta/server.py":           "",
				"beta/server.go":           "",
				"beta/pyproject.toml":      "[project]\ndependencies = [\"holon-sh==0.0.1\"]\n",
				"dist/server.js":           "import { McpServer } from \"@modelcontextprotocol/server\";\n",
				"site/server.ts":           "import { apps } from \"#holon-sh\";\n",
				"site/package.json":        `{"dependencies":{"holon-sh":"^0.0.1"},"overrides":{"@modelcontextprotocol/server":"2.6.0"}}`,
				"tool/server.go":           "package main\n",
				"tool/package.json":        `{"dependencies":{"@modelcontextprotocol/server":"^2.6.0"}}`,
				"plain/server.go":          "package main\n",
				"plain/go.mod":             "module example.com/plain\n\ngo 1.27.0\n",
				"gamma/server.go":          "package main\n",
				"gamma/go.mod":             goMod("gamma", "holon-sh/sdk-go v0.0.1"),
				"delta/server.go":          "package main\n",
				"delta/go.mod":             goMod("delta", "modelcontextprotocol/go-sdk v1.9.1"),
				".hidden/server.json":      descriptor("io.github.acme/hidden"),
				"node_modules/server.json": descriptor("io.github.acme/mod"),
				"Bad_Name/server.json":     descriptor("io.github.acme/bad"),
				"auth/server.json":         descriptor("io.github.acme/auth"),
				"linked-desc/README.md":    "not an app",
				"plain-file":               "not a dir",
			},
			links: map[string]string{"linked-dir": "alpha", "linked-desc/server.json": "../alpha/server.json"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), tc.dir)
			testfiles.Write(t, dir, tc.files)
			for name, target := range tc.links {
				if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			apps, err := DiscoverApps(dir)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			var got []string
			for _, app := range apps {
				relative, _ := filepath.Rel(dir, app.Path)
				got = append(got, app.Name+":"+relative)
			}
			if err != nil || strings.Join(got, " ") != tc.want {
				t.Fatalf("got = %v, %v; want %s", got, err, tc.want)
			}
		})
	}
}
