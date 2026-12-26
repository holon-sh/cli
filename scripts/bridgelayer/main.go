package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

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
	check(os.MkdirAll(dir, 0o755))
	for _, architecture := range []string{"amd64", "arm64"} {
		bin := filepath.Join(binaries, "linux-"+architecture)
		build := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w",
			"-o", bin, "github.com/holon-sh/mcp-bridge/cmd/mcp-bridge")
		build.Env, build.Stdout, build.Stderr = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+architecture), os.Stdout, os.Stderr
		check(build.Run())
		executable, err := os.ReadFile(bin)
		check(err)
		var compressed bytes.Buffer
		zipper := gzip.NewWriter(&compressed)
		writer := tar.NewWriter(zipper)
		check(writer.WriteHeader(&tar.Header{Name: strings.TrimPrefix(ociimage.BridgePath, "/"), Mode: 0o755, Size: int64(len(executable)), Typeflag: tar.TypeReg}))
		_, err = writer.Write(executable)
		check(err)
		check(writer.Close())
		check(zipper.Close())
		check(os.WriteFile(filepath.Join(dir, "linux-"+architecture+".tar.gz"), compressed.Bytes(), 0o644))
	}
}
