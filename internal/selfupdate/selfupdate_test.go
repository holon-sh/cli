package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestUpdateInstallsTheLatestRelease(t *testing.T) {
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	files := tar.NewWriter(gz)
	for _, name := range []string{"LICENSE", "holon"} {
		if err := files.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len("new " + name))}); err != nil {
			t.Fatal(err)
		}
		if _, err := files.Write([]byte("new " + name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := files.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("holon_1.0.1_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	sum := sha256.Sum256(archive.Bytes())

	for _, test := range []struct {
		version, sums, want, output string
		fails                       bool
	}{
		{version: "1.0.0", sums: hex.EncodeToString(sum[:]) + "  " + name + "\n", want: "new holon", output: "Updated holon 1.0.0 to 1.0.1\n"},
		{version: "1.0.0", sums: hex.EncodeToString(make([]byte, sha256.Size)) + "  " + name + "\n", want: "old", fails: true},
		{version: "1.0.1", want: "old", output: "holon 1.0.1 is the newest release\n"},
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
		var output bytes.Buffer
		err := update(t.Context(), &output, server.URL+"/releases/latest", server.URL+"/releases/download", test.version, path)
		server.Close()
		if (err != nil) != test.fails {
			t.Fatalf("update error = %v, want failure %v", err, test.fails)
		}
		if output.String() != test.output {
			t.Fatalf("output = %q, want %q", output.String(), test.output)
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
