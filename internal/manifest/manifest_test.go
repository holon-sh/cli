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
	project := func(name string) map[string]string {
		return map[string]string{"package.json": `{"name":"` + name + `","dependencies":{"@modelcontextprotocol/server":"^2.6.0"}}`, "src/app.ts": ""}
	}
	python := "[project]\ndependencies = [\"holon-sh==0.0.1\"]\n"
	for _, tc := range []struct {
		name, dir     string
		files, links  map[string]string
		want, wantErr string
	}{
		{name: "a project names its app over its folder", dir: "checkout-123", files: project("@acme/orders_api"), want: "orders-api:."},
		{name: "a Go module names its app", dir: "checkout-456", files: map[string]string{"go.mod": goMod("orders_api", "holon-sh/sdk-go v0.0.1"), "package.json": `{"name":"web","private":true}`, "server.go": "package main\n"}, want: "orders-api:."},
		{name: "a folder names an app whose project cannot", dir: "my-app", files: project("@acme/auth"), want: "my-app:."},
		{name: "a descriptor names the app over its project, and over the apps in its folder", dir: "checkout-123", files: map[string]string{"server.json": descriptor("io.github.acme/orders"), "package.json": `{"name":"web"}`, "server.js": "", "other/server.py": "", "other/pyproject.toml": python}, want: "orders:."},
		{name: "a descriptor beside no entry", dir: "orders", files: map[string]string{"server.json": descriptor("io.github.acme/orders")}},
		{name: "a symlinked descriptor", dir: "orders", files: map[string]string{"real.json": descriptor("io.github.acme/orders"), "server.py": ""}, links: map[string]string{"server.json": "real.json"}, wantErr: "regular file"},
		{name: "a reserved name", dir: "auth", files: project("@acme/auth"), wantErr: "cannot derive a valid app name"},
		{name: "an app in a folder of an app", dir: "orders", files: map[string]string{"other/server.py": "", "other/pyproject.toml": python, "server.py": "", "pyproject.toml": python}, wantErr: "list the ones to run"},
		{
			name: "only folders that are apps", dir: "project", want: "alpha:alpha beta:beta delta:delta gamma:gamma",
			files: map[string]string{
				"alpha/server.py":             "",
				"alpha/server.json":           descriptor("io.github.acme/alpha"),
				"beta/app.py":                 "",
				"beta/server.go":              "",
				"beta/pyproject.toml":         python,
				"dist/server.js":              "import { McpServer } from \"@modelcontextprotocol/server\";\n",
				"site/server.ts":              "import { apps } from \"#holon-sh\";\n",
				"site/package.json":           `{"dependencies":{"holon-sh":"^0.0.1"},"overrides":{"@modelcontextprotocol/server":"2.6.0"}}`,
				"tool/server.go":              "package main\n",
				"tool/package.json":           `{"dependencies":{"@modelcontextprotocol/server":"^2.6.0"}}`,
				"plain/server.go":             "package main\n",
				"plain/go.mod":                "module example.com/plain\n\ngo 1.27.0\n",
				"gamma/app.go":                "package main\n",
				"gamma/go.mod":                goMod("gamma", "holon-sh/sdk-go v0.0.1"),
				"delta/server.go":             "package main\n",
				"delta/go.mod":                goMod("delta", "modelcontextprotocol/go-sdk v1.9.1"),
				".hidden/server.py":           "",
				".hidden/pyproject.toml":      python,
				"node_modules/server.py":      "",
				"node_modules/pyproject.toml": python,
				"Bad_Name/server.py":          "",
				"Bad_Name/pyproject.toml":     python,
				"auth/server.py":              "",
				"auth/pyproject.toml":         python,
				"plain-file":                  "not a dir",
			},
			links: map[string]string{"linked-dir": "beta"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), tc.dir)
			testfiles.Write(t, dir, tc.files)
			for name, target := range tc.links {
				testfiles.OK(t, os.Symlink(target, filepath.Join(dir, name)))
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
