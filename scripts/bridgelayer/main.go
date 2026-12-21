package main

import (
	"log"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/holon-sh/cli/pkg/ociimage"
)

func main() {
	check := func(err error) {
		if err != nil {
			log.Fatal(err)
		}
	}
	dir := os.Args[1]
	binaries, err := os.MkdirTemp("", "mcp-bridge")
	check(err)
	defer os.RemoveAll(binaries)
	for _, architecture := range []string{"amd64", "arm64"} {
		build := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w",
			"-o", filepath.Join(binaries, "linux-"+architecture), "github.com/holon-sh/mcp-bridge/cmd/mcp-bridge")
		build.Env, build.Stdout, build.Stderr = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+architecture), os.Stdout, os.Stderr
		check(build.Run())
	}
	check(os.MkdirAll(dir, 0o755))
	check(ociimage.WriteBridges(dir, os.DirFS(binaries)))
}
