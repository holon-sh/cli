package installation

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/holon-sh/protocol"
)

func BenchmarkSourceRevision(b *testing.B) {
	b.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	b.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, count := range []int{32, 256, 2048} {
		b.Run(fmt.Sprintf("Status/records=%d", count), func(b *testing.B) {
			root := b.TempDir()
			app := filepath.Join(root, "app")
			src := filepath.Join(app, "src", "components")
			if err := os.MkdirAll(src, 0o755); err != nil {
				b.Fatal(err)
			}
			git := func(args ...string) []byte {
				b.Helper()
				cmd := exec.CommandContext(b.Context(), "git", append([]string{"-C", root}, args...)...)
				out, err := cmd.CombinedOutput()
				if err != nil {
					b.Fatalf("git %v: %v: %s", args, err, out)
				}
				return out
			}
			write := func(index int, content string) {
				b.Helper()
				name := filepath.Join(src, fmt.Sprintf("component-%05d.ts", index))
				if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
					b.Fatal(err)
				}
			}
			git("init", "--quiet", "--initial-branch=main")
			for i := range count / 2 {
				write(i, "export const size = 1\n")
			}
			git("add", "--", "app")
			git("-c", "user.name=Benchmark", "-c", "user.email=benchmark@example.com", "commit", "--quiet", "-m", "seed")
			want := protocol.Revision{Commit: strings.TrimSpace(string(git("rev-parse", "HEAD"))), Dirty: true}
			for i := range count {
				write(i, "export const size = 2\n")
			}
			status := git("status", "--porcelain=v2", "--branch", "--untracked-files=normal", "--", app)
			if tracked, untracked := bytes.Count(status, []byte("\n1 ")), bytes.Count(status, []byte("\n? ")); tracked != count/2 || untracked != count/2 {
				b.Fatalf("git status has %d tracked and %d untracked entries, want %d each", tracked, untracked, count/2)
			}

			apps := []manifestApp{{Path: app}}
			ctx := b.Context()
			b.ReportAllocs()
			b.SetBytes(int64(len(status)))
			for b.Loop() {
				got, err := sourceRevision(ctx, apps)
				if err != nil || got == nil || *got != want {
					b.Fatalf("sourceRevision = %+v, %v, want %+v", got, err, want)
				}
			}
		})
	}
	for _, count := range []int{2, 16, 128} {
		b.Run(fmt.Sprintf("DifferentCheckouts/apps=%d", count), func(b *testing.B) {
			dir := b.TempDir()
			apps := make([]manifestApp, 0, count)
			for i := range count {
				root := filepath.Join(dir, strconv.Itoa(i))
				if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
					b.Fatal(err)
				}
				apps = append(apps, manifestApp{Path: root})
			}
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				if got, err := sourceRevision(ctx, apps); err != nil || got != nil {
					b.Fatalf("sourceRevision = %+v, %v, want no revision", got, err)
				}
			}
		})
	}
}
