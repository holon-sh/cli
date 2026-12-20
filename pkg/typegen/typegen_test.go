package typegen

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
)

const pythonProvider = "from mcp.server import MCPServer\nserver = MCPServer(\"provider\")\n@server.tool()\ndef read(id: str) -> str:\n    return id\n"

var (
	lookupTool = Tool{
		Name:   "lookup",
		Input:  json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`),
		Output: json.RawMessage(`{"type":"object","properties":{"total":{"type":"number"}},"required":["total"],"additionalProperties":false}`),
	}
	statusTool = Tool{Name: "status", Input: json.RawMessage(`{"type":"object","additionalProperties":false}`)}
	read       = testfiles.Read
)

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T { t.Helper(); ok(t, err); return v }
}

func put(t *testing.T, root, name, content string) {
	t.Helper()
	testfiles.Write(t, root, map[string]string{name: content})
}

func mustJSON(t *testing.T, v any) []byte { t.Helper(); return must(json.Marshal(v))(t) }

func ordersMetadata() *Metadata {
	return &Metadata{Identity: Identity{Name: "example.com/orders", Version: "1.0.0"}, Schema: &Contract{Tools: []Tool{lookupTool}}}
}

func document(t *testing.T, m *Metadata) *Document {
	t.Helper()
	data := mustJSON(t, m)
	return &Document{Metadata: m, Data: data, Digest: digest.FromBytes(data).String()}
}

func writeProvider(t *testing.T, root, name, source string) {
	t.Helper()
	testfiles.Write(t, root, map[string]string{
		"server.py":   source,
		"server.json": string(mustJSON(t, map[string]any{"name": "example.com/" + name, "version": "1.0.0", "description": name})),
	})
}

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

func fakeRun(results map[string]any) func(context.Context, string, string, []string, io.Writer) error {
	return func(_ context.Context, _, _ string, args []string, stdout io.Writer) error {
		if !strings.Contains(args[3], `"io.modelcontextprotocol/files"`) || !slices.Equal(args[5:], []string{"tools/list", "resources/list", "events/list"}) {
			return fmt.Errorf("runner asked %q", args[3:])
		}
		var d struct{ Name string }
		if data, err := os.ReadFile(filepath.Join(args[1], "server.json")); err == nil {
			_ = json.Unmarshal(data, &d)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		switch r := results[d.Name].(type) {
		case Served:
			return json.NewEncoder(stdout).Encode(r)
		case error:
			return r
		default:
			return fmt.Errorf("no fake result for %s", d.Name)
		}
	}
}

type registryResponse func(*http.Request) (*http.Response, error)

func (r registryResponse) RoundTrip(req *http.Request) (*http.Response, error) { return r(req) }

func imageTransport(t *testing.T, metadata *Metadata, auth, corrupt bool) http.RoundTripper {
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
	return registryResponse(func(r *http.Request) (*http.Response, error) {
		if auth {
			if user, password, ok := r.BasicAuth(); !ok || user != "user" || password != "secret" {
				return &http.Response{StatusCode: http.StatusUnauthorized, Request: r,
					Header: http.Header{"Www-Authenticate": {`Basic realm="images.example"`}, "Content-Type": {"application/json"}},
					Body:   io.NopCloser(strings.NewReader(`{"errors":[{"code":"UNAUTHORIZED","message":"authentication required"}]}`))}, nil
			}
		}
		if r.URL.Host != "images.example" || !strings.HasPrefix(r.URL.Path, "/v2/orders/") {
			t.Errorf("image dependency requested a different registry: %s", r.URL)
			return nil, fmt.Errorf("unexpected registry request: %s", r.URL)
		}
		d, found := docs[filepath.Base(r.URL.Path)]
		if !found {
			return nil, fmt.Errorf("unexpected OCI document: %s", r.URL)
		}
		body := d.data
		if corrupt && strings.Contains(r.URL.Path, "/blobs/") {
			body = bytes.Replace(body, []byte("lookup"), []byte("broken"), 1)
		}
		h := http.Header{"Content-Type": {d.descriptor.MediaType}, "Content-Length": {strconv.Itoa(len(d.data))}, "Docker-Content-Digest": {d.descriptor.Digest.String()}}
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(d.data)), Request: r}, nil
	})
}

func checkoutConsumer(t *testing.T, targets ...string) (Consumer, func(context.Context, string, string, []string, io.Writer) error) {
	t.Helper()
	root := t.TempDir()
	checkout, orders := filepath.Join(root, "checkout"), filepath.Join(root, "orders")
	writeProvider(t, orders, "orders", pythonProvider)
	testfiles.Write(t, checkout, map[string]string{
		"package.json": `{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`,
		"server.ts":    "export default {};\n",
		"server.json":  string(mustJSON(t, map[string]any{"name": "example.com/checkout", "version": "1.0.0", "description": "Checkout"})),
	})
	own := listing(statusTool)
	own.Capabilities.Resources = &mcp.ResourceCapabilities{}
	own.Lists["resources/list"] = ServedList{Pages: []json.RawMessage{json.RawMessage(`{"resources":[{"uri":"checkout://cart"}]}`)}}
	c := Consumer{Name: "checkout", Dir: checkout, Targets: targets, Server: Path{Dir: filepath.Join(checkout, "server.ts")}, Sources: []Source{{Server: Path{Dir: orders}}}}
	return c, fakeRun(map[string]any{"example.com/checkout": own, "example.com/orders": listing(lookupTool)})
}

func TestChanges(t *testing.T) {
	const (
		order     = `{"type":"object","properties":{"id":{"type":"string"},"n":{"type":"number","maximum":1.0}},"required":["id","n"],"anyOf":[{"const":{"title":"t"}}]}`
		annotated = `{"$comment":"c","type":"object","required":["n","id"],"anyOf":[{"title":"c","const":{"title":"t"}}],"properties":{"n":{"maximum":1.0,"type":"number","title":"N"},"id":{"type":"string","description":"The id","examples":["1"]}}}`
		rounded   = `{"type":"object","properties":{"id":{"type":"string"},"n":{"type":"number","maximum":1}},"required":["id","n"],"anyOf":[{"const":{"title":"t"}}]}`
		named     = `{"type":"object","properties":{"id":{"type":"string"},"n":{"type":"number","maximum":1.0},"title":{}},"required":["id","n"],"anyOf":[{"const":{"title":"t"}}]}`
		untitled  = `{"type":"object","properties":{"id":{"type":"string"},"n":{"type":"number","maximum":1.0}},"required":["id","n"],"anyOf":[{"const":{}}]}`
	)
	contract := func(tools []Tool, resource, input, payload string) *Metadata {
		return &Metadata{Identity: Identity{"a", "1"}, Schema: &Contract{
			Tools: tools, Resources: []Resource{{URI: "orders://a", Output: json.RawMessage(resource)}},
			Events: []Event{{Name: "paid", Input: json.RawMessage(input), Payload: json.RawMessage(payload)}},
		}}
	}
	get := func(in, out string) Tool { return Tool{"get", json.RawMessage(in), json.RawMessage(out)} }
	list := Tool{Name: "list", Input: json.RawMessage(order)}
	typed, added := Tool{"list", list.Input, list.Input}, Tool{"new", list.Input, list.Input}
	tools := []Tool{get(order, order), list}
	expected := contract(tools, order, order, order)
	for _, tc := range []struct {
		name      string
		published *Metadata
		want      []string
	}{
		{"annotations and order", contract([]Tool{list, get(annotated, annotated)}, annotated, annotated, annotated), nil},
		{"a tool more", contract(append(tools, added), order, order, order), nil},
		{"everything gone", &Metadata{Identity: expected.Identity, Schema: &Contract{}}, []string{"tool get removed", "tool list removed", "resource orders://a removed", "event paid removed"}},
		{"a number as written", contract([]Tool{get(rounded, order), list}, order, order, order), []string{"tool get input changed"}},
		{"a property named like an annotation", contract([]Tool{get(order, named), list}, order, order, order), []string{"tool get output changed"}},
		{"a value named like an annotation", contract([]Tool{get(order, untitled), list}, order, order, order), []string{"tool get output changed"}},
		{"a tool's input and output", contract([]Tool{get(named, named), list}, order, order, order), []string{"tool get input changed"}},
		{"an output more", contract([]Tool{get(order, order), typed}, order, order, order), []string{"tool list output changed"}},
		{"a resource's contents", contract(tools, named, order, order), []string{"resource orders://a contents changed"}},
		{"an event's arguments", contract(tools, order, named, order), []string{"event paid arguments changed"}},
		{"an event's data", contract(tools, order, order, named), []string{"event paid data changed"}},
		{"another version", &Metadata{Identity: Identity{"a", "2"}, Schema: expected.Schema}, []string{"identity a@1 expected, a@2 published"}},
		{"no contract", &Metadata{Identity: expected.Identity}, []string{"no published contract"}},
		{"nothing", nil, []string{"no published contract"}},
	} {
		if changes := Changes(expected, tc.published); !slices.Equal(changes, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, changes, tc.want)
		}
	}
	if changes := Changes(&Metadata{Identity: expected.Identity}, expected); !slices.Equal(changes, []string{"no expected contract"}) {
		t.Errorf("no expected contract: %q", changes)
	}
}

func TestParseDocument(t *testing.T) {
	const object, pinned = `{"type":"object"}`, `"identity":{"name":"a","version":"1"}`
	schema := func(lists string) string { return `{` + pinned + `,"schema":{` + lists + `}}` }
	requires := func(alias, d string) string { return `{` + pinned + `,"requires":{"` + alias + `":"` + d + `"}}` }
	tool := `{"name":"get","inputSchema":` + object + `}`
	for _, tc := range []struct {
		name, doc string
		valid     bool
	}{
		{"an identity alone", `{` + pinned + `}`, true},
		{"a dependency", requires("orders", "sha256:"+strings.Repeat("a", 64)), true},
		{"a tool, a resource and an event of one name", schema(`"tools":[` + tool + `],"resources":[{"uri":"get","outputSchema":{}}],"events":[{"name":"get","inputSchema":` + object + `,"payloadSchema":{}}]`), true},
		{"no name", `{"identity":{"name":"","version":"1"}}`, false},
		{"no version", `{"identity":{"name":"a"}}`, false},
		{"an unknown member", `{` + pinned + `,"extra":1}`, false},
		{"an unnamed dependency", requires("", "sha256:"+strings.Repeat("a", 64)), false},
		{"a dependency by tag", requires("orders", "orders:latest"), false},
		{"a dependency by another digest", requires("orders", "sha512:"+strings.Repeat("a", 128)), false},
		{"a tool whose input is not an object", schema(`"tools":[{"name":"get","inputSchema":{"type":"string"}}]`), false},
		{"a tool twice", schema(`"tools":[` + tool + `,` + tool + `]`), false},
		{"a resource without a schema", schema(`"resources":[{"uri":"orders://a"}]`), false},
	} {
		if doc, err := ParseDocument([]byte(tc.doc)); (err == nil) != tc.valid {
			t.Errorf("%s: %v", tc.name, err)
		} else if err == nil && string(doc.Data) != tc.doc {
			t.Errorf("%s: kept %s", tc.name, doc.Data)
		}
	}
}

func TestLocalDependencyDocumentsAreComplete(t *testing.T) {
	checkout, extract := checkoutConsumer(t, TargetPy)
	p := checkout.Sources[0].Server.(Path)
	orders := Consumer{Name: "orders", Dir: p.Dir, Server: p, Targets: []string{TargetPy}, Sources: []Source{{Alias: "inventory", Server: document(t, ordersMetadata())}}}
	prepared := must(Prepare(t.Context(), []Consumer{checkout, orders}, Options{Run: extract}))(t)
	ref := prepared.Metadata()["checkout"].Requires["orders"]
	if doc := prepared.Documents()[ref]; doc == nil || len(doc.Requires) != 1 || doc.Requires["inventory"] == "" {
		t.Fatalf("provider's own dependencies lost: %+v", doc)
	}
	if own := must(NewDocument(prepared.Metadata()["orders"]))(t); own.Digest != ref {
		t.Fatalf("consumer did not pin provider's published document: %s != %s", own.Digest, ref)
	}
	orders.Sources = []Source{{Server: Path{Dir: checkout.Dir}}}
	if _, err := Prepare(t.Context(), []Consumer{checkout, orders}, Options{Run: extract}); err == nil {
		t.Fatal("Prepare accepted a cyclic document graph")
	}
}

func TestCheck(t *testing.T) {
	const get, run = `{"name":"get","inputSchema":{"type":"object"}}`, `{"name":"run","inputSchema":{"type":"object"}}`
	for _, tc := range []struct {
		name    string
		pages   []string
		rules   map[string]protocol.AccessRule
		refused bool
	}{
		{"rules for listed tools", []string{"[" + get + "]", "[" + run + "]", "null"}, map[string]protocol.AccessRule{"get": {}, "run": {}}, false},
		{"rule for an unlisted tool", []string{"[" + get + "]"}, map[string]protocol.AccessRule{"remove": {}}, true},
		{"listed twice", []string{"[" + get + "]", "[" + get + "]"}, nil, true},
		{"invalid", []string{`[{"name":"get","inputSchema":{"type":"string"}}]`}, nil, true},
		{"undecodable", []string{`[{"name":5}]`}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pages []json.RawMessage
			for _, page := range tc.pages {
				pages = append(pages, json.RawMessage(`{"tools":`+page+`}`))
			}
			if _, err := (&Served{Lists: map[string]ServedList{"tools/list": {Pages: pages}}}).Check(tc.rules); (err != nil) != tc.refused {
				t.Fatalf("Check = %v, want refused %t", err, tc.refused)
			}
		})
	}
}

func TestResolveDocumentFindsServerSources(t *testing.T) {
	need(t, "python")
	root := t.TempDir()
	testfiles.Write(t, root, map[string]string{
		"nested/src/server.py": pythonProvider, "nested/src/main.py": pythonProvider,
		"nested/server.json": `{"name":"example.com/orders","version":"1.0.0","description":"orders"}`,
		"both/server.py":     pythonProvider, "both/server.ts": "export default {};\n",
		"both/server.json":  `{"name":"example.com/both","version":"1.0.0","description":"both"}`,
		"none/package.json": "{}",
	})
	for _, p := range []string{"nested/src/server.py", "both", "none", "nested/src/main.py", "missing"} {
		doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: filepath.Join(root, p)}}, Options{})
		if p != "nested/src/server.py" {
			if err == nil {
				t.Errorf("%s: resolved a path without exactly one server entry", p)
			}
		} else if err != nil || doc.Schema == nil || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "read" {
			t.Errorf("%s: contract = %+v, %v", p, doc, err)
		}
	}
}

func TestDeclaredTargetsAndImports(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"unrelated frontend", map[string]string{"package.json": `{"devDependencies":{"vite":"*"}}`, "server.py": ""}, nil},
		{"python with frontend", map[string]string{"package.json": `{}`, "pyproject.toml": "[project]\ndependencies = [\"holon-sh @ https://example.com/sdk.tar.gz\"]"}, []string{TargetPy}},
		{"all", map[string]string{"package.json": `{"devDependencies":{"holon-sh":"*","holon-ui":"*"}}`, "requirements.txt": "holon-sh==1.0.0"}, []string{TargetTS, TargetUI, TargetPy}},
		{"go", map[string]string{"go.mod": "module app\nrequire (\n github.com/holon-sh/sdk-go v0.0.1\n)\n"}, []string{TargetGo}},
		{"poetry dev", map[string]string{"pyproject.toml": "[tool.poetry.dev-dependencies]\nholon_sh = \"*\"\n"}, []string{TargetPy}},
		{"pdm dev", map[string]string{"pyproject.toml": "[tool.pdm.dev-dependencies]\nlint = [\"holon-sh\"]\n"}, []string{TargetPy}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testfiles.Write(t, dir, tc.files)
			if got, err := DeclaredTargets(dir); !slices.Equal(got, tc.want) || err != nil {
				t.Fatalf("targets = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
	dir := t.TempDir()
	put(t, dir, "pyproject.toml", "[project\n")
	if _, err := DeclaredTargets(dir); err == nil {
		t.Fatalf("malformed pyproject.toml accepted")
	}
	const entry = `"#holon-sh": "./generated/holon-sh/index.mjs"`
	for _, c := range []struct{ in, out string }{
		{"{\n  \"name\": \"a\",\n  \"files\": [\"dist\"]\n}\n", "{\n  \"name\": \"a\",\n  \"files\": [\"dist\"],\n  \"imports\": {\n    " + entry + "\n  }\n}\n"},
		{"{\r\n\t\"imports\": {\r\n\t\t\"#lib\": \"./lib.js\"\r\n\t}\r\n}", "{\r\n\t\"imports\": {\r\n\t\t\"#lib\": \"./lib.js\",\r\n\t\t" + entry + "\r\n\t}\r\n}"},
		{`{"imports":{"#holon-sh":{"browser":"./x.mjs"}}}`, ""},
	} {
		if out, err := AddPackageMember([]byte(c.in), "imports", "#holon-sh", "./generated/holon-sh/index.mjs"); err != nil || string(out) != c.out {
			t.Errorf("AddPackageMember(%q) = %q, %v; want %q", c.in, out, err, c.out)
		}
	}
}

func TestParseAndRequiredSources(t *testing.T) {
	cwd, _ := os.Getwd()
	for _, tc := range []struct {
		arg  string
		want Source
	}{
		{"orders=../orders/server.py", Source{Alias: "orders", Server: Path{Dir: filepath.Join(cwd, "../orders/server.py")}}},
		{"https://registry.modelcontextprotocol.io/v0.1/servers/io.github.upstash%2Fcontext7/versions/4.4.4", Source{Server: Registry{Name: "io.github.upstash/context7", Version: "4.4.4", Registry: "https://registry.modelcontextprotocol.io"}}},
		{"docs=https://registry.example/v0/servers/example.com%2Fdocs/versions/1.0.0", Source{Alias: "docs", Server: Registry{Name: "example.com/docs", Version: "1.0.0", Registry: "https://registry.example"}}},
		{"https://huggingface.co/mcp", Source{Server: Endpoint("https://huggingface.co/mcp")}},
		{"pets=./pets.yml", Source{Alias: "pets", Server: OpenAPI(filepath.Join(cwd, "pets.yml"))}},
		{"https://api.example.test/openapi.json", Source{Server: Endpoint("https://api.example.test/openapi.json")}},
	} {
		if got, err := ParseSource(tc.arg); err != nil || got != tc.want {
			t.Errorf("ParseSource(%q) = %+v, %v; want %+v", tc.arg, got, err, tc.want)
		}
	}
	for _, arg := range []string{"orders=", "https://registry.example/v0/servers/example.com%2Forders/versions/latest", "https://user:secret@x.example/mcp"} {
		if _, err := ParseSource(arg); err == nil {
			t.Errorf("ParseSource(%q) accepted an invalid source", arg)
		}
	}
	const prefix = `{"name":"example.com/checkout","version":"1.0.0","description":"Checkout","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":`
	for _, tc := range []struct {
		name, data string
		want       map[string]Source
	}{
		{"registry references and urls", prefix + `{"requires":{"orders":{"name":"example.com/orders","version":"1.0.0"},"docs":{"name":"example.com/documentation","version":"4.4.4","registry":"https://registry.example"},"chat":{"url":"https://mcp.example/mcp"}}}}}}`,
			map[string]Source{
				"chat":   {Alias: "chat", Server: Endpoint("https://mcp.example/mcp")},
				"docs":   {Alias: "docs", Server: Registry{Name: "example.com/documentation", Version: "4.4.4", Registry: "https://registry.example"}},
				"orders": {Alias: "orders", Server: Registry{Name: "example.com/orders", Version: "1.0.0"}},
			}},
		{"invalid descriptor", `{"name":"checkout","version":"1.0.0","description":"Checkout"}`, nil},
		{"invalid alias", prefix + `{"requires":{"Orders":{"name":"example.com/orders","version":"1.0.0"}}}}}}`, nil},
		{"unknown requires member", prefix + `{"requires":{"docs":{"url":"https://mcp.example/mcp","header":[]}}}}}}`, nil},
		{"a url with a version", prefix + `{"requires":{"docs":{"url":"https://mcp.example/mcp","version":"1.0.0"}}}}}}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			put(t, root, "server.json", tc.data)
			requires, err := Requires(root)
			if tc.want == nil {
				if err == nil {
					t.Fatalf("Requires accepted %s", tc.data)
				}
				return
			}
			ok(t, err)
			got := map[string]Source{}
			for alias, req := range requires {
				got[alias] = must(RequiredSource(alias, req, Path{}))(t)
			}
			if !maps.Equal(got, tc.want) {
				t.Fatalf("required sources = %#v; want %#v", got, tc.want)
			}
		})
	}
	if _, err := RequiredSource("docs", mcpregistry.Requirement{}, Path{}); err == nil {
		t.Fatal("RequiredSource accepted a requirement with no server")
	}
}

func TestAppConsumerFindsTheOwnServer(t *testing.T) {
	const node = `import { McpServer } from "@modelcontextprotocol/server";`
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
		fails bool
	}{
		{"a web server beside an MCP server and a page", map[string]string{"server.js": "export default {};", "src/page.ts": node, "server/server.ts": node}, "server", false},
		{"a compiled binary named server", map[string]string{"server": ""}, "", false},
		{"two servers", map[string]string{"server.py": pythonProvider, "server/server.py": pythonProvider}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testfiles.Write(t, dir, tc.files)
			c, err := AppConsumer("app", dir)
			if (err != nil) != tc.fails {
				t.Fatalf("AppConsumer error = %v, want failure %t", err, tc.fails)
			}
			var got string
			if c != nil {
				got, _ = filepath.Rel(dir, c.Server.Dir)
			}
			if got != tc.want {
				t.Fatalf("own server = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClientsAreWrittenUnderEachAppsName(t *testing.T) {
	c, extract := checkoutConsumer(t, TargetTS, TargetUI, TargetPy)
	c.Name = "till"
	for _, tc := range []struct{ alias, server, page string }{{"", "till", "checkout"}, {"shop", "shop", "shop"}} {
		c.Alias = tc.alias
		prepared := must(Prepare(t.Context(), []Consumer{c}, Options{Run: extract}))(t)
		stage := t.TempDir()
		for range 2 {
			ok(t, prepared.WriteClients("till", stage))
		}
		for _, name := range []string{
			"generated/holon-sh/tools/" + tc.server + "/index.d.mts", "generated/holon-ui/tools/" + tc.page + "/index.mjs",
			"generated/holon-ui/resources/" + tc.page + "/index.mjs", "holon/apps/" + tc.server + "/__init__.py",
		} {
			read(t, stage, name)
		}
		for _, name := range []string{"tools/" + tc.server + "/index.mjs", "resources", "events"} {
			if _, err := os.Stat(filepath.Join(stage, "generated/holon-sh", name)); err == nil {
				t.Fatalf("under alias %q wrote generated/holon-sh/%s", tc.alias, name)
			}
		}
		if requires := prepared.Metadata()["till"].Requires; len(requires) != 1 {
			t.Fatalf("requires = %v", requires)
		}
	}
}

func TestPrepareRefusesNamesItCannotGenerate(t *testing.T) {
	event := &Contract{Events: []Event{{Name: "order.shipped", Input: json.RawMessage(`{"type":"object"}`), Payload: json.RawMessage(`{}`)}}}
	for _, tc := range []struct {
		name, target string
		aliases      []string
		want         string
	}{
		{"events and tools in one Python package", TargetPy, []string{"orders", "orders-events"}, "the events of alias orders and the tools of alias orders-events both become holon/apps/orders_events; write ALIAS= for one of them"},
		{"two aliases in one Go package", TargetGo, []string{"my-orders", "myorders"}, "the tools of alias my-orders and the tools of alias myorders both become holon/myorders; write ALIAS= for one of them"},
		{"a dependency under the own server's name", TargetTS, []string{"app"}, "the own server and a dependency both become apps.app; write ALIAS= for one of them"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Consumer{Name: "app", Dir: t.TempDir(), Targets: []string{tc.target}, ServerUnread: true}
			for _, alias := range tc.aliases {
				c.Sources = append(c.Sources, Source{Alias: alias, Server: document(t, &Metadata{Identity: Identity{Name: alias, Version: "1"}, Schema: event})})
			}
			if _, err := Prepare(t.Context(), []Consumer{c}, Options{}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Prepare = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestConsumersAnnounceTheirManifestIdentity(t *testing.T) {
	const node = `{"name":"@example/checkout","version":"1.2.3","dependencies":{"holon-sh":"*"}}`
	const python = "[build-system]\nrequires = ['hatchling']\n\n[project]\nname = 'checkout'\nversion = \"2.0\"\ndependencies = [\"holon-sh\"]\n\n[project.urls]\nname = \"https://example.com\"\n"
	for _, tc := range []struct {
		name    string
		files   map[string]string
		targets []string
		want    Identity
	}{
		{"package.json", map[string]string{"package.json": node}, []string{TargetTS}, Identity{"@example/checkout", "1.2.3"}},
		{"go.mod", map[string]string{"go.mod": "module example.com/checkout\n\ngo 1.27\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n"}, []string{TargetGo}, Identity{"example.com/checkout", "0.0.0"}},
		{"only manifests of declared slots", map[string]string{"package.json": `{"name":"frontend"}`, "pyproject.toml": python}, []string{TargetPy}, Identity{"checkout", "2.0"}},
		{"server.json first", map[string]string{"package.json": node, "server.json": `{"name":"example.com/checkout","version":"3.0.0","description":"Checkout"}`}, []string{TargetTS}, Identity{"example.com/checkout", "3.0.0"}},
		{"an unnamed project", map[string]string{"package.json": `{"private":true}`}, []string{TargetTS}, Identity{"app", "0.0.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testfiles.Write(t, dir, tc.files)
			c := Consumer{Name: "app", Dir: dir, Targets: tc.targets, Sources: []Source{{Server: document(t, ordersMetadata())}}}
			if got := must(Prepare(t.Context(), []Consumer{c}, Options{}))(t).Metadata()["app"].Identity; got != tc.want {
				t.Fatalf("identity = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestPrepareRejectsWhatItCannotResolve(t *testing.T) {
	root := t.TempDir()
	app := filepath.Join(root, "app")
	put(t, app, "package.json", `{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`)
	for _, name := range []string{"orders", "orders-copy", "broken", "odd"} {
		writeProvider(t, filepath.Join(root, name), strings.TrimSuffix(name, "-copy"), pythonProvider)
	}
	testfiles.Write(t, root, map[string]string{
		"odd/server.json":    `{"name":"example.com/---","version":"1.0.0","description":"Odd"}`,
		"nameless/server.py": pythonProvider, "go/server.go": "package main\n",
	})
	results := map[string]any{
		"example.com/orders": listing(lookupTool), "example.com/broken": &RunnerError{Status: 2, Stderr: "tools are registered dynamically"},
		"example.com/---": listing(lookupTool), "": Served{ServerInfo: json.RawMessage(`{"name":"provider"}`)},
	}
	source := func(name string) Source { return Source{Server: Path{Dir: filepath.Join(root, name)}} }
	orders := source("orders")
	for _, tc := range []struct {
		name    string
		server  Path
		sources []Source
		want    string
	}{
		{name: "unnamed server", sources: []Source{source("nameless")}, want: "declare the server's name, version and description in its MCP constructor, or add a server.json"},
		{name: "go without server.json", sources: []Source{source("go")}, want: "needs a server.json"},
		{name: "extraction diagnostic", sources: []Source{source("broken")}, want: "tools are registered dynamically"},
		{name: "invalid derived alias", sources: []Source{source("odd")}, want: `cannot derive a client name from "example.com/---"; write ALIAS=`},
		{name: "duplicate alias", sources: []Source{orders, source("orders-copy")}, want: "both become apps.orders"},
		{name: "own server outside the consumer", server: orders.Server.(Path), want: "is outside"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Prepare(t.Context(), []Consumer{{Name: "app", Dir: app, Targets: []string{TargetTS}, Server: tc.server, Sources: tc.sources}}, Options{Run: fakeRun(results)}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Prepare = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestGenerateKeepsFilesItDidNotWrite(t *testing.T) {
	const mine, generated = "mine\n", " Code generated by flong. DO NOT EDIT.\n"
	for _, tc := range []struct {
		target, name, text, link, to string
		kept                         bool
	}{
		{target: TargetTS, name: "generated/holon-sh/tools/orders/notes.ts", text: mine, kept: true},
		{target: TargetTS, name: "generated/holon-sh/index.mjs", text: mine + "//" + generated, kept: true},
		{target: TargetTS, name: "generated/holon-sh/tools/gone/index.mjs", text: "//" + generated},
		{target: TargetTS, name: "elsewhere/holon-sh/index.mjs", text: "//" + generated, link: "generated", to: "elsewhere", kept: true},
		{target: TargetTS, name: "index.mjs", text: "//" + generated, link: "generated/holon-sh/index.mjs", to: "index.mjs", kept: true},
		{target: TargetPy, name: "holon/__init__.py", text: mine, kept: true},
		{target: TargetPy, name: "holon/apps/orders/__pycache__/x.pyc", text: mine},
		{target: TargetPy, name: "holon/apps/orders/__init__.py", text: "#" + generated},
		{target: TargetGo, name: "holon/apps/orders/__init__.py", text: "#" + generated, kept: true},
	} {
		dir := t.TempDir()
		testfiles.Write(t, dir, map[string]string{"package.json": "{}", ".venv/bin/python": "", tc.name: tc.text})
		writeProvider(t, dir, "orders", pythonProvider)
		runtimePackage(t, dir, "holon-sh")
		if tc.link != "" {
			ok(t, errors.Join(os.MkdirAll(filepath.Join(dir, filepath.Dir(tc.link)), 0o755), os.Symlink(filepath.Join(dir, tc.to), filepath.Join(dir, tc.link))))
		}
		err := Generate(t.Context(), []Consumer{{Name: "orders", Dir: dir, Server: Path{Dir: dir}, Targets: []string{tc.target}}}, Options{Run: fakeRun(map[string]any{"example.com/orders": listing(lookupTool)})})
		if tc.kept && (err == nil || read(t, dir, tc.name) != tc.text) || !tc.kept && err != nil {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestGenerateInstallsADeclaredRuntime(t *testing.T) {
	t.Setenv("VIRTUAL_ENV", "")
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	stand := func(commands []string, first, last string) {
		for i, cmd := range commands {
			script := "#!/bin/sh\n"
			if i == 0 {
				script += first + "\n"
			}
			if i == len(commands)-1 {
				script += last + "\n"
			}
			put(t, bin, cmd, script)
			ok(t, os.Chmod(filepath.Join(bin, cmd), 0o755))
		}
	}
	c, extract := checkoutConsumer(t, TargetTS)
	python, page, elsewhere := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{python, page, elsewhere} {
		testfiles.Write(t, dir, map[string]string{
			"pyproject.toml": "[project]\nname = \"app\"\nversion = \"1\"\nrequires-python = \">=3.12\"\ndependencies = [\"holon-sh\"]\n",
			"uv.lock":        "version = 1\nrequires-python = \">=3.12\"\n",
		})
	}
	testfiles.Write(t, page, map[string]string{"package.json": `{"packageManager":"pnpm@11.25.0","dependencies":{"holon-ui":"^0.0.1"}}`, ".venv/.gitignore": "*"})
	ok(t, os.MkdirAll(filepath.Join(page, ".venv", "bin"), 0o755))
	ok(t, os.Symlink("/usr/bin/env", filepath.Join(page, ".venv", "bin", "python")))
	for _, tc := range []struct {
		installed string
		commands  []string
		consumer  Consumer
	}{
		{"node_modules/holon-sh/package.json", []string{"npm"}, c},
		{".venv/bin/python", []string{"uv"}, Consumer{Name: "app", Dir: python, Targets: []string{TargetPy}}},
		{"node_modules/holon-ui/package.json", []string{"uv", "pnpm"}, Consumer{Name: "page", Dir: page, Targets: []string{TargetUI}}},
	} {
		stand(tc.commands, "mkdir -p "+filepath.Dir(tc.installed), "touch "+tc.installed)
		var output bytes.Buffer
		if err := Generate(t.Context(), []Consumer{tc.consumer}, Options{Stdout: &output, Stderr: &output, Run: extract}); err != nil {
			t.Fatalf("%s: generate: %v\n%s", tc.installed, err, &output)
		}
		if _, err := os.Stat(filepath.Join(tc.consumer.Dir, tc.installed)); err != nil {
			t.Fatalf("%s was not installed: %v", tc.installed, err)
		}
		stand(tc.commands, "exit 17", "exit 17")
		ok(t, Generate(t.Context(), []Consumer{tc.consumer}, Options{Run: extract}))
	}
	stand([]string{"uv"}, "", "")
	ok(t, Generate(t.Context(), []Consumer{{Name: "app", Dir: elsewhere, Targets: []string{TargetPy}}}, Options{Run: extract}))
}

func committedContract(t *testing.T, dir string, m *Metadata) {
	t.Helper()
	put(t, dir, ContractFile, string(must(json.MarshalIndent(m, "", "  "))(t))+"\n")
}

func TestCommittedContractsAndRunners(t *testing.T) {
	need(t, "typescript")
	orders := t.TempDir()
	testfiles.Write(t, orders, map[string]string{
		"server.ts":   "import { McpServer, createMcpHandler } from \"@modelcontextprotocol/server\";\nimport Database from \"better-sqlite3\";\nexport const driver = Database;\nexport default createMcpHandler(() => new McpServer({ name: \"orders\", version: \"1\" }));",
		"server.json": `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`,
	})
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, Options{}); err == nil {
		t.Fatal("resolved without the package or a committed contract")
	}
	committedContract(t, orders, ordersMetadata())
	if doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, Options{}); err != nil || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "lookup" {
		t.Fatalf("committed contract = %+v, %v", doc, err)
	}
	other := ordersMetadata()
	other.Identity.Version = "2.0.0"
	committedContract(t, orders, other)
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, Options{}); err == nil {
		t.Fatal("accepted a committed contract for another version")
	}

	root := t.TempDir()
	orders, app := filepath.Join(root, "orders"), filepath.Join(root, "app")
	writeProvider(t, orders, "orders", pythonProvider)
	put(t, app, "package.json", "{}")
	c := Consumer{Name: "app", Dir: app, Targets: []string{TargetTS}, Sources: []Source{{Server: Path{Dir: orders}}}}
	options := Options{Run: fakeRun(map[string]any{"example.com/orders": listing(ordersMetadata().Schema.Tools...)})}
	committedContract(t, orders, ordersMetadata())
	must(Prepare(t.Context(), []Consumer{c}, options))(t)
	for _, tools := range [][]Tool{{}, {lookupTool, statusTool}} {
		stale := ordersMetadata()
		stale.Schema.Tools = tools
		committedContract(t, orders, stale)
		if _, err := Prepare(t.Context(), []Consumer{c}, options); err == nil {
			t.Fatal("accepted a stale committed contract")
		}
	}
	if doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, options); err != nil || doc.Schema.Tools[0].Name != "lookup" {
		t.Fatalf("printed contract = %+v, %v", doc, err)
	}

	answers := listing(Tool{Name: "read", Input: json.RawMessage(`{"type":"object"}`)}, lookupTool)
	answers.Lists["resources/list"] = ServedList{Error: "Method not found"}
	answers.Lists["events/list"] = ServedList{Error: "events are broken"}
	answers.Capabilities.AddExtension(eventsExtension, nil)
	options = Options{Run: fakeRun(map[string]any{"example.com/orders": answers})}
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, options); err == nil {
		t.Fatal("accepted a declared list that failed")
	}
	delete(answers.Capabilities.Extensions, eventsExtension)
	if doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, options); err != nil || len(doc.Schema.Tools) != 2 || doc.Schema.Tools[0].Name != "lookup" || doc.Schema.Resources != nil {
		t.Fatalf("contract = %+v, %v", doc, err)
	}

	served := listing(Tool{Name: "read", Input: json.RawMessage(`{"type":"object"}`)})
	served.ServerInfo = json.RawMessage(`{"name":"example.com/live","version":"99","description":"live"}`)
	for _, tc := range []struct {
		name, descriptor string
		want             Identity
	}{
		{"the running server names a source without a server.json", "", Identity{"example.com/live", "99"}},
		{"a server.json keeps naming its source", `{"name":"example.com/orders","version":"1.0.0","description":"orders"}`, Identity{"example.com/orders", "1.0.0"}},
	} {
		dir := t.TempDir()
		put(t, dir, "server.py", pythonProvider)
		if tc.descriptor != "" {
			put(t, dir, "server.json", tc.descriptor)
		}
		noRun := Options{Run: func(context.Context, string, string, []string, io.Writer) error { return errors.New("ran the server") }}
		if doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: dir, Served: &served}}, noRun); err != nil || doc.Identity != tc.want || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "read" {
			t.Fatalf("%s: contract = %+v, %v", tc.name, doc, err)
		}
	}

	outside := t.TempDir()
	put(t, outside, "hosts", "")
	ok(t, os.Symlink(filepath.Join(outside, "hosts"), filepath.Join(orders, "hosts")))
	source := Path{Dir: orders, Served: &Served{ServerInfo: json.RawMessage(`{"name":"example.com/orders","version":"1.0.0"}`)}}
	if _, err := ResolveDocument(t.Context(), Source{Server: source}, Options{}); err == nil {
		t.Fatal("ResolveDocument accepted a link out of the source")
	}
	if err := Generate(t.Context(), []Consumer{{Name: "orders", Dir: orders, Server: source}}, Options{}); err == nil {
		t.Fatal("Generate accepted a link out of the source")
	}
}

func liveServer(t *testing.T, name, version string, events bool) *httptest.Server {
	t.Helper()
	var opts *mcp.ServerOptions
	if events {
		opts = &mcp.ServerOptions{Capabilities: &mcp.ServerCapabilities{}}
		opts.Capabilities.AddExtension(eventsExtension, nil)
	}
	server := mcp.NewServer(&mcp.Implementation{Name: name, Version: version, Description: name}, opts)
	if opts != nil {
		pages := map[string]*listEventsResult{
			"":  {Events: []Event{{Name: "order.shipped", Input: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`), Payload: json.RawMessage(`{"type":"string"}`)}}, NextCursor: "2"},
			"2": {Events: []Event{{Name: "order.opened", Input: json.RawMessage(`{"type":"object"}`), Payload: json.RawMessage(`{}`)}}},
		}
		ok(t, mcp.AddReceivingCustomMethod(server, "events/list", func(_ context.Context, _ *mcp.ServerSession, p *listEventsParams) (*listEventsResult, error) {
			return pages[p.Cursor], nil
		}))
	}
	schema := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`)
	server.AddTool(&mcp.Tool{Name: "read", InputSchema: schema, OutputSchema: schema}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		t.Error("contract discovery executed a tool")
		return &mcp.CallToolResult{}, nil
	})
	for _, r := range []*mcp.Resource{{URI: "orders://typed", Name: "typed", Meta: mcp.Meta{"sh.holon/outputSchema": map[string]any{"type": "string"}}}, {URI: "orders://untyped", Name: "untyped"}} {
		server.AddResource(r, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			t.Error("contract discovery read a resource")
			return &mcp.ReadResourceResult{}, nil
		})
	}
	served := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(served.Close)
	return served
}

func liveServerBehind(t *testing.T, check func(string) bool) *httptest.Server {
	t.Helper()
	live := liveServer(t, "orders", "99", true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch auth := r.Header.Get("Authorization"); {
		case check(auth):
			live.Config.Handler.ServeHTTP(w, r)
		case r.Header.Get("Mcp-Method") == "":
			http.Error(w, "bad request", http.StatusBadRequest)
		case auth == "":
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		default:
			http.Error(w, "forbidden", http.StatusForbidden)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func tokenlessServer(t *testing.T) *httptest.Server {
	t.Helper()
	return liveServerBehind(t, func(auth string) bool {
		if auth != "" {
			t.Errorf("received %q", auth)
		}
		return true
	})
}

func TestEndpointResolution(t *testing.T) {
	server := liveServerBehind(t, func(auth string) bool { return auth == "Bearer good-value" })
	endpoint := server.URL + "/mcp/orders"
	for _, tc := range []struct {
		name, alias, env, signedIn, want string
		signInErr                        error
	}{
		{"refused", "my-docs", "MY_DOCS_MCP_TOKEN=bad-value", "good-value", "HTTP 403; the token came from MY_DOCS_MCP_TOKEN", nil},
		{"missing", "docs", "OTHER_MCP_TOKEN=good-value", "", "HTTP 401; if it needs a token, set DOCS_MCP_TOKEN", nil},
		{"no alias to name it", "", "DOCS_MCP_TOKEN=good-value", "", "HTTP 401; if it needs a token, write ALIAS=URL and set ALIAS_MCP_TOKEN", nil},
		{"signed in", "", "", "good-value", "", nil},
		{"signed in and refused", "", "", "bad-value", "HTTP 403; the token came from signing in", nil},
		{"signed out", "", "", "", "not signed in", errors.New("not signed in")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signedIn := false
			signIn := func(_ context.Context, resource string) (string, error) {
				if signedIn || resource != endpoint {
					t.Errorf("signed in again, or for %s rather than %s", resource, endpoint)
				}
				signedIn = true
				return tc.signedIn, tc.signInErr
			}
			doc, err := ResolveDocument(t.Context(), Source{Alias: tc.alias, Server: Endpoint(endpoint)}, Options{Env: []string{tc.env}, SignIn: signIn})
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "-value") {
					t.Fatalf("ResolveDocument = %v, want %q without the token", err, tc.want)
				}
			} else if err != nil || len(doc.Schema.Tools) != 1 {
				t.Fatalf("ResolveDocument = %+v, %v", doc, err)
			}
		})
	}
	consumer := func(alias string) Consumer {
		return Consumer{Name: alias, Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{{Alias: alias, Server: Endpoint(server.URL)}}}
	}
	if _, err := Prepare(t.Context(), []Consumer{consumer("signed"), consumer("unsigned")}, Options{Env: []string{"SIGNED_MCP_TOKEN=good-value"}}); err == nil || !strings.Contains(err.Error(), "set UNSIGNED_MCP_TOKEN") {
		t.Fatalf("Prepare = %v, want the alias without a token refused", err)
	}
	other := tokenlessServer(t).URL
	named := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("the named origin received %q", r.Header.Get("Authorization"))
		}
		http.Redirect(w, r, other, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(named.Close)
	t.Setenv("DOCS_MCP_TOKEN", "secret")
	follow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	must(ResolveDocument(t.Context(), Source{Alias: "docs", Server: Endpoint(named.URL)}, Options{HTTPClient: follow}))(t)

	live := liveServer(t, "Orders Live", "99", true)
	meta := must(ResolveDocument(t.Context(), Source{Server: Endpoint(live.URL)}, Options{HTTPClient: live.Client()}))(t)
	bareServer := liveServer(t, "bare", "", false)
	bare := must(ResolveDocument(t.Context(), Source{Server: Endpoint(bareServer.URL)}, Options{HTTPClient: bareServer.Client()}))(t)
	if meta.Identity != (Identity{"Orders Live", "99"}) || bare.Identity != (Identity{"bare", "0.0.0"}) {
		t.Fatalf("identities: %+v, %+v", meta.Identity, bare.Identity)
	}
	if resources := string(mustJSON(t, meta.Schema.Resources)); resources != `[{"uri":"orders://typed","outputSchema":{"type":"string"}},{"uri":"orders://untyped","outputSchema":{}}]` {
		t.Fatalf("resource schemas: %s", resources)
	}
	if events := string(mustJSON(t, meta.Schema.Events)); events != `[{"name":"order.opened","inputSchema":{"type":"object"},"payloadSchema":{}},{"name":"order.shipped","inputSchema":{"type":"object","properties":{"id":{"type":"string"}}},"payloadSchema":{"type":"string"}}]` || bare.Schema.Events != nil {
		t.Fatalf("events = %s, bare = %v", events, bare.Schema.Events)
	}
	c := Consumer{Name: "app", Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{{Server: Endpoint(live.URL)}}}
	prepared := must(Prepare(t.Context(), []Consumer{c}, Options{HTTPClient: live.Client()}))(t)
	if ref := prepared.Metadata()["app"].Requires["orders-live"]; prepared.Documents()[ref] == nil {
		t.Fatalf("alias not derived from serverInfo: %+v", prepared.Metadata()["app"].Requires)
	}
}

func TestRegistrySourceResolution(t *testing.T) {
	identity := Identity{"example.com/orders", "1.0.0"}
	live := tokenlessServer(t)
	var record string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/v0.1/servers/example.com%2Forders/versions/1.0.0" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"server":` + record + `}`))
	}))
	t.Cleanup(server.Close)
	base := `{"name":"example.com/orders","version":"1.0.0","description":"Orders"`
	remote := `,"remotes":[{"type":"streamable-http","url":"` + live.URL + `"}]`
	oci := `,"packages":[{"registryType":"oci","identifier":"images.example/orders:1.0.0"}]`
	wrongIdentity := ordersMetadata()
	wrongIdentity.Identity.Name = "example.com/other"
	docker := filepath.Join(t.TempDir(), ".docker")
	put(t, docker, "config.json", `{"auths":{"images.example":{"auth":"`+base64.StdEncoding.EncodeToString([]byte("user:secret"))+`"}}}`)
	original := append([]byte(" "), mustJSON(t, ordersMetadata())...)
	for _, tc := range []struct {
		name, record, tool string
		image              http.RoundTripper
		env                []string
	}{
		{"oci before remote", base + oci + remote + `}`, "lookup", nil, nil},
		{"oci with the docker config's credentials", base + oci + `}`, "lookup", imageTransport(t, ordersMetadata(), true, false), []string{"DOCKER_CONFIG=" + docker}},
		{"oci with the credentials under HOME", base + oci + `}`, "lookup", imageTransport(t, ordersMetadata(), true, false), []string{"HOME=" + filepath.Dir(docker), "DOCKER_CONFIG="}},
		{"oci without a contract falls through to remote", base + oci + remote + `}`, "read", imageTransport(t, nil, false, false), nil},
		{"oci identity mismatch", base + oci + `}`, "", imageTransport(t, wrongIdentity, false, false), nil},
		{"oci blob that does not match its digest", base + oci + `}`, "", imageTransport(t, ordersMetadata(), false, true), nil},
		{"oci error propagates", base + `,"packages":[{"registryType":"oci","identifier":"orders:1.0.0"},{"registryType":"oci","identifier":"images.example/orders:1.0.0"}]` + remote + `}`, "", nil, nil},
		{"neither", base + `,"packages":[{"registryType":"npm","identifier":"orders"}]}`, "", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record = tc.record
			img := tc.image
			if img == nil {
				img = imageTransport(t, ordersMetadata(), false, false)
			}
			hosts := map[string]http.RoundTripper{
				strings.TrimPrefix(server.URL, "https://"): server.Client().Transport,
				strings.TrimPrefix(live.URL, "http://"):    http.DefaultTransport,
				"images.example":                           img,
			}
			client := &http.Client{Transport: registryResponse(func(r *http.Request) (*http.Response, error) {
				if rt, found := hosts[r.URL.Host]; found {
					return rt.RoundTrip(r)
				}
				return nil, fmt.Errorf("unexpected request host: %s", r.URL.Host)
			})}
			ref := protocol.RegistryRef{Name: identity.Name, Version: identity.Version, Registry: server.URL}
			c := Consumer{Name: "caller", Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{{Alias: "orders", Server: Registry(ref)}}}
			prepared, err := Prepare(t.Context(), []Consumer{c}, Options{HTTPClient: client, Env: append([]string{"DOCKER_CONFIG=" + t.TempDir(), "ORDERS_MCP_TOKEN=secret"}, tc.env...)})
			if tc.tool == "" {
				if err == nil {
					t.Fatal("Prepare resolved the source")
				}
				return
			}
			ok(t, err)
			digestRef := prepared.Metadata()["caller"].Requires["orders"]
			doc := prepared.Documents()[digestRef]
			if doc == nil || doc.Identity != identity || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != tc.tool {
				t.Fatalf("Prepare pinned %s as %+v", digestRef, doc)
			}
			if tc.tool == "lookup" && (digestRef != digest.FromBytes(original).String() || !bytes.Equal(doc.Data, original)) {
				t.Fatal("dependency was not pinned to the registry's blob bytes")
			}
		})
	}
}
