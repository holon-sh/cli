// Command bridgelayer builds the calling module's mcp-bridge for each Linux architecture and writes it into the named directory as the image layers AdaptOptions.Bridges reads.
package main

import (
	"errors"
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
	if err := errors.Join(write(dir, binaries), os.RemoveAll(binaries)); err != nil {
		log.Fatal(err)
	}
}

func write(dir, binaries string) error {
	for _, architecture := range []string{"amd64", "arm64"} {
		build := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w",
			"-o", filepath.Join(binaries, "linux-"+architecture), "github.com/holon-sh/mcp-bridge/cmd/mcp-bridge")
		build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+architecture)
		build.Stdout, build.Stderr = os.Stdout, os.Stderr
		if err := build.Run(); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return ociimage.WriteBridges(dir, os.DirFS(binaries))
}
