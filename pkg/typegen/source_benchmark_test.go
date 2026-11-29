package typegen

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func BenchmarkSnapshotSource(b *testing.B) {
	for _, shape := range []struct {
		name                             string
		branches, depth, patterns, files int
	}{
		{"dirs/32", 8, 4, 12, 8},
		{"dirs/128", 32, 4, 12, 8},
		{"dirs/384", 96, 4, 12, 8},
		{"depth/2", 12, 2, 12, 8},
		{"depth/8", 12, 8, 12, 8},
		{"depth/20", 12, 20, 12, 8},
		{"patterns/0", 12, 4, 0, 8},
		{"patterns/4", 12, 4, 4, 8},
		{"patterns/32", 12, 4, 32, 8},
		{"patterns/128", 12, 4, 128, 8},
		{"files/4", 12, 4, 12, 4},
		{"files/16", 12, 4, 12, 16},
		{"files/64", 12, 4, 12, 64},
	} {
		b.Run(shape.name, func(b *testing.B) {
			root, want := snapshotBenchmarkFixture(b, shape.branches, shape.depth, shape.patterns, shape.files)
			b.ReportAllocs()
			for b.Loop() {
				got, err := SnapshotSource("app", root, "")
				if err != nil || got != want {
					b.Fatalf("SnapshotSource = %q, %v, want %q, nil", got, err, want)
				}
			}
		})
	}
}

func snapshotBenchmarkFixture(b *testing.B, branches, depth, patterns, files int) (root, digest string) {
	checkout := b.TempDir()
	root = filepath.Join(checkout, "app")
	source := map[string]string{}
	write := func(path, content string, included bool) {
		b.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			b.Fatal(err)
		}
		if included {
			source[path] = content
		}
	}

	var ignores strings.Builder
	ignores.WriteString("git-skipped.txt\n")
	for i := 1; i < patterns; i++ {
		fmt.Fprintf(&ignores, "/unused-%03d.tmp\n", i)
	}
	write(filepath.Join(checkout, ".git"), "gitdir: elsewhere\n", false)
	if patterns > 0 {
		write(filepath.Join(checkout, ".gitignore"), ignores.String(), false)
		write(filepath.Join(root, ".gitignore"), ignores.String(), true)
	}
	write(filepath.Join(root, ".dockerignore"), "**/docker-skipped.txt\n", true)

	var modules strings.Builder
	for branch := range branches {
		dir := filepath.Join(root, fmt.Sprintf("branch-%03d", branch))
		for level := range depth {
			if level > 0 {
				dir = filepath.Join(dir, "src")
			}
			if patterns > 0 {
				write(filepath.Join(dir, ".gitignore"), ignores.String(), true)
			}
		}
		modulePath, err := filepath.Rel(checkout, dir)
		if err != nil {
			b.Fatal(err)
		}
		fmt.Fprintf(&modules, "[submodule \"branch-%03d\"]\n\tpath = %s\n", branch, filepath.ToSlash(modulePath))
		write(filepath.Join(dir, ".git"), "gitdir: elsewhere\n", false)
		if patterns > 0 {
			write(filepath.Join(dir, "git-skipped.txt"), "excluded by Git\n", false)
		}
		write(filepath.Join(dir, "docker-skipped.txt"), "excluded by Docker\n", false)
		for i := range files {
			write(filepath.Join(dir, fmt.Sprintf("source-%03d.txt", i)), "application source\n", true)
		}
	}
	write(filepath.Join(checkout, ".gitmodules"), modules.String(), false)

	hash := sha256.New()
	for _, path := range slices.Sorted(maps.Keys(source)) {
		info, err := os.Stat(path)
		if err != nil {
			b.Fatal(err)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			b.Fatal(err)
		}
		data := source[path]
		fmt.Fprintf(hash, "%s\x00%d\x00%d\x00", filepath.ToSlash(rel), info.Mode(), len(data))
		_, _ = io.WriteString(hash, data)
	}
	return root, hex.EncodeToString(hash.Sum(nil))
}
