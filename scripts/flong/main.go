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

const version = "v0.0.3"

var libraries = map[string]struct{ target, sha256 string }{
	"darwin_amd64": {"x86_64-apple-darwin", "8f3127aaf696992f1f4883fa77e701d4f23fd899a68a5e6bb9700fb5a2f6f2f3"},
	"darwin_arm64": {"aarch64-apple-darwin", "8b38be4470f51169e54de1a81b25ecbba41f4adaa72a1838687051d23bb4c7cf"},
	"linux_amd64":  {"x86_64-unknown-linux-gnu", "d0b9dd4e0c4fd3517de099a6de65f9f51371a23531e9eda8e820c7655fe36674"},
	"linux_arm64":  {"aarch64-unknown-linux-gnu", "40cd10b824b155cc1e73d01801e18414ac86bd6dcd94e9ed1e6ffb900508cdec"},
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
