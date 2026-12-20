package typegen

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
)

const pythonProvider = "from mcp.server import MCPServer\nserver = MCPServer(\"provider\")\n@server.tool()\ndef read(id: str) -> str:\n    return id\n"

var (
	read       = testfiles.Read
	lookupTool = Tool{
		Name:   "lookup",
		Input:  json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`),
		Output: json.RawMessage(`{"type":"object","properties":{"total":{"type":"number"}},"required":["total"],"additionalProperties":false}`),
	}
	statusTool = Tool{Name: "status", Input: json.RawMessage(`{"type":"object","additionalProperties":false}`)}
)

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func assertErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func ordersMetadata() *Metadata {
	return &Metadata{Identity: Identity{Name: "example.com/orders", Version: "1.0.0"}, Schema: &Contract{Tools: []Tool{lookupTool}}}
}

func document(t *testing.T, metadata *Metadata) *Document {
	t.Helper()
	d, err := NewDocument(metadata)
	noErr(t, err)
	return d
}

func put(t *testing.T, root, name, content string) {
	t.Helper()
	testfiles.Write(t, root, map[string]string{name: content})
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	noErr(t, err)
	return data
}

func writeProvider(t *testing.T, root, name, source string) {
	t.Helper()
	put(t, root, "server.py", source)
	put(t, root, "server.json", string(mustJSON(t, map[string]any{"name": "example.com/" + name, "version": "1.0.0", "description": name})))
}

func runtimePackage(t *testing.T, app, pkg string) {
	t.Helper()
	put(t, filepath.Join(app, "node_modules", pkg), "package.json", `{"name":"`+pkg+`","version":"0.0.1"}`)
}

func need(t *testing.T, language string) {
	t.Helper()
	if _, err := localProgram(context.Background(), language); err != nil {
		t.Skip(err)
	}
}

func listing(tools ...Tool) Served {
	var pages []json.RawMessage
	for _, tool := range tools {
		page, _ := json.Marshal(map[string]any{"tools": []Tool{tool}})
		pages = append(pages, page)
	}
	return Served{Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}, Lists: map[string]ServedList{"tools/list": {Pages: pages}}}
}

func fakeRun(results map[string]any) func(context.Context, string, string, []string, io.Writer) error {
	return func(_ context.Context, _, _ string, args []string, stdout io.Writer) error {
		if !strings.Contains(args[2], `"io.modelcontextprotocol/files"`) || !slices.Equal(args[4:], []string{"tools/list", "resources/list", "events/list"}) {
			return fmt.Errorf("runner asked %q", args[2:])
		}
		var descriptor struct{ Name string }
		if data, err := os.ReadFile(filepath.Join(args[0], "server.json")); err == nil {
			_ = json.Unmarshal(data, &descriptor)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		switch result := results[descriptor.Name].(type) {
		case Served:
			return json.NewEncoder(stdout).Encode(result)
		case error:
			return result
		default:
			return fmt.Errorf("no fake result for %s", descriptor.Name)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func imageClient(t *testing.T, metadata *Metadata, auth, corrupt bool) *http.Client {
	t.Helper()
	type doc struct {
		descriptor ocispec.Descriptor
		data       []byte
	}
	docs := map[string]doc{}
	add := func(mediaType string, value any) ocispec.Descriptor {
		data := append([]byte(" "), mustJSON(t, value)...)
		d := content.NewDescriptorFromBytes(mediaType, data)
		docs[d.Digest.String()] = doc{d, data}
		return d
	}
	index := ocispec.Index{Manifests: []ocispec.Descriptor{}}
	if metadata != nil {
		index.Annotations = map[string]string{ociimage.DigestAnnotation: add(ociimage.ContractMediaType, metadata).Digest.String()}
	}
	index.SchemaVersion = 2
	docs["1.0.0"] = docs[add(ocispec.MediaTypeImageIndex, index).Digest.String()]
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if auth {
			if user, pass, ok := r.BasicAuth(); !ok || user != "user" || pass != "secret" {
				return &http.Response{
					StatusCode: http.StatusUnauthorized, Request: r,
					Header: http.Header{"Www-Authenticate": {`Basic realm="images.example"`}, "Content-Type": {"application/json"}},
					Body:   io.NopCloser(strings.NewReader(`{"errors":[{"code":"UNAUTHORIZED","message":"authentication required"}]}`)),
				}, nil
			}
		}
		if r.URL.Host != "images.example" || !strings.HasPrefix(r.URL.Path, "/v2/orders/") {
			t.Errorf("image dependency requested a different registry: %s", r.URL)
			return nil, fmt.Errorf("unexpected registry request: %s", r.URL)
		}
		d, ok := docs[filepath.Base(r.URL.Path)]
		if !ok {
			return nil, fmt.Errorf("unexpected OCI document: %s", r.URL)
		}
		body := d.data
		if corrupt && strings.Contains(r.URL.Path, "/blobs/") {
			body = bytes.Replace(body, []byte("lookup"), []byte("broken"), 1)
		}
		return &http.Response{
			StatusCode: http.StatusOK, ContentLength: int64(len(body)), Request: r,
			Header: http.Header{"Content-Type": {d.descriptor.MediaType}, "Content-Length": {strconv.Itoa(len(body))}, "Docker-Content-Digest": {d.descriptor.Digest.String()}},
			Body:   io.NopCloser(bytes.NewReader(body)),
		}, nil
	})}
}
