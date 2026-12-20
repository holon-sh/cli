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
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
)

const pythonProvider = "from mcp.server import MCPServer\nserver = MCPServer(\"provider\")\n@server.tool()\ndef read(id: str) -> str:\n    return id\n"

var lookupTool = Tool{Name: "lookup", Input: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`),
	Output: json.RawMessage(`{"type":"object","properties":{"total":{"type":"number"}},"required":["total"],"additionalProperties":false}`)}

func ordersMetadata() *Metadata {
	return &Metadata{Identity: Identity{Name: "example.com/orders", Version: "1.0.0"},
		Schema: &Contract{Tools: []Tool{lookupTool}}}
}

// document supplies metadata as a source document: its bytes as marshaled, validated only when resolved.
func document(t *testing.T, metadata *Metadata) *Document {
	t.Helper()
	data := mustJSON(t, metadata)
	return &Document{Metadata: metadata, Data: data, Digest: digest.FromBytes(data).String()}
}

func put(t *testing.T, root, name, content string) {
	t.Helper()
	testfiles.Write(t, root, map[string]string{name: content})
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func assertErr(t *testing.T, err error, want string) {
	t.Helper()
	if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want %q", err, want)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	must(t, err)
	return data
}

var read = testfiles.Read

// writeProvider writes a Python MCP server named example.com/<name> into root.
func writeProvider(t *testing.T, root, name, source string) {
	t.Helper()
	put(t, root, "server.py", source)
	put(t, root, "server.json", string(mustJSON(t, map[string]any{"name": "example.com/" + name, "version": "1.0.0", "description": name})))
}

// runtimePackage marks an SDK as installed for filesystem tests.
func runtimePackage(t *testing.T, app, pkg string) {
	t.Helper()
	put(t, filepath.Join(app, "node_modules", pkg), "package.json", `{"name":"`+pkg+`","version":"0.0.1"}`)
}

func need(t *testing.T, language string) {
	t.Helper()
	if _, err := typeLanguages[language].localProgram(context.Background()); err != nil {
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

// fakeRun stands in for the language runners: it answers each server from results, keyed by the
// server's server.json name, printing an extraction or returning an error as the runner's failure.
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

type registryResponse func(*http.Request) (*http.Response, error)

func (response registryResponse) RoundTrip(request *http.Request) (*http.Response, error) {
	return response(request)
}

// imageClient serves an index annotated with its document blob; nil metadata leaves the index without a contract.
func imageClient(t *testing.T, metadata *Metadata, auth bool) *http.Client {
	t.Helper()
	type doc struct {
		descriptor ocispec.Descriptor
		data       []byte
	}
	documents := map[string]doc{}
	add := func(mediaType string, value any) ocispec.Descriptor {
		data := append([]byte(" "), mustJSON(t, value)...) // Fetched bytes need not match our writer.
		descriptor := content.NewDescriptorFromBytes(mediaType, data)
		documents[descriptor.Digest.String()] = doc{descriptor, data}
		return descriptor
	}
	index := ocispec.Index{Manifests: []ocispec.Descriptor{}}
	if metadata != nil {
		layer := add(ociimage.ContractMediaType, metadata)
		index.Annotations = map[string]string{ociimage.DigestAnnotation: layer.Digest.String()}
	}
	index.SchemaVersion = 2
	descriptor := add(ocispec.MediaTypeImageIndex, index)
	documents["1.0.0"] = documents[descriptor.Digest.String()]
	return &http.Client{Transport: registryResponse(func(request *http.Request) (*http.Response, error) {
		if auth {
			if user, password, ok := request.BasicAuth(); !ok || user != "user" || password != "secret" {
				return &http.Response{
					StatusCode: http.StatusUnauthorized, Request: request,
					Header: http.Header{"Www-Authenticate": {`Basic realm="images.example"`}, "Content-Type": {"application/json"}},
					Body:   io.NopCloser(strings.NewReader(`{"errors":[{"code":"UNAUTHORIZED","message":"authentication required"}]}`)),
				}, nil
			}
		}
		if request.URL.Host != "images.example" || !strings.HasPrefix(request.URL.Path, "/v2/orders/") {
			t.Errorf("image dependency requested a different registry: %s", request.URL)
			return nil, fmt.Errorf("unexpected registry request: %s", request.URL)
		}
		d, ok := documents[filepath.Base(request.URL.Path)]
		if !ok {
			return nil, fmt.Errorf("unexpected OCI document: %s", request.URL)
		}
		header := http.Header{
			"Content-Type": {d.descriptor.MediaType}, "Content-Length": {strconv.Itoa(len(d.data))},
			"Docker-Content-Digest": {d.descriptor.Digest.String()},
		}
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(bytes.NewReader(d.data)), ContentLength: int64(len(d.data)), Request: request}, nil
	})}
}
