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

const version = "v0.0.1-dev.6"

type library struct{ target, sha256 string }

var libraries = map[string]library{
	"darwin_amd64": {"x86_64-apple-darwin", "31d5aa0627a2f5ffa04fac5327502cee392840e9af259d4306dc5bd5c2cb5836"},
	"darwin_arm64": {"aarch64-apple-darwin", "c02f39113cbd4ae86769e9d6e3cb2d0031e43890daea181386aa2fc0345e30b9"},
	"linux_amd64":  {"x86_64-unknown-linux-gnu", "13ee35b16cf1c4ea19c3a9b46f5aa0927b2ca8ff2085f17494403b981bde6341"},
	"linux_arm64":  {"aarch64-unknown-linux-gnu", "856eb1113a49eee0d496aab177ea8a04e4e443c582ce62107bac0738afddd71a"},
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
