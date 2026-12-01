package typegen

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
)

func TestParseDocument(t *testing.T) {
	const object, pinned = `{"type":"object"}`, `"identity":{"name":"a","version":"1"}`
	schema := func(lists string) string { return `{` + pinned + `,"schema":{` + lists + `}}` }
	requires := func(alias, digest string) string {
		return `{` + pinned + `,"requires":{"` + alias + `":"` + digest + `"}}`
	}
	tool := `{"name":"get","inputSchema":` + object + `}`
	resource := `{"uri":"orders://a","outputSchema":{}}`
	event := `{"name":"paid","inputSchema":` + object + `,"payloadSchema":{}}`
	for _, test := range []struct {
		name, document string
		valid          bool
	}{
		{"an identity alone", `{` + pinned + `}`, true},
		{"a dependency", requires("orders", "sha256:"+strings.Repeat("a", 64)), true},
		{"a tool, a resource and an event of one name", schema(`"tools":[` + tool + `],"resources":[{"uri":"get","outputSchema":{}}],"events":[{"name":"get","inputSchema":` + object + `,"payloadSchema":{}}]`), true},
		{"no name", `{"identity":{"name":"","version":"1"}}`, false},
		{"no version", `{"identity":{"name":"a"}}`, false},
		{"an unknown member", `{` + pinned + `,"extra":1}`, false},
		{"an unknown member of a tool", schema(`"tools":[{"name":"get","description":"d","inputSchema":` + object + `}]`), false},
		{"a member twice", `{` + pinned + `,` + pinned + `}`, false},
		{"text after the document", `{` + pinned + `}{}`, false},
		{"an unnamed dependency", requires("", "sha256:"+strings.Repeat("a", 64)), false},
		{"a dependency by tag", requires("orders", "orders:latest"), false},
		{"a dependency by another digest", requires("orders", "sha512:"+strings.Repeat("a", 128)), false},
		{"a tool whose input is not an object", schema(`"tools":[{"name":"get","inputSchema":{"type":"string"}}]`), false},
		{"a tool twice", schema(`"tools":[` + tool + `,` + tool + `]`), false},
		{"a resource without a schema", schema(`"resources":[{"uri":"orders://a"}]`), false},
		{"a resource twice", schema(`"resources":[` + resource + `,` + resource + `]`), false},
		{"an event without data", schema(`"events":[{"name":"paid","inputSchema":` + object + `}]`), false},
		{"an event without arguments", schema(`"events":[{"name":"paid","payloadSchema":{}}]`), false},
		{"an event twice", schema(`"events":[` + event + `,` + event + `]`), false},
	} {
		if document, err := ParseDocument([]byte(test.document)); (err == nil) != test.valid {
			t.Errorf("%s: %v", test.name, err)
		} else if err == nil && string(document.Data) != test.document {
			t.Errorf("%s: kept %s", test.name, document.Data)
		}
	}
}

func TestPrepareResolvesRegistryPackages(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	docker := filepath.Join(t.TempDir(), ".docker")
	put(t, docker, "config.json", `{"auths":{"images.example":{"auth":"`+base64.StdEncoding.EncodeToString([]byte("user:secret"))+`"}}}`)
	// The registry's blob need not match our writer's bytes; a consumer pins the blob as fetched.
	original := append([]byte(" "), mustJSON(t, ordersMetadata())...)
	corrupt := imageClient(t, ordersMetadata())
	served := corrupt.Transport
	corrupt.Transport = registryResponse(func(request *http.Request) (*http.Response, error) {
		response, err := served.RoundTrip(request)
		if err == nil && strings.Contains(request.URL.Path, "/blobs/") {
			response.Body.Close()
			response.Body = io.NopCloser(bytes.NewReader(bytes.Replace(original, []byte("lookup"), []byte("broken"), 1)))
		}
		return response, err
	})
	for _, test := range []struct {
		name  string
		image *http.Client
		env   []string
		fails bool
	}{
		{name: "docker config", env: []string{"DOCKER_CONFIG=" + docker}},
		{name: "docker under HOME", env: []string{"HOME=" + filepath.Dir(docker), "DOCKER_CONFIG="}},
		{name: "corrupt blob", image: corrupt, fails: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			image := test.image
			if image == nil {
				image = authenticatedRegistry(t, ordersMetadata())
			}
			source, client := registryImageSource(t, image)
			c := Consumer{Name: "caller", Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{source}}
			prepared, err := Prepare(t.Context(), []Consumer{c}, Options{HTTPClient: client, Env: append([]string{"DOCKER_CONFIG=" + t.TempDir()}, test.env...)})
			if test.fails {
				if err == nil {
					t.Fatal("Prepare accepted a blob that does not match its digest")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			reference := prepared.Metadata()["caller"].Requires["orders"]
			if reference != digest.FromBytes(original).String() || !bytes.Equal(prepared.Documents()[reference].Data, original) {
				t.Fatal("dependency was not pinned to the registry's blob bytes")
			}
		})
	}
}

func TestLocalDependencyDocumentsAreComplete(t *testing.T) {
	checkout, extract := checkoutConsumer(t, TargetPy)
	path := checkout.Sources[0].Server.(Path)
	orders := Consumer{Name: "orders", Dir: path.Dir, Server: path, Targets: []string{TargetPy}, Sources: []Source{{Alias: "inventory", Server: document(t, ordersMetadata())}}}
	prepared, err := Prepare(t.Context(), []Consumer{checkout, orders}, Options{Run: extract})
	if err != nil {
		t.Fatal(err)
	}
	reference := prepared.Metadata()["checkout"].Requires["orders"]
	document := prepared.Documents()[reference]
	if document == nil || len(document.Requires) != 1 || document.Requires["inventory"] == "" {
		t.Fatalf("provider's own dependencies lost: %+v", document)
	}
	own, err := NewDocument(prepared.Metadata()["orders"])
	if err != nil || own.Digest != reference {
		t.Fatalf("consumer did not pin provider's published document: %v", err)
	}
	orders.Sources = []Source{{Server: Path{Dir: checkout.Dir}}}
	if _, err := Prepare(t.Context(), []Consumer{checkout, orders}, Options{Run: extract}); err == nil {
		t.Fatal("Prepare accepted a cyclic document graph")
	}
}
