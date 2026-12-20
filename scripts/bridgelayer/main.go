package main

import (
	"log"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/holon-sh/cli/pkg/ociimage"
)

func main() {
	dir := os.Args[1]
	binaries, err := os.MkdirTemp("", "mcp-bridge")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(binaries)
	for _, architecture := range []string{"amd64", "arm64"} {
		build := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w",
			"-o", filepath.Join(binaries, "linux-"+architecture), "github.com/holon-sh/mcp-bridge/cmd/mcp-bridge")
		build.Env, build.Stdout, build.Stderr = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+architecture), os.Stdout, os.Stderr
		if err := build.Run(); err != nil {
			log.Fatal(err)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Fatal(err)
	}
	if err := ociimage.WriteBridges(dir, os.DirFS(binaries)); err != nil {
		log.Fatal(err)
	}
}
