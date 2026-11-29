package scaffold

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func BenchmarkDetect(b *testing.B) {
	for _, size := range []int{0, 3, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("entries=%d", size), func(b *testing.B) {
			dir := b.TempDir()
			manifests := []string{"go.mod", "pyproject.toml", "package.json"}
			existing := size > 0
			if existing {
				for _, name := range manifests {
					if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
						b.Fatal(err)
					}
				}
				for i := size - len(manifests) - 1; i >= 0; i-- {
					name := fmt.Sprintf("file-%05d.txt", i)
					if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
						b.Fatal(err)
					}
				}
			}

			want := []string{"go", "py", "ts"}
			b.ReportAllocs()
			for b.Loop() {
				languages, found, err := Detect(dir)
				if err != nil || found != existing || !slices.Equal(languages, want) {
					b.Fatalf("Detect = %v, %t, %v, want %v, %t, nil", languages, found, err, want, existing)
				}
			}
		})
	}
}
