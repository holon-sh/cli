// Command flong writes the release of flong's C library that the cli links to a directory.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
)

const version = "v0.0.1-dev.7"

type library struct{ target, sha256 string }

var libraries = map[string]library{
	"darwin_amd64": {"x86_64-apple-darwin", "9f0edd87a13e08fae79edad4bbd45f7e661321efe4193c210db23f7cd5764072"},
	"darwin_arm64": {"aarch64-apple-darwin", "f90f6a767c58e9cd9d60f256e782f8117dcba3d780d3310978bcb40132e93647"},
	"linux_amd64":  {"x86_64-unknown-linux-gnu", "a05c01f1b08cf94c45d242b05263ae101ebe97f231babb0578b21d13e268d503"},
	"linux_arm64":  {"aarch64-unknown-linux-gnu", "6228155b741f6fdca8bb8c355a7164c6737946a0b74117f9ceacafe54da3cdb5"},
}

func main() {
	log.SetFlags(0)
	platform := runtime.GOOS + "_" + runtime.GOARCH
	switch len(os.Args) {
	case 2:
	case 3:
		platform = os.Args[2]
	default:
		log.Fatal("usage: flong DIRECTORY [GOOS_GOARCH]")
	}
	if err := fetch(os.Args[1], platform); err != nil {
		log.Fatal(err)
	}
}

func fetch(directory, platform string) error {
	library, ok := libraries[platform]
	if !ok {
		return fmt.Errorf("flong has no library for %s", platform)
	}
	name := "libflong-" + library.target + ".a"
	path := filepath.Join(directory, name)
	if data, err := os.ReadFile(path); err == nil && sum(data) == library.sha256 {
		return nil
	}
	url := "https://github.com/holon-sh/flong/releases/download/" + version + "/" + name
	response, err := http.Get(url)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, response.Status)
	}
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	if got := sum(data); got != library.sha256 {
		return fmt.Errorf("%s has SHA-256 %s, want %s", url, got, library.sha256)
	}
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func sum(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}
