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

const version = "v0.0.4"

var libraries = map[string]struct{ target, sha256 string }{
	"darwin_amd64": {"x86_64-apple-darwin", "a56801912a69899b2564d31aee8bac85701ab7ee8377ac32970247836302ef1f"},
	"darwin_arm64": {"aarch64-apple-darwin", "742d53d9436670420481cc1cd89d8ead17da857d81cd371d594f1bcca8b593ce"},
	"linux_amd64":  {"x86_64-unknown-linux-gnu", "641428fa00141cd1c34a9ed7e1d033cc7c39f81c8dc3dfa3cc0afce808705a21"},
	"linux_arm64":  {"aarch64-unknown-linux-gnu", "57bab655f22dbc01f93f24cac50b219ad3b6735d88bc3e42d2b03499d1d20dc3"},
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
