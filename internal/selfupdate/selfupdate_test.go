package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/fstest"
)

func TestUpdateInstallsTheLatestRelease(t *testing.T) {
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	files := tar.NewWriter(gz)
	if err := errors.Join(files.AddFS(fstest.MapFS{
		"LICENSE": {Data: []byte("new LICENSE"), Mode: 0o755},
		"holon":   {Data: []byte("new holon"), Mode: 0o755},
	}), files.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("holon_1.0.1_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	sum := sha256.Sum256(archive.Bytes())

	for _, test := range []struct {
		version, sums, want string
		fails               bool
	}{
		{version: "1.0.0", sums: hex.EncodeToString(sum[:]) + "  " + name + "\n", want: "new holon"},
		{version: "1.0.0", sums: hex.EncodeToString(make([]byte, sha256.Size)) + "  " + name + "\n", want: "old", fails: true},
		{version: "1.0.1", want: "old"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/releases/latest":
				_, _ = w.Write([]byte(`{"tag_name":"v1.0.1"}`))
			case "/releases/download/v1.0.1/SHA256SUMS":
				_, _ = w.Write([]byte(test.sums))
			case "/releases/download/v1.0.1/" + name:
				_, _ = w.Write(archive.Bytes())
			default:
				http.NotFound(w, r)
			}
		}))
		path := filepath.Join(t.TempDir(), "holon")
		if err := os.WriteFile(path, []byte("old"), 0o755); err != nil {
			t.Fatal(err)
		}
		err := update(t.Context(), io.Discard, server.URL+"/releases/latest", server.URL+"/releases/download", test.version, path)
		server.Close()
		if (err != nil) != test.fails {
			t.Fatalf("update error = %v, want failure %v", err, test.fails)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != test.want {
			t.Fatalf("holon = %q, want %q", got, test.want)
		}
		if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
			t.Fatalf("left %d files beside holon, want none", len(entries)-1)
		}
	}
}
