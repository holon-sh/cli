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

const version = "v0.0.1-dev.10"

type library struct{ target, sha256 string }

var libraries = map[string]library{
	"darwin_amd64": {"x86_64-apple-darwin", "83fe02bab09c86f357fa7a8d143e4e8a0b1a15c4b593b4e26e214af5f86689a0"},
	"darwin_arm64": {"aarch64-apple-darwin", "86f04f750ff312f09b05dadce7b605d15e0f872ae91544e48486955c529cf3b1"},
	"linux_amd64":  {"x86_64-unknown-linux-gnu", "f155d365d6a6b9ff11b1102963d5b2d80a33cc3a9b890ed741b0abe249295cba"},
	"linux_arm64":  {"aarch64-unknown-linux-gnu", "a80df06ffc96e4ae686c2fab182b470ed3d6ae79969cdf5db080acb8392eef7a"},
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
