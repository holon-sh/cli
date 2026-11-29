package typegen

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/holon-sh/cli/pkg/recipe"
	"github.com/holon-sh/protocol/runtimecontract"
)

func BenchmarkRecipeRead(b *testing.B) {
	for _, files := range []int{32, 256, 2048} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			dir := recipeBenchmarkSource(b, files, 0)
			source := os.DirFS(dir)
			var got recipe.Recipe
			var err error
			b.ReportAllocs()
			for b.Loop() {
				got, err = recipe.Read(source)
				if err != nil {
					b.Fatal(err)
				}
			}
			checkBenchmarkRecipe(b, got)
		})
	}
}

func BenchmarkProjectRecipe(b *testing.B) {
	run := func(b *testing.B, files, payloadMiB int) {
		dir := recipeBenchmarkSource(b, files, payloadMiB)
		var got recipe.Recipe
		var err error
		b.ReportAllocs()
		for b.Loop() {
			got, err = projectRecipe(dir)
			if err != nil {
				b.Fatal(err)
			}
		}
		checkBenchmarkRecipe(b, got)
	}
	for _, files := range []int{32, 256, 2048} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) { run(b, files, 0) })
	}
	for _, payloadMiB := range []int{1, 8, 32} {
		b.Run(fmt.Sprintf("payloadMiB=%d", payloadMiB), func(b *testing.B) { run(b, 32, payloadMiB) })
	}
}

func recipeBenchmarkSource(b *testing.B, files, payloadMiB int) string {
	b.Helper()
	dir := b.TempDir()
	write := func(name, value string) {
		b.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	write("manifest.json", `{"scripts":{"build":"vite build"}}`)
	write("pyproject.toml", "[project]\nname = 'fixture'\n")
	write("uv.lock", "version = 1\n")
	write("pnpm-lock.yaml", "lockfileVersion: '9.0'\n")
	if err := os.Symlink("manifest.json", filepath.Join(dir, "package.json")); err != nil {
		b.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "src"), 0o755); err != nil {
		b.Fatal(err)
	}
	write("src/package.json", `{}`)
	data := make([]byte, 1024)
	for i := range data {
		data[i] = byte(i)
	}
	for i := range files {
		write(fmt.Sprintf("src/file-%04d.txt", i), string(data))
	}
	if payloadMiB > 0 {
		file, err := os.Create(filepath.Join(dir, "src", "payload.bin"))
		if err != nil {
			b.Fatal(err)
		}
		defer file.Close()
		chunk := make([]byte, 64*1024)
		for i := range chunk {
			chunk[i] = byte(i)
		}
		for range payloadMiB * 16 {
			if _, err := file.Write(chunk); err != nil {
				b.Fatal(err)
			}
		}
	}
	return dir
}

func checkBenchmarkRecipe(b *testing.B, got recipe.Recipe) {
	b.Helper()
	want := recipe.Recipe{
		Inputs:  []string{"pyproject.toml", "uv.lock", "package.json", "pnpm-lock.yaml", "src/package.json"},
		Install: [][]string{{"uv", "sync"}, {"pnpm", "install"}},
		Build:   [][]string{{"pnpm", "run", "build"}},
		Serve:   []string{".venv/bin/python", "-m", "holon.serve"},
		Deploy: recipe.Deploy{
			Install: [][]string{{"uv", "sync", "--locked", "--no-dev"}, {"pnpm", "install", "--frozen-lockfile"}},
			Build:   [][]string{{"pnpm", "run", "build"}, {"rm", "-rf", "node_modules"}},
			Freeze:  runtimecontract.Freeze{Dependencies: []string{".venv"}},
		},
	}
	if !reflect.DeepEqual(got, want) {
		b.Fatalf("recipe = %+v, want %+v", got, want)
	}
}
