package installation

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/opencontainers/go-digest"

	"github.com/holon-sh/protocol/runtimecontract"
)

func BenchmarkOverlayPlan(b *testing.B) {
	for _, packages := range []int{1_000, 8_000, 32_000} {
		b.Run(fmt.Sprintf("packages=%d", packages), func(b *testing.B) {
			root, want, size := benchmarkOverlayRecipe(b, packages)
			b.ReportAllocs()
			b.SetBytes(size)
			b.Logf("%d input bytes, %s", size, want)
			for b.Loop() {
				plan, err := overlayPlan(root, "server.py", true)
				if err != nil {
					b.Fatal(err)
				}
				if plan.Install.Inputs != want {
					b.Fatalf("install inputs = %s, want %s", plan.Install.Inputs, want)
				}
			}
		})
	}
}

func BenchmarkPackSource(b *testing.B) {
	for _, packages := range []int{1_000, 8_000, 32_000} {
		b.Run(fmt.Sprintf("packages=%d", packages), func(b *testing.B) {
			root, want, size := benchmarkOverlayRecipe(b, packages)
			app := manifestApp{Name: "analytics", Path: root}
			b.ReportAllocs()
			b.SetBytes(size)
			var packed packedSource
			for b.Loop() {
				var err error
				packed, err = packSource(b.Context(), app, root, nil)
				if err != nil {
					b.Fatal(err)
				}
			}
			data, err := os.ReadFile(filepath.Join(root, runtimecontract.PlanFile))
			if err != nil {
				b.Fatal(err)
			}
			var plan runtimecontract.Plan
			if err := json.Unmarshal(data, &plan); err != nil {
				b.Fatal(err)
			}
			if plan.Install.Inputs != want || packed.key == "" {
				b.Fatalf("install inputs = %s, want %s, source key = %s", plan.Install.Inputs, want, packed.key)
			}
			b.Logf("%d input bytes, %s, source key %s", size, want, packed.key)
		})
	}
}

func benchmarkOverlayRecipe(b *testing.B, packages int) (root, want string, size int64) {
	b.Helper()
	root = b.TempDir()
	for name, text := range map[string]string{
		".python-version": "3.13\n",
		"pyproject.toml":  "[project]\nname = \"analytics\"\nversion = \"1.0.0\"\n",
		".npmrc":          "strict-peer-dependencies=true\n",
		"package.json":    `{"name":"analytics","private":true,"packageManager":"pnpm@10.0.0","scripts":{"build":"vite build"}}`,
		"server.py":       "from mcp.server.fastmcp import FastMCP\nmcp = FastMCP(\"analytics\")\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	benchmarkOverlayLock(b, filepath.Join(root, "uv.lock"), packages,
		"version = 1\nrevision = 3\nrequires-python = \">=3.13\"\n",
		"\n[[package]]\nname = \"analytics-dependency-%[1]06d\"\nversion = \"1.0.0\"\nsource = { registry = \"https://pypi.org/simple\" }\n")
	benchmarkOverlayLock(b, filepath.Join(root, "pnpm-lock.yaml"), packages,
		"lockfileVersion: '9.0'\n\npackages:\n",
		"\n  analytics-dependency-%[1]06d@1.0.0:\n    resolution: {tarball: https://registry.npmjs.org/analytics-dependency-%[1]06d/-/analytics-dependency-%[1]06d-1.0.0.tgz}\n")

	legacy := digest.SHA256.Digester()
	for _, name := range []string{".python-version", "pyproject.toml", "uv.lock", ".npmrc", "package.json", "pnpm-lock.yaml"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			b.Fatal(err)
		}
		_, _ = fmt.Fprintf(legacy.Hash(), "%s\x00%d\x00%s", name, len(data), data)
		size += int64(len(data))
	}
	return root, legacy.Digest().String(), size
}

func benchmarkOverlayLock(b *testing.B, path string, packages int, header, entry string) {
	b.Helper()
	file, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	defer file.Close()
	writer := bufio.NewWriter(file)
	_, _ = writer.WriteString(header)
	for i := range packages {
		if _, err := fmt.Fprintf(writer, entry, i); err != nil {
			b.Fatal(err)
		}
	}
	if err := writer.Flush(); err != nil {
		b.Fatal(err)
	}
}
