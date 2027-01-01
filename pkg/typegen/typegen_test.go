package typegen

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"oras.land/oras-go/v2"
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
	// eventsContract is what an app lists that has an event source and no tools.
	eventsContract = &Contract{Tools: []Tool{}, Events: []Event{{
		Name:    "order_placed",
		Input:   json.RawMessage(`{"type":"object","properties":{"store":{"type":"string"}},"required":["store"]}`),
		Payload: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`),
	}}}
	read = testfiles.Read
	ok   = testfiles.OK
)

// TestMain clears the colors and server tokens that CI or a developer's shell can set.
func TestMain(m *testing.M) {
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); strings.HasSuffix(name, "_COLOR") || strings.HasSuffix(name, "_MCP_TOKEN") {
			_ = os.Unsetenv(name)
		}
	}
	// TestGoClients checks that the server it runs does not see this.
	_ = os.Setenv("SECRET", "1")
	m.Run()
}

func setenv(t *testing.T, env map[string]string) {
	t.Helper()
	for name, value := range env {
		t.Setenv(name, value)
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

func writeProvider(t *testing.T, root, name string) {
	t.Helper()
	put(t, root, "app.py", strings.Replace(pythonProvider, `"provider"`, fmt.Sprintf(`"example.com/%s", version="1.0.0", description=%[1]q`, name), 1))
}

// declares returns what an app declares whose extension is declared.
func declares(declared string) (*mcpregistry.Descriptor, error) {
	served := &Served{ServerInfo: json.RawMessage(`{"name":"example.com/shop","version":"1.2.0","description":"Shop"}`), Capabilities: &mcp.ServerCapabilities{}}
	if declared != "" {
		served.Capabilities.Extensions = map[string]any{appExtension: json.RawMessage(declared)}
	}
	return served.Descriptor("")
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

// fakeRun answers for the server whose name its entry has, as results say.
func fakeRun(results map[string]any) Run {
	return func(_ context.Context, source string, _ []Source, methods []string) (*Served, error) {
		if !slices.Equal(methods, []string{"tools/list", "resources/list", "events/list"}) {
			return nil, fmt.Errorf("the server was asked %q", methods)
		}
		dir, entry, err := serverEntry(source)
		if err != nil {
			return nil, err
		}
		text, err := os.ReadFile(filepath.Join(dir, entry))
		if err != nil {
			return nil, err
		}
		name := regexp.MustCompile(`example\.com/[\w-]+`).FindString(string(text))
		switch r := results[name].(type) {
		case Served:
			if r.ServerInfo == nil {
				r.ServerInfo = json.RawMessage(`{"name":"` + name + `","version":"1.0.0","description":"App"}`)
			}
			return &r, nil
		case error:
			return nil, r
		default:
			return nil, fmt.Errorf("no fake result for %s", name)
		}
	}
}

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
	return clientutil.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec, cl := httptest.NewRecorder(), int64(-1)
		if auth {
			if user, password, ok := r.BasicAuth(); !ok || user != "user" || password != "secret" {
				rec.Header().Set("Www-Authenticate", `Basic realm="images.example"`)
				rec.Header().Set("Content-Type", "application/json")
				rec.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(rec, `{"errors":[{"code":"UNAUTHORIZED","message":"authentication required"}]}`)
				goto done
			}
		}
		if r.URL.Host != "images.example" || !strings.HasPrefix(r.URL.Path, "/v2/orders/") {
			t.Errorf("image dependency requested a different registry: %s", r.URL)
			return nil, fmt.Errorf("unexpected registry request: %s", r.URL)
		}
		switch d, found := docs[filepath.Base(r.URL.Path)]; {
		case r.Method == http.MethodPost:
			rec.Header().Set("Location", r.URL.Path+"1")
			rec.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPut:
			data := must(io.ReadAll(r.Body))(t)
			pushed := content.NewDescriptorFromBytes(r.Header.Get("Content-Type"), data)
			docs[pushed.Digest.String()] = doc{pushed, data}
			rec.WriteHeader(http.StatusCreated)
		case !found:
			rec.WriteHeader(http.StatusNotFound)
		default:
			body := d.data
			if corrupt && strings.Contains(r.URL.Path, "/blobs/") {
				body = bytes.Replace(body, []byte("lookup"), []byte("broken"), 1)
			}
			rec.Header().Set("Content-Type", d.descriptor.MediaType)
			rec.Header().Set("Docker-Content-Digest", d.descriptor.Digest.String())
			_, _ = rec.Write(body)
			cl = int64(len(d.data))
		}
	done:
		resp := rec.Result()
		resp.ContentLength, resp.Request = cl, r
		return resp, nil
	})
}

func checkoutConsumer(t *testing.T, targets ...string) (Consumer, Run) {
	t.Helper()
	root := t.TempDir()
	checkout, orders := filepath.Join(root, "checkout"), filepath.Join(root, "orders")
	writeProvider(t, orders, "orders")
	testfiles.Write(t, checkout, map[string]string{
		"package.json": `{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`,
		"server.ts":    "export default {}; // example.com/checkout\n",
	})
	c := Consumer{Name: "checkout", Dir: checkout, Targets: targets, Server: Path{Dir: filepath.Join(checkout, "server.ts")}, Sources: []Source{{Server: Path{Dir: orders}}}}
	return c, fakeRun(map[string]any{"example.com/checkout": listing(statusTool), "example.com/orders": listing(lookupTool)})
}

func TestChanges(t *testing.T) {
	const (
		order     = `{"type":"object","properties":{"id":{"type":"string"},"n":{"type":"number","maximum":1.0,"anyOf":[{"const":{"title":"t"}}]}},"required":["id","n"]}`
		annotated = `{"$comment":"c","type":"object","required":["n","id"],"properties":{"n":{"maximum":1.0,"type":"number","title":"N","anyOf":[{"title":"c","const":{"title":"t"}}]},"id":{"type":"string","description":"The id","examples":["1"]}}}`
		named     = `{"type":"object","properties":{"id":{"type":"string"},"n":{"type":"number","maximum":1.0,"anyOf":[{"const":{"title":"t"}}]},"title":{"$ref":"#/$defs/T"}},"required":["id","n"],"$defs":{"T":{}}}`
		needed    = `{"type":"object","properties":{"id":{"type":"string"},"n":{"type":"number","maximum":1.0,"anyOf":[{"const":{"title":"t"}}]},"title":{}},"required":["id","n","title"]}`
		untitled  = `{"type":"object","properties":{"id":{"type":"string"},"n":{"type":"number","maximum":1.0,"anyOf":[{"const":{}}]}},"required":["id","n"]}`
	)
	held := func(schema string) string { return `{"type":"object","properties":{"order":` + schema + `}}` }
	contract := func(tools []Tool, resource, input, payload string) *Metadata {
		return &Metadata{Identity: Identity{"a", "1"}, Schema: &Contract{
			Tools: tools, Resources: []Resource{{URI: "orders://a", Output: json.RawMessage(resource)}},
			Events: []Event{{Name: "paid", Input: json.RawMessage(input), Payload: json.RawMessage(payload)}},
		}}
	}
	get := func(in, out string) Tool {
		return Tool{Name: "get", Input: json.RawMessage(in), Output: json.RawMessage(out)}
	}
	list, told := Tool{Name: "list", Input: json.RawMessage(order)}, Tool{Name: "list", Input: json.RawMessage(order), Returns: "void"}
	typed, added := Tool{Name: "list", Input: list.Input, Output: list.Input}, Tool{Name: "new", Input: list.Input, Output: list.Input}
	tools := []Tool{get(order, order), list}
	expected := contract(tools, order, order, order)
	tasks := contract(tools, order, order, order)
	tasks.Schema.Tasks = true
	declared := func(annotations string) *Metadata {
		export := get(order, order)
		export.Annotations = json.RawMessage(annotations)
		return contract([]Tool{export}, order, order, order)
	}
	for _, tc := range []struct {
		name                string
		expected, published *Metadata
		want                int
	}{
		{"annotations and order", expected, contract([]Tool{list, get(annotated, annotated)}, annotated, annotated, annotated), 0},
		{"a tool more", expected, contract(append(tools, added), order, order, order), 0},
		{"everything gone", expected, &Metadata{Identity: expected.Identity, Schema: &Contract{}}, 4},
		{"a property named like an annotation", contract([]Tool{get(order, named)}, order, order, order), expected, 1},
		{"a value named like an annotation", expected, contract([]Tool{get(order, untitled), list}, order, order, order), 1},
		{"a custom keyword's schema named like an annotation", contract(nil, `{"x":{"title":{}}}`, order, order), contract(nil, `{"x":{"title":{"type":"string"}}}`, order, order), 1},
		{"an output more", expected, contract([]Tool{get(order, order), typed}, order, order, order), 1},
		{"another kind of output", expected, contract([]Tool{get(order, order), told}, order, order, order), 1},
		{"tasks no more", tasks, expected, 1},
		{"tasks now", expected, tasks, 0},
		{"a read-only tool made destructive", declared(`{"readOnlyHint":true}`), declared(`{"readOnlyHint":false,"destructiveHint":true}`), 1},
		{"a resource's contents", expected, contract(tools, untitled, order, order), 1},
		{"an event's arguments", expected, contract(tools, order, untitled, order), 1},
		{"an event's data", expected, contract(tools, order, order, untitled), 1},
		{"an optional argument and a result field more", expected, contract([]Tool{get(named, needed), list}, named, named, needed), 0},
		{"a required argument more", expected, contract([]Tool{get(needed, order), list}, order, order, order), 1},
		{"a first argument", contract([]Tool{get(`{"type":"object"}`, order)}, order, order, order), contract([]Tool{get(`{"type":"object","properties":{"id":{}}}`, order)}, order, order, order), 0},
		{"a field more in what a field holds", contract([]Tool{get(order, held(order))}, order, order, order), contract([]Tool{get(order, held(named))}, order, order, order), 1},
		{"another version", expected, &Metadata{Identity: Identity{"a", "2"}, Schema: expected.Schema}, 0},
		{"a contract that was not read", expected, &Metadata{Identity: expected.Identity}, 0},
	} {
		if changes := Changes(tc.expected, tc.published); len(changes) != tc.want {
			t.Errorf("%s: %q (%d), want %d", tc.name, changes, len(changes), tc.want)
		}
	}
	// An old call may already send n where these accept more than the properties they name.
	for keywords, want := range map[string]int{
		`"additionalProperties":false`:              0,
		`"additionalProperties":{"type":"string"}`:  1,
		`"patternProperties":{"^n":{}}`:             1,
		`"allOf":[{"properties":{"n":{}}}]`:         1,
		`"$ref":"#/$defs/N","$defs":{"N":{}}`:       1,
		`"unevaluatedProperties":{"type":"string"}`: 1,
	} {
		was, now := `{"type":"object",`+keywords+`}`, `{"type":"object","properties":{"n":{"type":"number"}},`+keywords+`}`
		if changes := Changes(contract([]Tool{get(was, order)}, order, order, order), contract([]Tool{get(now, order)}, order, order, order)); len(changes) != want {
			t.Errorf("an argument more beside %s: %q, want %d", keywords, changes, want)
		}
	}
}

// functionsPage lists what the SDKs list for functions and tasks declared with app.fn / app.task, and a plain read-only MCP tool.
const functionsPage = `{"tools":[
	{"name":"export_orders","inputSchema":{"type":"object","properties":{"store":{"type":"string"}},"required":["store"]},"outputSchema":{"type":"object","properties":{"url":{"type":"string"}},"required":["url"]},
		"annotations":{"readOnlyHint":false,"destructiveHint":false}},
	{"name":"look","inputSchema":{"type":"object"},"outputSchema":{"type":"object","properties":{"result":{"type":"string"}},"additionalProperties":{"type":"integer"}},"annotations":{"readOnlyHint":true}},
	{"name":"orders","inputSchema":{"type":"object","properties":{"store":{"type":"string"},"since":{"type":"string"}},"required":["store"]},"outputSchema":{"type":"object","description":"Current order ids.\nresult: not a field","properties":{"result":{"type":"array","items":{"type":"string"}}},"required":["result"]},
		"annotations":{"readOnlyHint":true}},
	{"name":"pack","inputSchema":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]},"outputSchema":{"type":"object","properties":{"result":{"type":"null"}},"required":["result"]},"annotations":{"readOnlyHint":false,"destructiveHint":false}},
	{"name":"summary","inputSchema":{"type":"object"},"outputSchema":{"type":"object","properties":{"result":{"type":"string"}},"required":["result"]},"annotations":{"readOnlyHint":true}}
]}`

// functionsEvents lists what the SDKs list on events/list for standalone events declared with app.event.
const functionsEvents = `{"events":[
	{"name":"order_placed","description":"An order was placed.","delivery":["poll"],"inputSchema":{"type":"object","properties":{"store":{"type":"string","maxLength":64}},"required":["store"]},
		"payloadSchema":{"$ref":"#/$defs/Order","$defs":{"Order":{"type":"object","properties":{"id":{"type":"string"},"sku":{"type":"string"}},"required":["id","sku"]}}}},
	{"name":"pack","delivery":["push"],"inputSchema":{"type":"object"},"payloadSchema":{"$ref":"#/$defs/PackRow","$defs":{"PackRow":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}}}}
]}`

func contractOf(t *testing.T, tools, events string) *Contract {
	t.Helper()
	caps := &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}
	caps.AddExtension(eventsExtension, nil)
	caps.AddExtension(tasksExtension, nil)
	return must(listCatalog(caps, func(method string) ([]json.RawMessage, error) {
		return []json.RawMessage{json.RawMessage(map[string]string{"tools/list": tools, "events/list": events}[method])}, nil
	}))(t)
}

func TestClientsKeepWhatFunctionsDeclare(t *testing.T) {
	doc := must(NewDocument(&Metadata{Identity: Identity{"example.com/reports", "1"}, Schema: contractOf(t, functionsPage, functionsEvents)}))(t)
	metadata := &Metadata{Identity: Identity{"example.com/shop", "1"}, Requires: map[string]string{"re-ports": doc.Digest}, Schema: doc.Schema}
	for _, tc := range []struct {
		target string
		want   map[string][]string
	}{
		{TargetTS, map[string][]string{
			"index.mjs":   {`export { CallError } from "holon-sh/runtime";`, `"re-ports": { tools: tools0, events: events0, annotations: {"export_orders":{"readOnlyHint":false,"destructiveHint":false},`, `returns: {"orders":"value","pack":"void","summary":"value"}, tasks: {"export_orders":true,"look":true,"orders":true,"pack":true,"summary":true}, reads: {"look":true,"orders":true,"summary":true} },`},
			"index.d.mts": {`export { CallError } from "holon-sh/runtime";`},
		}},
		{TargetUI, map[string][]string{
			"index.mjs":   {`export { CallError } from "holon-ui/runtime";`, `"shop": { tools: tools1, events: events1,`, `reads: {"look":true,"orders":true,"summary":true} },`},
			"index.d.mts": {`export { CallError } from "holon-ui/runtime";`},
		}},
		{TargetPy, map[string][]string{
			"__init__.py":           {`from holon.app import CallError as CallError`},
			"re_ports/__init__.pyi": {`# Each method raises holon.apps.CallError if its tool fails. Full docs: client.pyi.`},
		}},
		{TargetGo, map[string][]string{
			"reports/functions.go": {`holon.NewCallError("re-ports", e.Tool, e.Result)`},
		}},
	} {
		c := &preparedConsumer{Name: "shop", Alias: "shop", server: &preparedSource{}}
		files := must(c.clients(tc.target, metadata, map[string]*Document{doc.Digest: doc}))(t)
		for file, lines := range tc.want {
			got := string(files[file])
			for _, line := range lines {
				if !strings.Contains(got, line) {
					t.Errorf("%s %s has no %s\n%s", tc.target, file, line, got)
				}
			}
		}
		for name, content := range files {
			if strings.Contains(string(content), "ToolError") || strings.Contains(string(content), "ToolCallError") {
				t.Errorf("%s %s still mentions legacy ToolError/ToolCallError\n%s", tc.target, name, content)
			}
		}
	}
	plain := must(NewDocument(&Metadata{Identity: Identity{"example.com/reports", "1"}, Schema: &Contract{Tools: []Tool{lookupTool, statusTool}}}))(t)
	c := &preparedConsumer{Name: "shop"}
	pyFiles := must(c.clients(TargetPy, &Metadata{Identity: metadata.Identity, Requires: map[string]string{"reports": plain.Digest}}, map[string]*Document{plain.Digest: plain}))(t)
	if pyFiles["reports/events/__init__.py"] != nil {
		t.Error("py writes reports/events/__init__.py for an app without events")
	}
	eventOnly := must(NewDocument(&Metadata{Identity: Identity{"example.com/events", "1"}, Schema: eventsContract}))(t)
	evMeta := &Metadata{Identity: metadata.Identity, Requires: map[string]string{"events": eventOnly.Digest}}
	evDocs := map[string]*Document{eventOnly.Digest: eventOnly}
	for _, tc := range []struct {
		target, file, want string
	}{
		{TargetTS, "index.d.mts", `subscriptions: events0.Inputs; occurrences: events0.Outputs`},
		{TargetPy, "events/__init__.pyi", `order_placed: _events._Event.Events_order_placed`},
	} {
		files := must(c.clients(tc.target, evMeta, evDocs))(t)
		if !strings.Contains(string(files[tc.file]), tc.want) {
			t.Errorf("event-only %s %s missing %q\n%s", tc.target, tc.file, tc.want, files[tc.file])
		}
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
	orders := Consumer{Name: "orders", Dir: p.Dir, Server: p, Targets: []string{TargetPy}, Sources: []Source{{Alias: "inventory", Server: must(NewDocument(ordersMetadata()))(t)}}}
	prepared := must(Prepare(t.Context(), []Consumer{checkout, orders}, Options{Run: extract}))(t)
	requires := prepared.Metadata()["checkout"].Requires
	ref := requires["orders"]
	if doc := prepared.documents[ref]; len(requires) != 1 || doc == nil || len(doc.Requires) != 1 || doc.Requires["inventory"] == "" {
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

func TestClientsAcceptNewOutputFields(t *testing.T) {
	const closed = `{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`
	const detailed = `{"type":"object","properties":{"id":{"type":"string"},"detail":{"type":"string"}},"required":["id","detail"],"additionalProperties":false}`
	const defs = `"$defs":{"A":` + closed + `,"id":` + detailed + `}`
	for _, tc := range []struct {
		name, schema, value string
		accepted            bool
	}{
		{"new field", `{"additionalProperties":{"type":"array","items":{"$ref":"#/$defs/A"}},` + defs + `}`, `{"a":[{"id":"1","new":1}]}`, true},
		{"new unevaluated field", `{"allOf":[{"properties":{"id":true}}],"unevaluatedProperties":false}`, `{"id":"1","new":1}`, true},
		{"new field of a variant", `{"oneOf":[{"$ref":"#/$defs/A"},{"$ref":"#/$defs/id"}],` + defs + `}`, `{"id":"1","detail":"x","new":1}`, true},
		{"missing field of a variant", `{"oneOf":[{"$ref":"#/$defs/A"},{"$ref":"#/$defs/id"}],` + defs + `}`, `{"detail":"x"}`, false},
		{"string format of a pattern", `{"patternProperties":{"^at":{"format":"date"}},"additionalProperties":false}`, `{"at":"soon"}`, false},
		{"property named like a keyword", `{"properties":{"not":{"$ref":"#/$defs/A"},"additionalProperties":false},"additionalProperties":false,` + defs + `}`, `{"new":1}`, true},
		{"constant", `{"const":{"additionalProperties":false},"enum":[{"additionalProperties":false}]}`, `{"additionalProperties":false}`, true},
		{"dependent property", `{"dependentRequired":{"oneOf":["a"]}}`, `{"anyOf":1}`, true},
		{"condition", `{"if":` + closed + `,"then":false}`, `{"id":"1","new":1}`, true},
		{"condition on a definition", `{"$ref":"#/x/A","x":{"A":{"not":{"$ref":"#/$defs/A"}}},` + defs + `}`, `{"id":"1","new":1}`, true},
		{"at most one match", `{"contains":` + closed + `,"maxContains":1}`, `[{"id":"1"},{"id":"2","new":1}]`, true},
		{"two unions", `{"anyOf":[{"required":["detail"]}],"oneOf":[` + closed + `]}`, `{"id":"1"}`, false},
		{"reference to a variant", `{"properties":{"a":{"oneOf":[` + closed + `]},"b":{"$ref":"#/properties/a/oneOf/0"}}}`, `{"b":{"id":"1"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := must(jsonschema.UnmarshalJSON(bytes.NewReader(relaxSchema(json.RawMessage(tc.schema)))))(t)
			compiler := jsonschema.NewCompiler()
			compiler.AssertFormat()
			ok(t, compiler.AddResource("output.json", schema))
			err := must(compiler.Compile("output.json"))(t).Validate(must(jsonschema.UnmarshalJSON(strings.NewReader(tc.value)))(t))
			if (err == nil) != tc.accepted {
				t.Fatalf("%s: %v", tc.value, err)
			}
		})
	}
}

func TestCheck(t *testing.T) {
	const (
		get = `{"name":"get","inputSchema":{"type":"object"}}`
		run = `{"name":"run","inputSchema":{"type":"object"}}`
	)
	for _, tc := range []struct {
		name          string
		pages, events []string
		rules         map[string]protocol.AccessRule
		serverInfo    string
		refused       bool
		findings      int
	}{
		{"rules for listed tools", []string{"[" + get + "]", "[" + run + "]", "null"}, nil, map[string]protocol.AccessRule{"get": {}, "run": {}}, "", false, -1},
		{"rules for listed events", []string{"[" + get + "]"}, []string{`{"events":[{"name":"order_placed","inputSchema":{"type":"object"},"payloadSchema":{}}]}`}, map[string]protocol.AccessRule{"get": {}, "order_placed": {}}, "", false, -1},
		{"rule for an unlisted tool", []string{"[" + get + "]"}, nil, map[string]protocol.AccessRule{"remove": {}}, "", true, -1},
		{"listed twice", []string{"[" + get + "]", "[" + get + "]"}, nil, nil, "", true, -1},
		{"matching server.json name", nil, nil, nil, `{"name":"example.com/orders"}`, false, 0},
		{"names taken in a client", []string{`[{"name":"render_video","inputSchema":{"type":"object"}},{"name":"renderVideo","inputSchema":{"type":"object"}}]`}, nil, nil, "", false, 6},
		{"mismatched server.json name", nil, nil, nil, `{"name":"orders"}`, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			served := &Served{ServerInfo: json.RawMessage(tc.serverInfo), Capabilities: &mcp.ServerCapabilities{}, Lists: map[string]ServedList{}}
			if tc.pages != nil {
				var pages []json.RawMessage
				for _, page := range tc.pages {
					pages = append(pages, json.RawMessage(`{"tools":`+page+`}`))
				}
				served.Capabilities.Tools = &mcp.ToolCapabilities{}
				served.Lists["tools/list"] = ServedList{Pages: pages}
			}
			if tc.events != nil {
				var pages []json.RawMessage
				for _, page := range tc.events {
					pages = append(pages, json.RawMessage(page))
				}
				served.Capabilities.AddExtension(eventsExtension, nil)
				served.Lists["events/list"] = ServedList{Pages: pages}
			}
			dir := t.TempDir()
			put(t, dir, "server.json", `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`)
			findings, err := served.Check(dir, tc.rules)
			if (err != nil) != tc.refused {
				t.Fatalf("Check = %v, want refused %t", err, tc.refused)
			}
			if tc.findings >= 0 && len(findings) != tc.findings {
				t.Fatalf("findings = %+v, want %d", findings, tc.findings)
			}
		})
	}
}

func TestAServerJSONDeclaresTheAppInItsFolder(t *testing.T) {
	root := t.TempDir()
	testfiles.Write(t, root, map[string]string{
		"python/app.py": "", "typescript/src/app.ts": "", "typescript/package.json": "{}", "go/app.go": "",
		"module/go.mod": "", "module/gateway/main.go": "", "between/go.mod": "", "between/pyproject.toml": "", "between/package.json": "{}",
		"between/orders/cmd/main.go": "", "between/orders/src/main.py": "", "between/orders/src/main.ts": "",
	})
	const declared = `{"name":"example.com/%s","version":"1.0.0","description":"App","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"stock":{}},"egress":[{"host":"{HOST}","ports":[443]}]}}},
		"packages":[{"registryType":"oci","transport":{"type":"streamable-http","url":"http://localhost:8080/mcp"},"environmentVariables":[{"name":"HOST"}]}]}`
	answers := func(extensions map[string]any) Options {
		return Options{Run: func(context.Context, string, []Source, []string) (*Served, error) {
			return &Served{ServerInfo: json.RawMessage(`{"name":"server"}`), Capabilities: &mcp.ServerCapabilities{Extensions: extensions}}, nil
		}}
	}
	for source, dir := range map[string]string{
		"python": "python", "python/app.py": "python", "typescript": "typescript", "typescript/src/app.ts": "typescript", "go": "go", "go/app.go": "go",
		"module/gateway/main.go": "module/gateway", "between/orders/cmd/main.go": "between/orders",
		"between/orders/src/main.py": "between/orders", "between/orders/src/main.ts": "between/orders",
	} {
		file, source := filepath.Join(root, dir, "server.json"), filepath.Join(root, source)
		put(t, root, dir+"/server.json", fmt.Sprintf(declared, path.Base(dir)))
		d := must(Descriptor(t.Context(), source, answers(nil)))(t)
		var runtime protocol.BuildRuntime
		d.Declare(&runtime)
		must(d.ResolvePackage(&runtime, false))(t)
		if d.Name != "example.com/"+path.Base(dir) || !slices.Equal(runtime.Requires, []string{"stock"}) || len(runtime.Egress) != 1 || len(runtime.Env) != 1 || runtime.Port != 8080 {
			t.Errorf("%s declares %s with %+v", source, d.Name, runtime)
		}
		if d, err := Descriptor(t.Context(), source, answers(map[string]any{appExtension: map[string]any{}})); err == nil || !strings.HasPrefix(err.Error(), file+" and the app's own code, which serves the extension sh.holon/app, both declare the app: keep only one of them") {
			t.Errorf("%s = %+v, %v, want an error that names both places", source, d, err)
		}
		for _, invalid := range []string{`{"name":"orders","version":"1.0.0","description":"App"}`, `{"name":"example.com/orders","version":"1.0.0"}`, strings.Replace(fmt.Sprintf(declared, "orders"), "egress", "egres", 1)} {
			put(t, root, dir+"/server.json", invalid)
			if d, err := Descriptor(t.Context(), source, answers(nil)); err == nil || !strings.HasPrefix(err.Error(), file+": ") {
				t.Errorf("%s with %s = %+v, %v, want an error", source, invalid, d, err)
			}
		}
	}
	unread := filepath.Join(root, "typescript/src/server.json")
	put(t, root, "typescript/src/server.json", fmt.Sprintf(declared, "src"))
	if _, err := Descriptor(t.Context(), filepath.Join(root, "typescript"), Options{}); err == nil || !strings.HasPrefix(err.Error(), unread+" is not read") {
		t.Errorf("err = %v, want it to refuse %s", err, unread)
	}
}

func TestDeclaredTargetsAndImports(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   map[string]string
		want    []string
		wantErr bool
	}{
		{"unrelated frontend", map[string]string{"package.json": `{"devDependencies":{"vite":"*"}}`, "server.py": ""}, nil, false},
		{"python with frontend", map[string]string{"package.json": `{}`, "pyproject.toml": "[project]\ndependencies = [\"holon-sh @ https://example.com/sdk.tar.gz\"]"}, []string{TargetPy}, false},
		{"all", map[string]string{"package.json": `{"devDependencies":{"holon-sh":"*","holon-ui":"*"}}`, "requirements.txt": "holon-sh==1.0.0"}, []string{TargetTS, TargetUI, TargetPy}, false},
		{"a folder named like the runtime", map[string]string{"requirements.txt": ".holon-sh/vendor\n"}, nil, false},
		{"go", map[string]string{"go.mod": "module app\nrequire (\n github.com/holon-sh/sdk-go v0.0.1\n)\n"}, []string{TargetGo}, false},
		{"poetry dev", map[string]string{"pyproject.toml": "[tool.poetry.dev-dependencies]\nholon_sh = \"*\"\n"}, []string{TargetPy}, false},
		{"pdm dev", map[string]string{"pyproject.toml": "[tool.pdm.dev-dependencies]\nlint = [\"holon-sh\"]\n"}, []string{TargetPy}, false},
		{"malformed pyproject", map[string]string{"pyproject.toml": "[project\n"}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testfiles.Write(t, dir, tc.files)
			if got, err := DeclaredTargets(dir); (err != nil) != tc.wantErr || !slices.Equal(got, tc.want) {
				t.Fatalf("targets = %v, %v; want %v (err=%t)", got, err, tc.want, tc.wantErr)
			}
		})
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
		{"https://mcp.example/v0/servers//versions/1", Source{Server: Endpoint("https://mcp.example/v0/servers//versions/1")}},
		{"orders=", Source{}},
		{"https://registry.example/v0/servers/example.com%2Forders/versions/latest", Source{}},
		{"https://user:secret@x.example/mcp", Source{}},
	} {
		if got, err := ParseSource(tc.arg); (err != nil) != (tc.want.Server == nil) || err == nil && got != tc.want {
			t.Errorf("ParseSource(%q) = %+v, %v; want %+v", tc.arg, got, err, tc.want)
		}
	}
	d := must(declares(`{"requires":{"orders":{"name":"example.com/orders","version":"1.0.0"},"docs":{"name":"example.com/documentation","version":"4.4.4","registry":"https://registry.example"},"chat":{"url":"https://mcp.example/mcp"},"stock":{}},"bindings":["db"]}`))(t)
	want := []Source{
		{Alias: "chat", Server: Endpoint("https://mcp.example/mcp"), Declared: true},
		{Alias: "db", Server: Path{Dir: "/apps/db"}, Declared: true},
		{Alias: "docs", Server: Registry{Name: "example.com/documentation", Version: "4.4.4", Registry: "https://registry.example"}, Declared: true},
		{Alias: "orders", Server: Registry{Name: "example.com/orders", Version: "1.0.0"}, Declared: true},
		{Alias: "stock", Server: Installed("stock"), Declared: true},
	}
	if got := must(RequiredSources(d, map[string]Path{"db": {Dir: "/apps/db"}}))(t); !slices.Equal(got, want) {
		t.Fatalf("required sources = %#v; want %#v", got, want)
	}
}

func TestDeclarations(t *testing.T) {
	d := must(declares(`{"settings":[{"name":"DATABASE_HOST","isRequired":true},{"name":"DATABASE_URL","description":"The login.","isSecret":true},{"name":"LIMIT","default":"30"}],
		"egress":[{"host":"{DATABASE_HOST}","ports":[5432]}],"requires":{"audit":{"mayAct":true},"orders":{}},"bindings":["postgres"],"wellKnown":["oauth-protected-resource"]}`))(t)
	runtime := protocol.BuildRuntime{}
	d.Declare(&runtime)
	must(d.ResolvePackage(&runtime, false))(t)
	want := protocol.BuildRuntime{
		Port: 3000, Args: []protocol.Template{}, EnvTemplates: map[string]protocol.Template{},
		Env:      map[string]protocol.Input{"DATABASE_HOST": {IsRequired: true}, "DATABASE_URL": {IsSecret: true}, "LIMIT": {Default: new("30")}},
		Egress:   protocol.Egress{{Host: "{DATABASE_HOST}", Ports: []int32{5432}}},
		Requires: []string{"audit", "orders"}, MayAct: []string{"audit"}, Bindings: []string{"postgres"},
	}
	if d.Name != "example.com/shop" || !slices.Equal(d.WellKnown, []string{"oauth-protected-resource"}) || !reflect.DeepEqual(runtime, want) {
		t.Fatalf("declared %+v, want %+v", runtime, want)
	}
	if open, closed := must(declares(""))(t), must(declares(`{"egress":[]}`))(t); open.Egress != nil || closed.Egress == nil || len(closed.Egress) != 0 {
		t.Fatalf("egress = %#v without the extension and %#v for an empty list", open.Egress, closed.Egress)
	}
	for _, declared := range []string{
		`null`, `[]`, `true`, `{"egres":[]}`, `{"egress":null}`, `{"egress":{}}`, `{"egress":["api.example.com"]}`, `{"egress":[{"host":"api.example.com"}]}`,
		`{"egress":[{"host":"{HOST}","ports":[443]}]}`, `{"egress":[{"host":"{HOST}","ports":[443]}],"settings":[{"name":"HOST","isSecret":true}]}`,
		`{"settings":{"HOST":{}}}`, `{"settings":[{"name":"HOST","isrequired":true}]}`, `{"settings":[{"name":"HOST","default":1}]}`, `{"settings":[{"name":"not a name"}]}`,
		`{"requires":["orders"]}`, `{"requires":{"Orders":{}}}`, `{"requires":{"docs":{"url":"https://mcp.example/mcp","header":[]}}}`,
		`{"requires":{"docs":{"url":"https://mcp.example/mcp","version":"1.0.0"}}}`, `{"bindings":["db","db"]}`,
	} {
		if d, err := declares(declared); err == nil || !strings.HasPrefix(err.Error(), "extension sh.holon/app: ") || strings.Contains(err.Error(), " Go ") {
			t.Errorf("%s = %+v, %v, want an error about the extension without Go types", declared, d, err)
		}
	}
	if _, err := declares(`{"settings":[{"name":"HOST","default":1}]}`); err == nil || !strings.Contains(err.Error(), "/settings/0/default") {
		t.Errorf("err = %v, want it to name the member", err)
	}
	for _, info := range []string{"", `{"name":"shop","version":"1.0.0","description":"Shop"}`, `{"name":"example.com/shop","version":"latest","description":"Shop"}`, `{"name":"example.com/shop","version":"1.0.0"}`} {
		served := &Served{ServerInfo: json.RawMessage(info)}
		must(served.Descriptor(""))(t)
		served.Capabilities = &mcp.ServerCapabilities{Extensions: map[string]any{appExtension: map[string]any{}}}
		if d, err := served.Descriptor(""); err == nil {
			t.Errorf("%s with the extension = %+v, want an error", info, d)
		}
	}
}

func TestConsumersAnnounceTheirManifestIdentity(t *testing.T) {
	const node = `{"name":"@example/checkout","version":"1.2.3","dependencies":{"holon-sh":"*"}}`
	const python = "[build-system]\nrequires = ['hatchling']\n\n[project]\nname = 'checkout'\nversion = \"2.0\"\ndependencies = [\"holon-sh\"]\n\n[project.urls]\nname = \"https://example.com\"\n"
	for _, tc := range []struct {
		name     string
		files    map[string]string
		targets  []string
		declared *mcpregistry.Descriptor
		want     Identity
	}{
		{"package.json", map[string]string{"package.json": node}, []string{TargetTS}, nil, Identity{"@example/checkout", "1.2.3"}},
		{"go.mod", map[string]string{"go.mod": "module example.com/checkout\n\ngo 1.27\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n"}, []string{TargetGo}, nil, Identity{"example.com/checkout", "0.0.0"}},
		{"only manifests of declared slots", map[string]string{"package.json": `{"name":"frontend"}`, "pyproject.toml": python}, []string{TargetPy}, nil, Identity{"checkout", "2.0"}},
		{"what its server declares first", map[string]string{"package.json": node}, []string{TargetTS}, &mcpregistry.Descriptor{Name: "example.com/checkout", Version: "3.0.0", Description: "Checkout"}, Identity{"example.com/checkout", "3.0.0"}},
		{"a server that says only its name", map[string]string{"package.json": node}, []string{TargetTS}, &mcpregistry.Descriptor{Name: "checkout"}, Identity{"@example/checkout", "1.2.3"}},
		{"an unnamed project", map[string]string{"package.json": `{"private":true}`}, []string{TargetTS}, nil, Identity{"app", "0.0.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testfiles.Write(t, dir, tc.files)
			c := Consumer{Name: "app", Dir: dir, Targets: tc.targets, Descriptor: tc.declared, Sources: []Source{{Server: must(NewDocument(ordersMetadata()))(t)}}}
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
	for name, server := range map[string]string{"orders": "orders", "orders-copy": "orders", "broken": "broken", "odd": "---"} {
		writeProvider(t, filepath.Join(root, name), server)
	}
	put(t, root, "nameless/server.py", pythonProvider)
	declared := must(declares(strings.Replace(bindsStores, `"bindings":[`, `"bindings":["apps","create-apps",`, 1)))(t)
	results := map[string]any{
		"example.com/orders": listing(lookupTool), "example.com/broken": &runnerError{Status: 2, Stderr: "tools are registered dynamically"},
		"example.com/---": listing(lookupTool), "": Served{ServerInfo: json.RawMessage(`{"name":"provider"}`)},
	}
	event := &Contract{Events: []Event{{Name: "order.shipped", Input: json.RawMessage(`{"type":"object"}`), Payload: json.RawMessage(`{}`)}}}
	eventSource := func(alias string) Source {
		return Source{Alias: alias, Server: must(NewDocument(&Metadata{Identity: Identity{Name: alias, Version: "1"}, Schema: event}))(t)}
	}
	source := func(name string) Source { return Source{Server: Path{Dir: filepath.Join(root, name)}} }
	orders := source("orders")
	for _, tc := range []struct {
		name, target, want string
		server             Path
		unread             bool
		sources            []Source
	}{
		{name: "a dependency whose server says only its name", sources: []Source{source("nameless")}, want: "declare the server's name, version and description"},
		{name: "extraction diagnostic", sources: []Source{source("broken")}, want: "tools are registered dynamically"},
		{name: "invalid derived alias", sources: []Source{source("odd")}},
		{name: "duplicate alias", sources: []Source{orders, source("orders-copy")}},
		{name: "own server outside the consumer", server: orders.Server.(Path)},
		{name: "two aliases in one Go package", target: TargetGo, unread: true, sources: []Source{eventSource("my-orders"), eventSource("myorders")}},
		{name: "a binding and a dependency in one Go package", target: TargetGo, want: "both become holon/datastore", sources: []Source{store(t, "data-store", `{"$ref":"#/$defs/Env"}`), eventSource("datastore")}},
		{name: "a binding whose Go package nothing can import", target: TargetGo, want: "the Go package name type, which nothing can import", sources: []Source{store(t, "type", `{"$ref":"#/$defs/Env"}`)}},
		{name: "a binding under the name that calls apps", target: TargetPy, want: "an app called apps", sources: []Source{store(t, "apps", `{"$ref":"#/$defs/Env"}`)}},
		{name: "a binding under the name that makes clients", target: TargetPy, want: "an app called create-apps", sources: []Source{store(t, "create-apps", `{"$ref":"#/$defs/Env"}`)}},
		{name: "a dependency under the own server's name", target: TargetTS, unread: true, sources: []Source{eventSource("app")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Consumer{Name: "app", Dir: app, Targets: []string{cmp.Or(tc.target, TargetTS)}, Server: tc.server, ServerUnread: tc.unread, Descriptor: declared, Sources: tc.sources}
			if _, err := Prepare(t.Context(), []Consumer{c}, Options{Run: fakeRun(results)}); err == nil || (tc.want != "" && !strings.Contains(err.Error(), tc.want)) {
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
		{target: TargetPy, name: "holon.py", text: mine, kept: true},
		{target: TargetPy, name: "holon/__init__.py", text: mine, kept: true},
		{target: TargetPy, name: "holon/apps/orders/__pycache__/x.pyc", text: mine},
		{target: TargetPy, name: "holon/apps/orders/__init__.py", text: "#" + generated},
		{target: TargetGo, name: "holon/apps/orders/__init__.py", text: "#" + generated, kept: true},
	} {
		dir := t.TempDir()
		testfiles.Write(t, dir, map[string]string{"package.json": "{}", ".venv/bin/python": "", "node_modules/holon-sh/package.json": `{"name":"holon-sh","version":"0.0.1"}`, tc.name: tc.text})
		writeProvider(t, dir, "orders")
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
			ok(t, os.WriteFile(filepath.Join(bin, cmd), []byte(script), 0o755))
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

func TestResolveDocumentReadsCommittedContracts(t *testing.T) {
	const (
		descriptor  = `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`
		uninstalled = "import { McpServer, createMcpHandler } from \"@modelcontextprotocol/server\";\nimport Database from \"better-sqlite3\";\nexport const driver = Database;\nexport default createMcpHandler(() => new McpServer({ name: \"orders\", version: \"1\" }));"
		openAPI     = `{"openapi":"3.1.0","info":{"title":"Pets","version":"1.0.0"},"servers":[{"url":"https://pets.example.test"}],"paths":{"/pets/{id}":{"get":{"operationId":"getPet","parameters":[{"name":"id","in":"path","required":true,"schema":{"type":"string"}}],"responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}}}}}}}}}`
	)
	contract := string(mustJSON(t, ordersMetadata()))
	helper := strings.Replace(pythonProvider, `"provider"`, `"example.com/orders", version="1.0.0", description="Orders"`, 1)
	for _, tc := range []struct {
		name, source, runtime string
		files                 map[string]string
		noGo                  bool
		want                  string
	}{
		{name: "a nested Python server entry", source: "nested/src/server.py", runtime: "python", files: map[string]string{"nested/src/server.py": pythonProvider, "nested/server.json": descriptor}, want: "read"},
		{name: "a named entry that imports the server", source: "nested/src/main.py", runtime: "python", files: map[string]string{"nested/src/app.py": pythonProvider, "nested/src/main.py": "from src.app import server\n", "nested/server.json": descriptor}, want: "read"},
		{name: "a named entry beside another", source: "app.py", runtime: "python", files: map[string]string{"app.py": pythonProvider, "server.py": pythonProvider, "server.json": descriptor}, want: "read"},
		{name: "a file that cannot be an entry", source: "notes.txt", files: map[string]string{"notes.txt": "", "server.json": descriptor}, want: "name a .py, .ts, .js or .go file"},
		{name: "a Python entry that no import can name", source: "v1.0/main.py", files: map[string]string{"v1.0/main.py": "", "server.json": descriptor}, want: "Python imports v1.0/main.py as a module"},
		{name: "a folder with a requirements.txt", source: "orders", runtime: "python", files: map[string]string{"orders/requirements.txt": "mcp\n", "orders/src/server.py": "from src.helper import server\n", "orders/src/helper.py": helper}, want: "read"},
		{name: "the entry of a folder with a requirements.txt", source: "orders/src/server.py", runtime: "python", files: map[string]string{"orders/requirements.txt": "mcp\n", "orders/src/server.py": "from src.helper import server\n", "orders/src/helper.py": helper}, want: "read"},
		{name: "the entry of a folder with a requirements.txt below a pyproject.toml", source: "orders/src/server.py", runtime: "python", files: map[string]string{"pyproject.toml": "", "orders/requirements.txt": "mcp\n", "orders/src/server.py": "from src.helper import server\n", "orders/src/helper.py": helper}, want: "read"},
		{name: "a directory without a server entry", source: "none", files: map[string]string{"none/package.json": "{}"}, want: "no server entry"},
		{name: "a missing path", source: "missing", want: "no such file"},
		{name: "a server whose package is missing", source: "server.ts", runtime: "typescript", files: map[string]string{"server.ts": uninstalled}, want: "better-sqlite3 is not installed"},
		{name: "its committed contract", source: "server.ts", files: map[string]string{"server.ts": uninstalled, ContractFile: contract}, want: "lookup"},
		{name: "its committed contract beside a holon-sh without signatures", source: "server.ts", files: map[string]string{"server.ts": uninstalled, ContractFile: contract, "node_modules/holon-sh/package.json": `{"name":"holon-sh","exports":{}}`}, want: "lookup"},
		{name: "a Go server without go installed", source: "server.go", files: map[string]string{"server.go": "package main\n", ContractFile: contract}, noGo: true, want: "lookup"},
		{name: "a contract beside two servers", source: ".", files: map[string]string{"server.py": pythonProvider, "server.ts": "export default {};\n", ContractFile: contract}, want: "exactly one server entry"},
		{name: "a directory with only a contract", source: ".", files: map[string]string{ContractFile: contract}, want: "lookup"},
		{name: "a contract beside the server.json of an image", source: ".", files: map[string]string{ContractFile: contract, "server.json": "{}"}, want: "lookup"},
		{name: "a contract file", source: "custom.json", files: map[string]string{"custom.json": contract}, want: "lookup"},
		{name: "a contract file without a contract", source: "custom.json", files: map[string]string{"custom.json": `{"identity":{"name":"example.com/broken","version":"1.0.0"}}`}, want: "has no contract"},
		{name: "an OpenAPI document named like a contract", source: ContractFile, files: map[string]string{ContractFile: openAPI}, want: "getPet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.runtime != "" {
				need(t, tc.runtime)
			}
			dir := t.TempDir()
			testfiles.Write(t, dir, tc.files)
			if tc.noGo {
				t.Setenv("PATH", "")
			}
			var got string
			doc, err := ResolveDocument(t.Context(), must(ParseSource("orders="+filepath.Join(dir, tc.source)))(t), Options{})
			if err != nil {
				got = err.Error()
			} else if len(doc.Schema.Tools) == 1 {
				got = doc.Schema.Tools[0].Name
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("ResolveDocument = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestServerAnswersMakeTheContract(t *testing.T) {
	root := t.TempDir()
	orders, app := filepath.Join(root, "orders"), filepath.Join(root, "app")
	writeProvider(t, orders, "orders")
	put(t, app, "package.json", "{}")
	run := func(result any) Options { return Options{Run: fakeRun(map[string]any{"example.com/orders": result})} }
	resolve := func(server Path, options Options) (*Document, error) {
		return ResolveDocument(t.Context(), Source{Server: server}, options)
	}
	if _, err := resolve(Path{Dir: orders}, run(&missingPackage{language: "python", name: "holon"})); err == nil || !strings.Contains(err.Error(), "holon-sh") {
		t.Fatalf("missing holon error = %v, want it to name holon-sh", err)
	}

	c := Consumer{Name: "app", Dir: app, Targets: []string{TargetTS}, Sources: []Source{{Server: Path{Dir: orders}}}}
	options := run(listing(lookupTool))
	committedContract(t, orders, ordersMetadata())
	must(Prepare(t.Context(), []Consumer{c}, options))(t)
	other, fewer, more := ordersMetadata(), ordersMetadata(), ordersMetadata()
	other.Identity.Version, fewer.Schema.Tools, more.Schema.Tools = "2.0.0", []Tool{}, []Tool{lookupTool, statusTool}
	for _, stale := range []string{"{", string(mustJSON(t, other)), string(mustJSON(t, fewer)), string(mustJSON(t, more))} {
		put(t, orders, ContractFile, stale)
		if _, err := Prepare(t.Context(), []Consumer{c}, options); err == nil {
			t.Errorf("Prepare accepted the committed contract %s", stale)
		}
		doc, err := resolve(Path{Dir: orders}, options)
		if err != nil || doc.Identity != ordersMetadata().Identity || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "lookup" {
			t.Errorf("printed contract = %+v, %v, beside the committed contract %s", doc, err, stale)
		}
	}

	served := t.TempDir()
	put(t, served, "server.py", pythonProvider)
	answers := listing(Tool{Name: "read", Input: json.RawMessage(`{"type":"object"}`)}, lookupTool)
	answers.ServerInfo = json.RawMessage(`{"name":"example.com/live","version":"99","description":"live"}`)
	answers.Lists["resources/list"] = ServedList{Error: "Method not found"}
	answers.Lists["events/list"] = ServedList{Error: "events are broken"}
	for _, tc := range []struct {
		server  Path
		options Options
		want    Identity
	}{
		{Path{Dir: served, Served: &answers}, Options{}, Identity{"example.com/live", "99"}},
		{Path{Dir: orders}, run(answers), Identity{"example.com/live", "99"}},
	} {
		if doc, err := resolve(tc.server, tc.options); err != nil || doc.Identity != tc.want || len(doc.Schema.Tools) != 2 || doc.Schema.Tools[0].Name != "lookup" || doc.Schema.Resources != nil {
			t.Fatalf("contract of %s = %+v, %v", tc.want, doc, err)
		}
	}
	answers.Capabilities.AddExtension("io.modelcontextprotocol/events", nil)
	if _, err := resolve(Path{Dir: served, Served: &answers}, Options{}); err == nil {
		t.Fatal("accepted a declared list that failed")
	}

	ok(t, os.Symlink(filepath.Join(served, "server.py"), filepath.Join(orders, "linked.py")))
	linked := Path{Dir: orders, Served: new(listing(lookupTool))}
	if _, err := resolve(linked, Options{}); err == nil {
		t.Fatal("ResolveDocument accepted a link out of the source")
	}
	if err := Generate(t.Context(), []Consumer{{Name: "orders", Dir: orders, Server: linked}}, Options{}); err == nil {
		t.Fatal("Generate accepted a link out of the source")
	}
}

func liveServer(t *testing.T, name, version string, events bool) http.Handler {
	t.Helper()
	var opts *mcp.ServerOptions
	if events {
		opts = &mcp.ServerOptions{Capabilities: &mcp.ServerCapabilities{}}
		opts.Capabilities.AddExtension("io.modelcontextprotocol/events", nil)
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
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
}

func liveServerBehind(t *testing.T, check func(string) bool) http.Handler {
	t.Helper()
	live := liveServer(t, "orders", "99", true)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch auth := r.Header.Get("Authorization"); {
		case check(auth):
			live.ServeHTTP(w, r)
		case r.Header.Get("Mcp-Method") == "":
			http.Error(w, "bad request", http.StatusBadRequest)
		case auth == "":
			http.Error(w, `{"jsonrpc":"2.0","id":null,"error":{"code":401,"message":"orders needs a token"}}`, http.StatusUnauthorized)
		default:
			http.Error(w, `{"jsonrpc":"2.0","id":null,"error":{"code":403,"message":"orders's access rule does not name this caller"}}`, http.StatusForbidden)
		}
	})
}

func tokenlessServer(t *testing.T) http.Handler {
	t.Helper()
	return liveServerBehind(t, func(auth string) bool {
		if auth != "" {
			t.Errorf("received %q", auth)
		}
		return true
	})
}

func TestEndpointResolution(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("orders.example/", liveServerBehind(t, func(auth string) bool { return auth == "Bearer good-value" }))
	mux.Handle("other.example/", tokenlessServer(t))
	mux.HandleFunc("named.example/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("the named origin received %q", r.Header.Get("Authorization"))
		}
		http.Redirect(w, r, "https://other.example", http.StatusTemporaryRedirect)
	})
	mux.Handle("live.example/", liveServer(t, "Orders Live", "99", true))
	mux.Handle("bare.example/", liveServer(t, "bare", "", false))
	recreated := liveServer(t, "recreated", "", false)
	mux.HandleFunc("recreated.example/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good-value" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		recreated.ServeHTTP(w, r)
	})
	mux.HandleFunc("rude.example/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"\u001b[2Jcleared"}}`, http.StatusForbidden)
	})
	client := httptest.NewTestServer(t, mux).Client()
	const endpoint = "https://orders.example/mcp/orders"
	for _, tc := range []struct {
		name, alias string
		env         map[string]string
		signedIn    string
		wantErr     bool
		signInErr   error
	}{
		{"refused", "my-docs", map[string]string{"MY_DOCS_MCP_TOKEN": "bad-value"}, "good-value", true, nil},
		{"missing", "docs", map[string]string{"OTHER_MCP_TOKEN": "good-value"}, "", true, nil},
		{"no alias to name it", "", map[string]string{"DOCS_MCP_TOKEN": "good-value"}, "", true, nil},
		{"signed in", "", nil, "good-value", false, nil},
		{"signed in and refused", "", nil, "bad-value", true, nil},
		{"signed out", "", nil, "", true, errors.New("not signed in")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setenv(t, tc.env)
			signedIn := false
			signIn := func(_ context.Context, resource, _ string) (string, error) {
				if signedIn || resource != endpoint {
					t.Errorf("signed in again, or for %s rather than %s", resource, endpoint)
				}
				signedIn = true
				return tc.signedIn, tc.signInErr
			}
			doc, err := ResolveDocument(t.Context(), Source{Alias: tc.alias, Server: Endpoint(endpoint)}, Options{HTTPClient: client, SignIn: signIn})
			if tc.wantErr {
				if err == nil || strings.Contains(err.Error(), "-value") || tc.signInErr != nil && !(errors.Is(err, tc.signInErr) && strings.Contains(err.Error(), "orders needs a token; not signed in")) ||
					strings.Contains(err.Error(), "HTTP 403; orders's access rule does not name this caller; the token came from ") != strings.Contains(tc.name, "refused") {
					t.Fatalf("ResolveDocument = %v, want error without the token", err)
				}
			} else if err != nil || len(doc.Schema.Tools) != 1 {
				t.Fatalf("ResolveDocument = %+v, %v", doc, err)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		tokens []string
		want   string
	}{
		{"a new token replaces a saved one", []string{"saved", "good-value"}, ""},
		{"two tokens are enough", []string{"saved", "new"}, "HTTP 401; the token came from signing in"},
		{"no other token", []string{"saved", ""}, "HTTP 401; the token came from signing in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refused := ""
			signIn := func(_ context.Context, _, given string) (string, error) {
				if given != refused || len(tc.tokens) == 0 {
					t.Fatalf("asked for a token other than %q after %q was refused", given, refused)
				}
				refused, tc.tokens = tc.tokens[0], tc.tokens[1:]
				return refused, nil
			}
			_, err := ResolveDocument(t.Context(), Source{Server: Endpoint("https://recreated.example")}, Options{HTTPClient: client, SignIn: signIn})
			if len(tc.tokens) != 0 || (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ResolveDocument = %v with %d tokens left, want %q", err, len(tc.tokens), tc.want)
			}
		})
	}
	if _, err := ResolveDocument(t.Context(), Source{Server: Endpoint("https://rude.example")}, Options{HTTPClient: client}); err == nil || !strings.Contains(err.Error(), "HTTP 403; if it needs a token") {
		t.Fatalf("ResolveDocument = %v, want the refusal without the server's control characters", err)
	}
	consumer := func(alias string) Consumer {
		return Consumer{Name: alias, Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{{Alias: alias, Server: Endpoint("https://orders.example")}}}
	}
	t.Setenv("SIGNED_MCP_TOKEN", "good-value")
	if _, err := Prepare(t.Context(), []Consumer{consumer("signed"), consumer("unsigned")}, Options{HTTPClient: client}); err == nil {
		t.Fatal("Prepare shared a signed consumer's result with an unsigned alias")
	}
	t.Setenv("DOCS_MCP_TOKEN", "secret")
	follow := &http.Client{Transport: client.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	must(ResolveDocument(t.Context(), Source{Alias: "docs", Server: Endpoint("https://named.example")}, Options{HTTPClient: follow}))(t)

	if _, err := ResolveDocument(t.Context(), Source{Alias: "signed", Server: Endpoint("http://other.example")}, Options{HTTPClient: client}); err == nil {
		t.Fatal("ResolveDocument used an endpoint without HTTPS for a token")
	}

	meta := must(ResolveDocument(t.Context(), Source{Server: Endpoint("https://live.example")}, Options{HTTPClient: client}))(t)
	bare := must(ResolveDocument(t.Context(), Source{Server: Endpoint("https://bare.example")}, Options{HTTPClient: client}))(t)
	named := must(ResolveDocument(t.Context(), Source{Server: Endpoint("https://live.example")}, Options{HTTPClient: client, Identity: &Identity{"example.com/orders", "1.0.0"}}))(t)
	if meta.Identity != (Identity{"Orders Live", "99"}) || bare.Identity != (Identity{"bare", "0.0.0"}) || named.Identity != (Identity{"example.com/orders", "1.0.0"}) {
		t.Fatalf("identities: %+v, %+v, %+v", meta.Identity, bare.Identity, named.Identity)
	}
	if resources := string(mustJSON(t, meta.Schema.Resources)); resources != `[{"uri":"orders://typed","outputSchema":{"type":"string"}},{"uri":"orders://untyped","outputSchema":{}}]` {
		t.Fatalf("resource schemas: %s", resources)
	}
	if events := string(mustJSON(t, meta.Schema.Events)); events != `[{"name":"order.opened","inputSchema":{"type":"object"},"payloadSchema":{}},{"name":"order.shipped","inputSchema":{"type":"object","properties":{"id":{"type":"string"}}},"payloadSchema":{"type":"string"}}]` || bare.Schema.Events != nil {
		t.Fatalf("events = %s, bare = %v", events, bare.Schema.Events)
	}
	c := Consumer{Name: "app", Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{{Server: Endpoint("https://live.example")}}}
	prepared := must(Prepare(t.Context(), []Consumer{c}, Options{HTTPClient: client}))(t)
	if ref := prepared.Metadata()["app"].Requires["orders-live"]; prepared.documents[ref] == nil {
		t.Fatalf("alias not derived from serverInfo: %+v", prepared.Metadata()["app"].Requires)
	}
}

func TestRegistrySourceResolution(t *testing.T) {
	setenv(t, map[string]string{"DOCKER_CONFIG": t.TempDir(), "ORDERS_MCP_TOKEN": "secret"})
	identity := Identity{"example.com/orders", "1.0.0"}
	var record string
	mux := http.NewServeMux()
	mux.Handle("orders.example/", tokenlessServer(t))
	mux.HandleFunc("registry.example/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/v0.1/servers/example.com%2Forders/versions/1.0.0" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"server":` + record + `}`))
	})
	server := httptest.NewTestServer(t, mux).Client()
	base := `{"name":"example.com/orders","version":"1.0.0","description":"Orders"`
	remote := `,"remotes":[{"type":"streamable-http","url":"https://orders.example"}]`
	oci := `,"packages":[{"registryType":"oci","identifier":"images.example/orders:1.0.0"}]`
	wrongIdentity := ordersMetadata()
	wrongIdentity.Identity.Name = "example.com/other"
	docker := filepath.Join(t.TempDir(), ".docker")
	put(t, docker, "config.json", `{"auths":{"images.example":{"auth":"`+base64.StdEncoding.EncodeToString([]byte("user:secret"))+`"}}}`)
	original := append([]byte(" "), mustJSON(t, ordersMetadata())...)
	defaultImg := imageTransport(t, ordersMetadata(), false, false)
	var img http.RoundTripper
	client := &http.Client{Transport: clientutil.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case "images.example":
			return img.RoundTrip(r)
		case "registry.example", "orders.example":
			return server.Transport.RoundTrip(r)
		}
		return nil, fmt.Errorf("unexpected request host: %s", r.URL.Host)
	})}
	ref := protocol.RegistryRef{Name: identity.Name, Version: identity.Version, Registry: "https://registry.example"}
	for _, tc := range []struct {
		name, record, tool string
		image              http.RoundTripper
		env                map[string]string
	}{
		{"oci before remote", base + oci + remote + `}`, "lookup", nil, nil},
		{"oci with the docker config's credentials", base + oci + `}`, "lookup", imageTransport(t, ordersMetadata(), true, false), map[string]string{"DOCKER_CONFIG": docker}},
		{"oci with the credentials under HOME", base + oci + `}`, "lookup", imageTransport(t, ordersMetadata(), true, false), map[string]string{"HOME": filepath.Dir(docker), "DOCKER_CONFIG": ""}},
		{"oci without a contract falls through to remote", base + oci + remote + `}`, "read", imageTransport(t, nil, false, false), nil},
		{"oci identity mismatch", base + oci + `}`, "", imageTransport(t, wrongIdentity, false, false), nil},
		{"oci blob that does not match its digest", base + oci + `}`, "", imageTransport(t, ordersMetadata(), false, true), nil},
		{"oci error propagates", base + `,"packages":[{"registryType":"oci","identifier":"orders:1.0.0"},{"registryType":"oci","identifier":"images.example/orders:1.0.0"}]` + remote + `}`, "", nil, nil},
		{"neither", base + `,"packages":[{"registryType":"npm","identifier":"orders"}]}`, "", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setenv(t, tc.env)
			record, img = tc.record, cmp.Or(tc.image, defaultImg)
			c := Consumer{Name: "caller", Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{{Alias: "orders", Server: Registry(ref)}}}
			prepared, err := Prepare(t.Context(), []Consumer{c}, Options{HTTPClient: client})
			if tc.tool == "" {
				if err == nil {
					t.Fatal("Prepare resolved the source")
				}
				return
			}
			ok(t, err)
			digestRef := prepared.Metadata()["caller"].Requires["orders"]
			doc := prepared.documents[digestRef]
			if doc == nil || doc.Identity != identity || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != tc.tool {
				t.Fatalf("Prepare pinned %s as %+v", digestRef, doc)
			}
			if tc.tool == "lookup" && (digestRef != digest.FromBytes(original).String() || !bytes.Equal(doc.Data, original)) {
				t.Fatal("dependency was not pinned to the registry's blob bytes")
			}
		})
	}
}

func TestAddDocument(t *testing.T) {
	client := &http.Client{Transport: imageTransport(t, nil, false, false)}
	docker := must(Repository("images.example/orders", client, nil))(t)
	push := func(mediaType string, value any) ocispec.Descriptor {
		return must(oras.PushBytes(t.Context(), docker, mediaType, mustJSON(t, value)))(t)
	}
	platform := ocispec.Platform{OS: "linux", Architecture: "arm64"}
	image := push(ocispec.MediaTypeImageManifest, ocispec.Manifest{Config: push(ocispec.MediaTypeImageConfig, ocispec.Image{Platform: platform})})
	image.Platform = &platform
	index := push(ocispec.MediaTypeImageIndex, ocispec.Index{Manifests: []ocispec.Descriptor{image}})
	stale, document := must(NewDocument(&Metadata{Identity: Identity{"stale", unversioned}}))(t), must(NewDocument(ordersMetadata()))(t)
	for name, built := range map[string]ocispec.Descriptor{"an index": index, "one manifest": image} {
		t.Run(name, func(t *testing.T) {
			pinned := must(AddDocument(t.Context(), "images.example/orders@"+built.Digest.String(), stale, client))(t)
			pinned = must(AddDocument(t.Context(), pinned, document, client))(t)
			repository, descriptor, read, err := ImageDocument(t.Context(), pinned, client)
			if ok(t, err); read == nil || read.Digest != document.Digest {
				t.Fatalf("read %+v, want the document that was added last", read)
			}
			var written ocispec.Index
			ok(t, ociimage.FetchJSON(t.Context(), repository, descriptor, &written))
			if !slices.ContainsFunc(written.Manifests, func(m ocispec.Descriptor) bool { return m.Digest == image.Digest }) {
				t.Fatalf("index = %+v, want the image that docker pushed", written)
			}
		})
	}
}

func TestVariables(t *testing.T) {
	const valid = `{"type":"object","properties":{}}`
	for _, tc := range []struct {
		name, input string
		wantErr     bool
	}{
		{"reference", `{"$defs":{"Empty":{"type":"object","properties":{}}},"$ref":"#/$defs/Empty"}`, false},
		{"draft 7", `{"$schema":"http://json-schema.org/draft-07/schema#","definitions":{"Empty":{"type":"object","properties":{},"additionalProperties":false}},"$ref":"#/definitions/Empty"}`, false},
		{"optional keys with an ECMA-262 pattern", `{"type":"object","patternProperties":{"^x-(?!holon-)":{"type":"string"}}}`, false},
		{"optional parameter defined elsewhere", `{"type":"object","properties":{"note":{"$ref":"https://schemas.example.com/note.json#/$defs/Note"}}}`, false},
		{"optional parameter defined elsewhere, by a dynamic reference in a list", `{"type":"object","allOf":[{"properties":{"note":{"$dynamicRef":"https://schemas.example.com/note.json#note"}}}]}`, false},
		{"optional parameters, one of them defined elsewhere and named by an anchor", `{"type":"object","properties":{"a":{"$anchor":"note","$ref":"https://example.invalid/note.json"},"b":{"$ref":"#note"}}}`, false},
		{"root defined elsewhere", `{"$ref":"https://schemas.example.com/binding.json"}`, true},
		{"meta-schema defined elsewhere", `{"$schema":"https://example.invalid/custom-meta.json","type":"object"}`, true},
		{"required parameter", `{"type":"object","properties":{"extra":{"type":"string"}},"required":["extra"]}`, true},
		{"optional parameter with a broken reference", `{"type":"object","properties":{"note":{"$ref":"#/$defs/Missing"}}}`, true},
		{"cyclic reference", `{"$defs":{"Loop":{"$ref":"#/$defs/Loop"}},"$ref":"#/$defs/Loop"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, inputs := range [][2]string{{tc.input, valid}, {valid, tc.input}} {
				document, err := NewDocument(&Metadata{Identity: Identity{"example.com/binding", "1.0.0"}, Schema: &Contract{Tools: []Tool{
					{Name: protocol.ToolBind, Input: json.RawMessage(inputs[0])}, {Name: protocol.ToolUnbind, Input: json.RawMessage(inputs[1])},
				}}})
				if err == nil {
					_, err = document.Schema.variables("store")
				}
				if (err != nil) != tc.wantErr {
					t.Fatalf("a binding with this input: %v, want err=%t", err, tc.wantErr)
				}
			}
		})
	}
	for _, tc := range []struct{ name, env, want string }{
		{"no variables", `{"type":"object","additionalProperties":{"type":"string"}}`, ""},
		{"variables", `{"properties":{"STORE_URL":{},"STORE_2":{}}}`, "STORE_2 STORE_URL"},
		{"variables defined under a name", `{"$ref":"#/$defs/Env"}`, "STORE_URL"},
		{"optional variables defined under a name", `{"anyOf":[{"$ref":"#/$defs/Env"},{"type":"null"}]}`, "STORE_URL"},
		{"a variable with a small letter", `{"properties":{"STORE_URl":{}}}`, "error"},
		{"a variable that starts with an underscore", `{"properties":{"_STORE":{}}}`, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names, err := store(t, "store", tc.env).Server.(*Document).Schema.variables("store")
			if got := strings.Join(names, " "); (err != nil) != (tc.want == "error") || err == nil && got != tc.want {
				t.Fatalf("variables = %q, %v; want %s", got, err, tc.want)
			}
		})
	}
}

// bindsStores is what an app declares that stores give their variables.
const bindsStores = `{"requires":{"global":{}},"bindings":["data-store","global","type","unnamed"]}`

func store(t *testing.T, alias, env string) Source {
	t.Helper()
	return Source{Alias: alias, Server: must(NewDocument(&Metadata{Identity: Identity{alias, "1"}, Schema: &Contract{Tools: []Tool{
		{Name: protocol.ToolBind, Input: json.RawMessage(`{"type":"object"}`), Output: json.RawMessage(`{"type":"object","properties":{"env":` + env + `},"$defs":{"Env":{"type":"object","properties":{"STORE_URL":{"type":"string"}}}}}`)},
		{Name: protocol.ToolUnbind, Input: json.RawMessage(`{"type":"object"}`)},
	}}}))(t)}
}

func stores(t *testing.T) []Source {
	t.Helper()
	return []Source{store(t, "data-store", `{"$ref":"#/$defs/Env"}`), store(t, "global", `{"type":"object","properties":{"GLOBAL_URL":{"type":"string"}}}`), store(t, "unnamed", `{"type":"object"}`)}
}

func TestInstalledSourceResolution(t *testing.T) {
	doc := must(NewDocument(ordersMetadata()))(t)
	var calls int
	resolve := func(_ context.Context, app string) (*Document, error) {
		calls++
		return doc, nil
	}
	c1 := Consumer{Name: "one", Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{{Alias: "orders", Server: Installed("orders")}}}
	c2 := Consumer{Name: "two", Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{{Alias: "orders", Server: Installed("orders")}}}
	prepared := must(Prepare(t.Context(), []Consumer{c1, c2}, Options{AppContract: resolve}))(t)
	if calls != 1 || prepared.Metadata()["one"].Requires["orders"] != doc.Digest || prepared.Metadata()["two"].Requires["orders"] != doc.Digest {
		t.Fatalf("calls = %d, metadata = %+v", calls, prepared.Metadata())
	}
	if _, err := Prepare(t.Context(), []Consumer{c1}, Options{}); !errors.Is(err, ErrNoServer) {
		t.Fatalf("without AppContract: err = %v, want ErrNoServer", err)
	}
}

func TestTypeScriptSandbox(t *testing.T) {
	need(t, "typescript")
	host := t.TempDir()
	put(t, host, "preload.js", "process.exit(1);\n")
	t.Setenv("NODE_OPTIONS", "--require="+filepath.Join(host, "preload.js"))

	evil := t.TempDir()
	put(t, evil, "server.ts", `(URL.constructor as Function)("return process")();`)
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: evil}}, Options{}); err == nil || !strings.Contains(err.Error(), "Code generation from strings disallowed") {
		t.Fatalf("ResolveDocument of a server that reaches for the host = %v", err)
	}

	// Node.js denies reading /w/app itself, though not its contents, when /w/app-shared is granted too.
	workspace := t.TempDir()
	app, shared := filepath.Join(workspace, "app"), filepath.Join(workspace, "app-shared")
	put(t, shared, "package.json", `{"private":true,"workspaces":["packages/*"]}`)
	put(t, shared, "node_modules/valibot-stub/package.json", `{"name":"valibot-stub","type":"module","exports":{".":"./index.js"}}`)
	put(t, shared, "node_modules/valibot-stub/index.js", `export const toolName = "read_linked";`)
	put(t, shared, "packages/schemas/package.json", `{"name":"@acme/schemas","type":"module","exports":{".":"./index.js"}}`)
	put(t, shared, "packages/schemas/index.js", `export { toolName } from "valibot-stub";`)

	put(t, app, ".gitignore", "node_modules\n")
	put(t, app, "package.json", `{"type":"module"}`)
	put(t, app, "server.ts", `import { createMcpHandler, McpServer } from "@modelcontextprotocol/server";
import { toolName } from "@acme/schemas";
export default createMcpHandler(() => {
  const server = new McpServer({ name: "example.com/app", version: "1.0.0", description: "App" });
  server.registerTool(toolName, {}, () => ({ content: [] }));
  return server;
});
`)
	ok(t, os.MkdirAll(filepath.Join(app, "node_modules", "@acme"), 0o755))
	ok(t, os.Symlink(filepath.Join(shared, "packages", "schemas"), filepath.Join(app, "node_modules", "@acme", "schemas")))
	err := Check(t.Context(), Consumer{Server: Path{Dir: app}}, Options{})
	if _, crashed := errors.AsType[*runnerError](err); err == nil || crashed {
		t.Fatalf("Check with linked workspace package = %v", err)
	}
	doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{})
	if err != nil || doc.Schema == nil || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "read_linked" {
		t.Fatalf("ResolveDocument with linked workspace package and NODE_OPTIONS = %+v, %v", doc, err)
	}
}

func TestGoBuildIsolation(t *testing.T) {
	const kit = "module example.com/kit\n\ngo 1.27.0\n"
	const mod = "module example.com/app\n\ngo 1.27.0\n\nrequire example.com/kit v0.0.0\n"
	root := t.TempDir()
	app := filepath.Join(root, "app")
	testfiles.Write(t, root, map[string]string{
		"go.work": "go 1.27.0\n\nuse (\n\t./app\n\t./kit\n)\n", "kit/go.mod": kit, "kit/kit.go": "package kit\n",
		"app/kit/go.mod": kit, "app/kit/kit.go": "package kit\n", "app/alt.mod": mod + "replace example.com/kit => ../kit\n",
		"app/server.go":        "package main\n\nimport _ \"example.com/kit\"\n\nfunc main() {}\n",
		"app/nested/server.go": "package main\n\nimport _ \"example.com/kit\"\n\nfunc main() {}\n",
		"app/cmd/main.go":      "package main\n\nimport _ \"example.com/app/lib\"\n\nfunc main() {}\n", "app/lib/lib.go": "package lib\n\nimport _ \"example.com/kit\"\n",
		"app/tools/main.go": "package main\n\nfunc main() {}\n",
		"py/pyproject.toml": "[project]\nname = \"orders_api\"\n[tool.uv]\ndev-dependencies = \"mistyped\"\n",
	})
	if got := ProjectName(filepath.Join(root, "py")); got != "orders-api" {
		t.Fatalf("ProjectName = %q, want orders-api", got)
	}
	ok(t, os.Symlink("../kit", filepath.Join(app, "linked")))
	for _, tc := range []struct {
		name, replace, flags, entry string
		builds                      bool
	}{
		{"module in the app", "replace example.com/kit => ./kit\n", "", "", true},
		{"module outside the app", "replace example.com/kit => ../kit\n", "", "", false},
		{"module outside the app that the named entry reaches", "replace example.com/kit => ../kit\n", "", "cmd/main.go", false},
		{"module outside the app that only another package imports", "replace example.com/kit => ../kit\n", "", "tools/main.go", true},
		{"linked module outside the app", "replace example.com/kit => ./linked\n", "", "", false},
		{"module by a path outside the app", "replace example.com/kit => ../app/kit\n", "", "", false},
		{"unused module outside the app", "replace example.com/kit => ./kit\nreplace example.com/kit v0.0.1 => ../kit\n", "", "", true},
		{"module of a workspace", "", "", "", false},
		{"module of another go.mod", "", "-modfile=alt.mod", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			put(t, app, "go.mod", mod+tc.replace)
			t.Setenv("GOFLAGS", tc.flags)
			source := Path{Dir: filepath.Join(app, tc.entry)}
			if err := Check(t.Context(), Consumer{Dir: app, Targets: []string{TargetGo}, Server: source}, Options{}); (err == nil) != tc.builds {
				t.Errorf("Check = %v, want success %t", err, tc.builds)
			}
			if _, err := Findings(t.Context(), Consumer{Server: source}, Options{}); err == nil || strings.Contains(err.Error(), "the server exited before it listed its catalog") != tc.builds {
				t.Errorf("Findings = %v, want a build %t", err, tc.builds)
			}
		})
	}
	put(t, app, "go.mod", mod+"replace example.com/kit => ./kit\n")
	if _, err := Findings(t.Context(), Consumer{Server: Path{Dir: filepath.Join(app, "nested")}}, Options{}); err == nil || !strings.Contains(err.Error(), "the server exited before it listed its catalog") {
		t.Errorf("Findings of an app nested in a module = %v, want a build", err)
	}
	testfiles.Write(t, app, map[string]string{
		"go.mod": mod + "replace example.com/kit => ../kit\n", "vendor/example.com/kit/kit.go": "package kit\n",
		"vendor/modules.txt": "# example.com/kit v0.0.0 => ../kit\n## explicit; go 1.27.0\nexample.com/kit\n# example.com/kit => ../kit\n",
	})
	if err := Check(t.Context(), Consumer{Dir: app, Targets: []string{TargetGo}}, Options{}); err != nil {
		t.Errorf("Check of a vendored module = %v", err)
	}
}
