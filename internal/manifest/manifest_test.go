package manifest

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
)

func TestParseOptionalApps(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "holon.yaml")

	got, err := Parse([]byte("origin: chakra.holon.tools\n"), file)
	if err != nil {
		t.Fatalf("Parse origin-only manifest: %v", err)
	}
	if got.Origin != "chakra.holon.tools" || len(got.Apps) != 0 {
		t.Fatalf("got = %+v", got)
	}

	if _, err := Parse([]byte("{}\n"), file); err == nil || !strings.Contains(err.Error(), "origin or at least one app") {
		t.Fatalf("empty manifest err = %v", err)
	}
	if _, err := Parse([]byte("origin: http://bad/path\n"), file); err == nil || !strings.Contains(err.Error(), "origin") {
		t.Fatalf("invalid origin-only manifest err = %v", err)
	}
}

func TestDiscoverApps(t *testing.T) {
	t.Run("single app uses descriptor tail over checkout directory name", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "checkout-123")
		testfiles.Write(t, dir, map[string]string{
			"server.json": `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders"}`,
		})
		got, err := DiscoverApps(dir)
		if err != nil {
			t.Fatalf("DiscoverApps: %v", err)
		}
		want := []App{{Name: "orders", Path: dir}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got = %+v, want %+v", got, want)
		}
	})

	t.Run("single app without a descriptor is named by its project", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "checkout-123")
		testfiles.Write(t, dir, map[string]string{
			"package.json":  `{"name":"@acme/orders_api","dependencies":{"@modelcontextprotocol/server":"^2.6.0"}}`,
			"src/server.ts": "",
		})
		got, err := DiscoverApps(dir)
		if want := []App{{Name: "orders-api", Path: dir}}; err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("got = %+v, %v; want %+v", got, err, want)
		}
		testfiles.Write(t, dir, map[string]string{"other/server.json": `{"name":"io.github.acme/other","version":"1.0.0"}`})
		if _, err := DiscoverApps(dir); err == nil || !strings.Contains(err.Error(), "list the ones to run") {
			t.Fatalf("with another app in a folder err = %v", err)
		}

		goDir := filepath.Join(t.TempDir(), "checkout-456")
		testfiles.Write(t, goDir, map[string]string{
			"go.mod":       "module example.com/orders_api\n\ngo 1.27.0\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n",
			"package.json": `{"name":"web","private":true}`,
			"server.go":    "package main\n",
		})
		got, err = DiscoverApps(goDir)
		if want := []App{{Name: "orders-api", Path: goDir}}; err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("go single app = %+v, %v; want %+v", got, err, want)
		}
	})

	t.Run("single app falls back to bare name and directory name", func(t *testing.T) {
		bareDir := filepath.Join(t.TempDir(), "checkout-1")
		testfiles.Write(t, bareDir, map[string]string{
			"server.json": `{"name":"billing","version":"1.0.0","description":"Billing"}`,
		})
		got, err := DiscoverApps(bareDir)
		if err != nil || !reflect.DeepEqual(got, []App{{Name: "billing", Path: bareDir}}) {
			t.Fatalf("bare name = %+v, %v", got, err)
		}

		fallbackDir := filepath.Join(t.TempDir(), "my-app")
		testfiles.Write(t, fallbackDir, map[string]string{
			"server.json": `{"name":"io.github.acme/auth","version":"1.0.0","description":"Reserved tail"}`,
		})
		got, err = DiscoverApps(fallbackDir)
		if err != nil || !reflect.DeepEqual(got, []App{{Name: "my-app", Path: fallbackDir}}) {
			t.Fatalf("fallback = %+v, %v", got, err)
		}

		badDir := filepath.Join(t.TempDir(), "auth")
		testfiles.Write(t, badDir, map[string]string{
			"server.json": `{"name":"io.github.acme/auth","version":"1.0.0","description":"Reserved both"}`,
		})
		if _, err := DiscoverApps(badDir); err == nil {
			t.Fatal("DiscoverApps accepted reserved app name")
		}
	})

	t.Run("single app rejects symlinked server.json", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "real.json")
		appDir := filepath.Join(root, "orders")
		testfiles.Write(t, root, map[string]string{"real.json": `{"name":"io.github.acme/orders","version":"1.0.0"}`})
		if err := os.MkdirAll(appDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(appDir, "server.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := DiscoverApps(appDir); err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("symlink err = %v", err)
		}
	})

	t.Run("multi app skips hidden, node_modules, invalid, non-dir, and symlinked entries", func(t *testing.T) {
		root := t.TempDir()
		testfiles.Write(t, root, map[string]string{
			"alpha/server.json":        `{"name":"io.github.acme/alpha","version":"1.0.0"}`,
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
			"gamma/go.mod":             "module example.com/gamma\n\ngo 1.27.0\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n",
			"delta/server.go":          "package main\n",
			"delta/go.mod":             "module example.com/delta\n\ngo 1.27.0\n\nrequire github.com/modelcontextprotocol/go-sdk v1.9.1\n",
			".hidden/server.json":      `{"name":"io.github.acme/hidden","version":"1.0.0"}`,
			"node_modules/server.json": `{"name":"io.github.acme/mod","version":"1.0.0"}`,
			"Bad_Name/server.json":     `{"name":"io.github.acme/bad","version":"1.0.0"}`,
			"auth/server.json":         `{"name":"io.github.acme/auth","version":"1.0.0"}`,
			"empty/README.md":          "not an app",
			"plain-file":               "not a dir",
		})
		if err := os.Symlink(filepath.Join(root, "alpha"), filepath.Join(root, "linked-dir")); err != nil {
			t.Fatal(err)
		}
		linkedDesc := filepath.Join(root, "linked-desc")
		if err := os.MkdirAll(linkedDesc, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "alpha", "server.json"), filepath.Join(linkedDesc, "server.json")); err != nil {
			t.Fatal(err)
		}
		got, err := DiscoverApps(root)
		if err != nil {
			t.Fatalf("DiscoverApps: %v", err)
		}
		want := []App{
			{Name: "alpha", Path: filepath.Join(root, "alpha")},
			{Name: "beta", Path: filepath.Join(root, "beta")},
			{Name: "delta", Path: filepath.Join(root, "delta")},
			{Name: "gamma", Path: filepath.Join(root, "gamma")},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got = %+v, want %+v", got, want)
		}
	})

	t.Run("nested server directory under single app is not treated as multi-app", func(t *testing.T) {
		root := t.TempDir()
		testfiles.Write(t, root, map[string]string{
			"package.json":       `{"type":"module"}`,
			"server/server.json": `{"name":"io.github.acme/orders","version":"1.0.0"}`,
		})
		got, err := DiscoverApps(root)
		if err != nil || len(got) != 0 {
			t.Fatalf("nested server = %+v, %v; want empty", got, err)
		}
	})
}
