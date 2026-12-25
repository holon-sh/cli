package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"

	"github.com/holon-sh/cli/internal/clientutil"
)

const version = "v0.0.2"

var libraries = map[string]struct{ target, sha256 string }{
	"darwin_amd64": {"x86_64-apple-darwin", "ecaaa01c92495863b62ce7e1e241a9c96341661508c5e480a3ce9550a91465d7"},
	"darwin_arm64": {"aarch64-apple-darwin", "ea605d328edf733390a0bb43dba9a07b013b589885ca5b096a0400f718366775"},
	"linux_amd64":  {"x86_64-unknown-linux-gnu", "181ac4d368ce1a9b783eb01e793fb06cc181e5c442827306319d13bc189460f3"},
	"linux_arm64":  {"aarch64-unknown-linux-gnu", "8c91e372d8d430675ea1d01c7aaec977b70336267468c6cc3f282817199524b5"},
}

func main() {
	log.SetFlags(0)
	check := func(err error) {
		if err != nil {
			log.Fatal(err)
		}
	}
	if len(os.Args) != 2 && len(os.Args) != 3 {
		log.Fatal("usage: flong DIRECTORY [GOOS_GOARCH]")
	}
	platform := runtime.GOOS + "_" + runtime.GOARCH
	if len(os.Args) == 3 {
		platform = os.Args[2]
	}
	library, ok := libraries[platform]
	if !ok {
		log.Fatalf("flong has no library for %s", platform)
	}
	sum := func(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
	name := "libflong-" + library.target + ".a"
	path := filepath.Join(os.Args[1], name)
	if data, err := os.ReadFile(path); err == nil && sum(data) == library.sha256 {
		return
	}
	url := "https://github.com/holon-sh/flong/releases/download/" + version + "/" + name
	data, err := clientutil.Get(context.Background(), http.DefaultClient, url, 256<<20)
	check(err)
	if got := sum(data); got != library.sha256 {
		log.Fatalf("%s has SHA-256 %s, want %s", url, got, library.sha256)
	}
	check(os.MkdirAll(os.Args[1], 0o755))
	check(os.WriteFile(path, data, 0o644))
}
