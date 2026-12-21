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
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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

func writeProvider(t *testing.T, root, name string) {
	t.Helper()
	testfiles.Write(t, root, map[string]string{
		"server.py":   pythonProvider,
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
		if !strings.Contains(args[2], `"io.modelcontextprotocol/files"`) || !slices.Equal(args[4:], []string{"tools/list", "resources/list", "events/list"}) {
			return fmt.Errorf("runner asked %q", args[2:])
		}
		var d struct{ Name string }
		if data, err := os.ReadFile(filepath.Join(args[0], "server.json")); err == nil {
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
		{
			d, found := docs[filepath.Base(r.URL.Path)]
			if !found {
				return nil, fmt.Errorf("unexpected OCI document: %s", r.URL)
			}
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

func checkoutConsumer(t *testing.T, targets ...string) (Consumer, func(context.Context, string, string, []string, io.Writer) error) {
	t.Helper()
	root := t.TempDir()
	checkout, orders := filepath.Join(root, "checkout"), filepath.Join(root, "orders")
	writeProvider(t, orders, "orders")
	testfiles.Write(t, checkout, map[string]string{
		"package.json": `{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`,
		"server.ts":    "export default {};\n",
		"server.json":  string(mustJSON(t, map[string]any{"name": "example.com/checkout", "version": "1.0.0", "description": "Checkout"})),
	})
	c := Consumer{Name: "checkout", Dir: checkout, Targets: targets, Server: Path{Dir: filepath.Join(checkout, "server.ts")}, Sources: []Source{{Server: Path{Dir: orders}}}}
	return c, fakeRun(map[string]any{"example.com/checkout": listing(statusTool), "example.com/orders": listing(lookupTool)})
}

func TestChanges(t *testing.T) {
	const (
		order     = `{"type":"object","properties":{"id":{"type":"string"},"n":{"type":"number","maximum":1.0}},"required":["id","n"],"anyOf":[{"const":{"title":"t"}}]}`
		annotated = `{"$comment":"c","type":"object","required":["n","id"],"anyOf":[{"title":"c","const":{"title":"t"}}],"properties":{"n":{"maximum":1.0,"type":"number","title":"N"},"id":{"type":"string","description":"The id","examples":["1"]}}}`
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
		name                string
		expected, published *Metadata
		want                int
	}{
		{"annotations and order", expected, contract([]Tool{list, get(annotated, annotated)}, annotated, annotated, annotated), 0},
		{"a tool more", expected, contract(append(tools, added), order, order, order), 0},
		{"everything gone", expected, &Metadata{Identity: expected.Identity, Schema: &Contract{}}, 4},
		{"a property named like an annotation", expected, contract([]Tool{get(order, named), list}, order, order, order), 1},
		{"a value named like an annotation", expected, contract([]Tool{get(order, untitled), list}, order, order, order), 1},
		{"an output more", expected, contract([]Tool{get(order, order), typed}, order, order, order), 1},
		{"a resource's contents", expected, contract(tools, named, order, order), 1},
		{"an event's arguments", expected, contract(tools, order, named, order), 1},
		{"an event's data", expected, contract(tools, order, order, named), 1},
		{"another version", expected, &Metadata{Identity: Identity{"a", "2"}, Schema: expected.Schema}, 1},
		{"no contract", expected, &Metadata{Identity: expected.Identity}, 1},
		{"nothing", expected, nil, 1},
		{"no expected contract", &Metadata{Identity: expected.Identity}, expected, 1},
	} {
		if changes := Changes(tc.expected, tc.published); len(changes) != tc.want {
			t.Errorf("%s: %q (%d), want %d", tc.name, changes, len(changes), tc.want)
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
	if doc := prepared.Documents()[ref]; len(requires) != 1 || doc == nil || len(doc.Requires) != 1 || doc.Requires["inventory"] == "" {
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

func TestRelaxOutputSchema(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"format":{"type":"string","format":"uri"},"meta":{"type":"object","additionalProperties":{"type":"object","additionalProperties":false,"properties":{"at":{"type":"string","format":"date-time"}}}}},"required":["format"]}`)
	got := string(relaxOutputSchema(raw))
	if strings.Contains(got, `"additionalProperties":false`) {
		t.Fatalf("did not strip additionalProperties:false: %s", got)
	}
	if strings.Contains(got, `"format":"uri"`) || strings.Contains(got, `"format":"date-time"`) {
		t.Fatalf("did not strip format keyword: %s", got)
	}
	if !strings.Contains(got, `"properties":{"format":{"type":"string"}`) {
		t.Fatalf("stripped property named format: %s", got)
	}
	if !strings.Contains(got, `"additionalProperties":{"properties":{"at":{"type":"string"}}`) {
		t.Fatalf("stripped map-valued additionalProperties: %s", got)
	}

	// Match-sensitive subschemas (oneOf, not, if, contains+maxContains) and $defs they reference must stay intact.
	sensitive := json.RawMessage(`{
		"type": "object",
		"additionalProperties": false,
		"$defs": {
			"BranchA": {"type": "object", "properties": {"id": {"type": "string", "format": "uuid"}}, "required": ["id"], "additionalProperties": false},
			"BranchB": {"type": "object", "properties": {"id": {"type": "string"}, "detail": {"$ref": "#/$defs/Detail"}}, "required": ["id", "detail"], "additionalProperties": false},
			"Detail": {"type": "object", "properties": {"note": {"type": "string"}}, "additionalProperties": false},
			"Positive": {"type": "object", "properties": {"at": {"type": "string", "format": "date-time"}}, "additionalProperties": false}
		},
		"properties": {
			"union": {"oneOf": [{"$ref": "#/$defs/BranchA"}, {"$ref": "#/$defs/BranchB"}]},
			"negated": {"not": {"type": "object", "properties": {"x": {"type": "string"}}, "additionalProperties": false}},
			"cond": {
				"if": {"type": "object", "properties": {"kind": {"type": "string"}}, "additionalProperties": false},
				"then": {"type": "object", "properties": {"t": {"type": "string", "format": "uri"}}, "additionalProperties": false},
				"else": {"type": "object", "properties": {"e": {"type": "string", "format": "uri"}}, "additionalProperties": false}
			},
			"bounded": {"type": "array", "contains": {"type": "object", "additionalProperties": false}, "maxContains": 1},
			"unbounded": {"type": "array", "contains": {"type": "object", "additionalProperties": false}},
			"pos": {"$ref": "#/$defs/Positive"}
		}
	}`)
	var parsed map[string]any
	ok(t, json.Unmarshal(relaxOutputSchema(sensitive), &parsed))
	if _, exists := parsed["additionalProperties"]; exists {
		t.Fatalf("did not relax root additionalProperties: %v", parsed)
	}
	defs := parsed["$defs"].(map[string]any)
	for _, kept := range []string{"BranchA__strict", "BranchB__strict", "Detail__strict"} {
		if ap, ok := defs[kept].(map[string]any)["additionalProperties"].(bool); !ok || ap {
			t.Fatalf("$defs.%s lost additionalProperties:false: %v", kept, defs[kept])
		}
	}
	if _, exists := defs["Positive"].(map[string]any)["additionalProperties"]; exists {
		t.Fatalf("$defs.Positive was not relaxed: %v", defs["Positive"])
	}
	props := parsed["properties"].(map[string]any)
	if ap, ok := props["negated"].(map[string]any)["not"].(map[string]any)["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("not subschema was relaxed: %v", props["negated"])
	}
	cond := props["cond"].(map[string]any)
	if ap, ok := cond["if"].(map[string]any)["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("if subschema was relaxed: %v", cond["if"])
	}
	for _, branch := range []string{"then", "else"} {
		if _, exists := cond[branch].(map[string]any)["additionalProperties"]; exists {
			t.Fatalf("%s subschema was not relaxed: %v", branch, cond[branch])
		}
	}
	if ap, ok := props["bounded"].(map[string]any)["contains"].(map[string]any)["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("contains with maxContains was relaxed: %v", props["bounded"])
	}
	if _, exists := props["unbounded"].(map[string]any)["contains"].(map[string]any)["additionalProperties"]; exists {
		t.Fatalf("contains without maxContains was not relaxed: %v", props["unbounded"])
	}

	// Shared $defs across ordinary properties, root unions, nested unions inside ordinary $defs,
	// transitive child $refs, and nested property $refs are relaxed cleanly and deterministically.
	shared := json.RawMessage(`{
		"type": "object",
		"$defs": {
			"Line": {"type": "object", "properties": {"sku": {"type": "string"}}, "required": ["sku"], "additionalProperties": false},
			"Order": {"type": "object", "properties": {"id": {"type": "string"}, "line": {"$ref": "#/$defs/Line"}, "summary": {"type": "object", "properties": {"id": {"type": "string"}}, "required": ["id"], "additionalProperties": false}}, "required": ["id"], "additionalProperties": false},
			"Status": {"oneOf": [{"$ref": "#/$defs/Order"}, {"$ref": "#/$defs/Order/properties/summary"}]}
		},
		"properties": {
			"order": {"$ref": "#/$defs/Order"},
			"status": {"oneOf": [{"$ref": "#/$defs/Order"}, {"type": "string"}]},
			"nestedStatus": {"$ref": "#/$defs/Status"}
		}
	}`)
	first := relaxOutputSchema(shared)
	for range 10 {
		if got := relaxOutputSchema(shared); string(got) != string(first) {
			t.Fatalf("relaxOutputSchema is non-deterministic:\n%s\nvs\n%s", first, got)
		}
	}
	var sharedParsed map[string]any
	ok(t, json.Unmarshal(first, &sharedParsed))
	sharedDefs := sharedParsed["$defs"].(map[string]any)
	for _, relaxedDef := range []string{"Order", "Line"} {
		if _, exists := sharedDefs[relaxedDef].(map[string]any)["additionalProperties"]; exists {
			t.Fatalf("ordinary shared $defs.%s was not relaxed: %v", relaxedDef, sharedDefs[relaxedDef])
		}
	}
	if orderLineRef := sharedDefs["Order"].(map[string]any)["properties"].(map[string]any)["line"].(map[string]any)["$ref"].(string); orderLineRef != "#/$defs/Line" {
		t.Fatalf("ordinary Order.line $ref = %q, want #/$defs/Line", orderLineRef)
	}
	strictOrder := sharedDefs["Order__strict"].(map[string]any)
	if ap, ok := strictOrder["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("Order__strict lost additionalProperties:false: %v", strictOrder)
	}
	if strictLineRef := strictOrder["properties"].(map[string]any)["line"].(map[string]any)["$ref"].(string); strictLineRef != "#/$defs/Line__strict" {
		t.Fatalf("Order__strict.line $ref = %q, want #/$defs/Line__strict", strictLineRef)
	}
	if ap, ok := sharedDefs["Line__strict"].(map[string]any)["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("Line__strict lost additionalProperties:false: %v", sharedDefs["Line__strict"])
	}
	statusOneOf := sharedDefs["Status"].(map[string]any)["oneOf"].([]any)
	if ref := statusOneOf[0].(map[string]any)["$ref"].(string); ref != "#/$defs/Order__strict" {
		t.Fatalf("nested Status oneOf[0] $ref = %q, want #/$defs/Order__strict", ref)
	}
	nestedSummaryRef := statusOneOf[1].(map[string]any)["$ref"].(string)
	nestedSummaryName := strings.TrimPrefix(nestedSummaryRef, "#/$defs/")
	if ap, ok := sharedDefs[nestedSummaryName].(map[string]any)["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("nested property strict clone %s lost additionalProperties:false: %v", nestedSummaryName, sharedDefs[nestedSummaryName])
	}

	// Percent-encoded def names stay resolvable and embedded $id resources remain intact.
	encoded := json.RawMessage(`{
		"type": "object",
		"$defs": {"A%20B": {"type": "object", "properties": {"id": {"type": "string"}}, "additionalProperties": false}},
		"properties": {
			"u": {"oneOf": [{"$ref": "#/$defs/A%2520B"}, {"type": "string"}]},
			"embedded": {"$id": "https://example.com/sub", "$defs": {"V": {"type": "object", "additionalProperties": false}}, "oneOf": [{"$ref": "#/$defs/V"}, {"type": "string"}]}
		}
	}`)
	var encParsed map[string]any
	ok(t, json.Unmarshal(relaxOutputSchema(encoded), &encParsed))
	uRef := encParsed["properties"].(map[string]any)["u"].(map[string]any)["oneOf"].([]any)[0].(map[string]any)["$ref"].(string)
	if _, _, resolved := resolvePointer(encParsed, uRef); !resolved {
		t.Fatalf("percent-encoded strict ref %q did not resolve in %v", uRef, encParsed["$defs"])
	}
	embRef := encParsed["properties"].(map[string]any)["embedded"].(map[string]any)["oneOf"].([]any)[0].(map[string]any)["$ref"].(string)
	if embRef != "#/$defs/V" {
		t.Fatalf("embedded $id ref was rewritten to %q, want #/$defs/V", embRef)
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
		name    string
		files   map[string]string
		want    []string
		wantErr bool
	}{
		{"unrelated frontend", map[string]string{"package.json": `{"devDependencies":{"vite":"*"}}`, "server.py": ""}, nil, false},
		{"python with frontend", map[string]string{"package.json": `{}`, "pyproject.toml": "[project]\ndependencies = [\"holon-sh @ https://example.com/sdk.tar.gz\"]"}, []string{TargetPy}, false},
		{"all", map[string]string{"package.json": `{"devDependencies":{"holon-sh":"*","holon-ui":"*"}}`, "requirements.txt": "holon-sh==1.0.0"}, []string{TargetTS, TargetUI, TargetPy}, false},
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
		{"orders=", Source{}},
		{"https://registry.example/v0/servers/example.com%2Forders/versions/latest", Source{}},
		{"https://user:secret@x.example/mcp", Source{}},
	} {
		if got, err := ParseSource(tc.arg); (err != nil) != (tc.want.Server == nil) || err == nil && got != tc.want {
			t.Errorf("ParseSource(%q) = %+v, %v; want %+v", tc.arg, got, err, tc.want)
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
			c := Consumer{Name: "app", Dir: dir, Targets: tc.targets, Sources: []Source{{Server: must(NewDocument(ordersMetadata()))(t)}}}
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
		writeProvider(t, filepath.Join(root, name), strings.TrimSuffix(name, "-copy"))
	}
	testfiles.Write(t, root, map[string]string{
		"odd/server.json":    `{"name":"example.com/---","version":"1.0.0","description":"Odd"}`,
		"nameless/server.py": pythonProvider, "go/server.go": "package main\n",
	})
	results := map[string]any{
		"example.com/orders": listing(lookupTool), "example.com/broken": &RunnerError{Status: 2, Stderr: "tools are registered dynamically"},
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
		{name: "unnamed server", sources: []Source{source("nameless")}},
		{name: "go without server.json", sources: []Source{source("go")}},
		{name: "extraction diagnostic", sources: []Source{source("broken")}, want: "tools are registered dynamically"},
		{name: "invalid derived alias", sources: []Source{source("odd")}},
		{name: "duplicate alias", sources: []Source{orders, source("orders-copy")}},
		{name: "own server outside the consumer", server: orders.Server.(Path)},
		{name: "events and tools in one Python package", target: TargetPy, unread: true, sources: []Source{eventSource("orders"), eventSource("orders-events")}},
		{name: "two aliases in one Go package", target: TargetGo, unread: true, sources: []Source{eventSource("my-orders"), eventSource("myorders")}},
		{name: "a dependency under the own server's name", target: TargetTS, unread: true, sources: []Source{eventSource("app")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Consumer{Name: "app", Dir: app, Targets: []string{cmp.Or(tc.target, TargetTS)}, Server: tc.server, ServerUnread: tc.unread, Sources: tc.sources}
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
		{target: TargetPy, name: "holon/__init__.py", text: mine, kept: true},
		{target: TargetPy, name: "holon/apps/orders/__pycache__/x.pyc", text: mine},
		{target: TargetPy, name: "holon/apps/orders/__init__.py", text: "#" + generated},
		{target: TargetGo, name: "holon/apps/orders/__init__.py", text: "#" + generated, kept: true},
	} {
		dir := t.TempDir()
		testfiles.Write(t, dir, map[string]string{"package.json": "{}", ".venv/bin/python": "", tc.name: tc.text})
		writeProvider(t, dir, "orders")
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
	writeProvider(t, orders, "orders")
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

	// A runner's answers make the contract: the lists the server declares, page by page and sorted;
	// a declared list that failed fails it, and a Path with Served answers without running the server.
	served := t.TempDir()
	put(t, served, "server.py", pythonProvider)
	answers := listing(Tool{Name: "read", Input: json.RawMessage(`{"type":"object"}`)}, lookupTool)
	answers.ServerInfo = json.RawMessage(`{"name":"example.com/live","version":"99","description":"live"}`)
	answers.Lists["resources/list"] = ServedList{Error: "Method not found"}
	answers.Lists["events/list"] = ServedList{Error: "events are broken"}
	answers.Capabilities.AddExtension("io.modelcontextprotocol/events", nil)
	noRun := Options{Run: func(context.Context, string, string, []string, io.Writer) error { return errors.New("ran the server") }}
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: served, Served: &answers}}, noRun); err == nil {
		t.Fatal("accepted a declared list that failed")
	}
	delete(answers.Capabilities.Extensions, "io.modelcontextprotocol/events")
	if doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: served, Served: &answers}}, noRun); err != nil || doc.Identity != (Identity{"example.com/live", "99"}) || len(doc.Schema.Tools) != 2 || doc.Schema.Tools[0].Name != "lookup" || doc.Schema.Resources != nil {
		t.Fatalf("served contract without server.json = %+v, %v", doc, err)
	}
	options = Options{Run: fakeRun(map[string]any{"example.com/orders": answers})}
	if doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, options); err != nil || doc.Identity != (Identity{"example.com/orders", "1.0.0"}) || len(doc.Schema.Tools) != 2 {
		t.Fatalf("runner contract with server.json = %+v, %v", doc, err)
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
		name, alias, env, signedIn string
		wantErr                    bool
		signInErr                  error
	}{
		{"refused", "my-docs", "MY_DOCS_MCP_TOKEN=bad-value", "good-value", true, nil},
		{"missing", "docs", "OTHER_MCP_TOKEN=good-value", "", true, nil},
		{"no alias to name it", "", "DOCS_MCP_TOKEN=good-value", "", true, nil},
		{"signed in", "", "", "good-value", false, nil},
		{"signed in and refused", "", "", "bad-value", true, nil},
		{"signed out", "", "", "", true, errors.New("not signed in")},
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
			if tc.wantErr {
				if err == nil || strings.Contains(err.Error(), "-value") || tc.signInErr != nil && !errors.Is(err, tc.signInErr) {
					t.Fatalf("ResolveDocument = %v, want error without the token", err)
				}
			} else if err != nil || len(doc.Schema.Tools) != 1 {
				t.Fatalf("ResolveDocument = %+v, %v", doc, err)
			}
		})
	}
	consumer := func(alias string) Consumer {
		return Consumer{Name: alias, Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{{Alias: alias, Server: Endpoint(server.URL)}}}
	}
	if _, err := Prepare(t.Context(), []Consumer{consumer("signed"), consumer("unsigned")}, Options{Env: []string{"SIGNED_MCP_TOKEN=good-value"}}); err == nil {
		t.Fatal("Prepare shared a signed consumer's result with an unsigned alias")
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
	defaultImg := imageTransport(t, ordersMetadata(), false, false)
	var img http.RoundTripper
	hosts := map[string]http.RoundTripper{
		strings.TrimPrefix(server.URL, "https://"): server.Client().Transport,
		strings.TrimPrefix(live.URL, "http://"):    http.DefaultTransport,
	}
	client := &http.Client{Transport: registryResponse(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "images.example" {
			return img.RoundTrip(r)
		}
		if rt, found := hosts[r.URL.Host]; found {
			return rt.RoundTrip(r)
		}
		return nil, fmt.Errorf("unexpected request host: %s", r.URL.Host)
	})}
	ref := protocol.RegistryRef{Name: identity.Name, Version: identity.Version, Registry: server.URL}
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
			record, img = tc.record, cmp.Or(tc.image, defaultImg)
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
