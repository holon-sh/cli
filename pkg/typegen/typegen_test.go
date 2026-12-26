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
	"os/exec"
	"path/filepath"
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

func fakeRun(results map[string]any) func(context.Context, string, string, string, []string, io.Writer) error {
	return func(_ context.Context, _, _, _ string, args []string, stdout io.Writer) error {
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

func checkoutConsumer(t *testing.T, targets ...string) (Consumer, func(context.Context, string, string, string, []string, io.Writer) error) {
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
	get := func(in, out string) Tool {
		return Tool{Name: "get", Input: json.RawMessage(in), Output: json.RawMessage(out)}
	}
	list, told := Tool{Name: "list", Input: json.RawMessage(order)}, Tool{Name: "list", Input: json.RawMessage(order), Returns: "text"}
	typed, added := Tool{Name: "list", Input: list.Input, Output: list.Input}, Tool{Name: "new", Input: list.Input, Output: list.Input}
	tools := []Tool{get(order, order), list}
	expected := contract(tools, order, order, order)
	declared := func(annotations string) *Metadata {
		export := get(order, order)
		export.Annotations = json.RawMessage(annotations)
		return contract([]Tool{export}, order, order, order)
	}
	returning := func(output string) *Metadata {
		page := json.RawMessage(`{"tools":[{"name":"export","inputSchema":{"type":"object"},"_meta":{"sh.holon/fn":{"output":"` + output + `"}}}]}`)
		listed := must(listCatalog(&mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}, func(string) ([]json.RawMessage, error) { return []json.RawMessage{page}, nil }))(t)
		return contract(listed.Tools, order, order, order)
	}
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
		{"a custom keyword's schema named like an annotation", contract(nil, `{"x":{"title":{}}}`, order, order), contract(nil, `{"x":{"title":{"type":"string"}}}`, order, order), 1},
		{"an output more", expected, contract([]Tool{get(order, order), typed}, order, order, order), 1},
		{"another kind of output", expected, contract([]Tool{get(order, order), told}, order, order, order), 1},
		{"a file no longer returned", returning("file"), returning("object"), 1},
		{"a task no more", declared(`{"sh.holon/fn":{"task":true}}`), declared(`{}`), 1},
		{"a task now", declared(`{}`), declared(`{"sh.holon/fn":{"task":true}}`), 0},
		{"a read no more", declared(`{"readOnlyHint":true,"sh.holon/fn":{"effect":"read"}}`), declared(`{"readOnlyHint":false}`), 1},
		{"a read changed to write keeping readOnlyHint", declared(`{"readOnlyHint":true,"sh.holon/fn":{"effect":"read"}}`), declared(`{"readOnlyHint":true,"sh.holon/fn":{"effect":"write"}}`), 1},
		{"a read changed to task keeping readOnlyHint", declared(`{"readOnlyHint":true,"sh.holon/fn":{"effect":"read"}}`), declared(`{"readOnlyHint":true,"sh.holon/fn":{"task":true}}`), 1},
		{"a read-only tool made destructive", declared(`{"readOnlyHint":true}`), declared(`{"readOnlyHint":false,"destructiveHint":true}`), 1},
		{"a read without its hint", declared(`{"readOnlyHint":true,"sh.holon/fn":{"effect":"read"}}`), declared(`{"sh.holon/fn":{"effect":"read"}}`), 0},
		{"a read in a contract of an older CLI", declared(`{"readOnlyHint":true,"sh.holon/fn":{"effect":"read"}}`), declared(`{"readOnlyHint":true}`), 0},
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

// functionsPage lists what the SDKs list for functions declared with app.fn, and a read-only tool of another kind.
const functionsPage = `{"tools":[
	{"name":"export_orders","inputSchema":{"type":"object","properties":{"store":{"type":"string"}},"required":["store"]},"outputSchema":{"type":"object","properties":{"url":{"type":"string"}},"required":["url"]},
		"annotations":{"readOnlyHint":false,"destructiveHint":false},"_meta":{"sh.holon/fn":{"effect":"write","output":"object","confirm":false,"task":true}}},
	{"name":"look","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true,"sh.holon/fn":{"effect":"read","task":true}}},
	{"name":"order_placed","inputSchema":{"type":"object","properties":{"store":{"type":"string","maxLength":64},"since":{"type":"string"}},"required":["store"]},
		"outputSchema":{"$ref":"#/$defs/Page","$defs":{
			"Page":{"type":"object","properties":{"a_tags":{"anyOf":[{"type":"array","items":{"type":"string"}},{"type":"null"}]},"orders":{"type":["null","array"],"items":{"$ref":"#/$defs/Order"}},"more":{"type":"boolean"}},"required":["orders"]},
			"Order":{"type":"object","properties":{"id":{"type":"string"},"sku":{"type":"string"}},"required":["id","sku"]}}},
		"annotations":{"readOnlyHint":true},"_meta":{"sh.holon/fn":{"effect":"read","output":"object","confirm":false,"now":true}}},
	{"name":"orders","inputSchema":{"type":"object","properties":{"store":{"type":"string"}},"required":["store"]},"outputSchema":{"type":"object","properties":{"result":{"type":"array","items":{"type":"string"}}},"required":["result"]},
		"annotations":{"readOnlyHint":true},"_meta":{"sh.holon/fn":{"effect":"read","output":"value","confirm":false}}},
	{"name":"pack","inputSchema":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]},"annotations":{"readOnlyHint":false,"destructiveHint":false},"_meta":{"sh.holon/fn":{"effect":"write","output":"void","confirm":false,"now":true}}},
	{"name":"summary","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true},"_meta":{"sh.holon/fn":{"effect":"read","output":"text","confirm":false,"task":true}}}
]}`

func functionsContract(t *testing.T, events string) (*Contract, error) {
	t.Helper()
	caps := &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}
	caps.AddExtension(eventsExtension, nil)
	return listCatalog(caps, func(method string) ([]json.RawMessage, error) {
		if method == "events/list" {
			return []json.RawMessage{json.RawMessage(`{"events":` + events + `}`)}, nil
		}
		return []json.RawMessage{json.RawMessage(functionsPage)}, nil
	})
}

func TestContractsKeepWhatFunctionsDeclare(t *testing.T) {
	const listed = `{"name":"order_placed","inputSchema":{"type":"object"},"payloadSchema":{}}`
	contract := must(functionsContract(t, `[`+listed+`,{"name":"audit","inputSchema":{"type":"object"},"payloadSchema":{}}]`))(t)
	if alone := must(functionsContract(t, `[{"name":"audit","inputSchema":{"type":"object"},"payloadSchema":{}}]`))(t); encoded(alone) != encoded(contract) {
		t.Errorf("an app's contract depends on whether Holon lists its events:\n%s\n%s", encoded(alone), encoded(contract))
	}
	got := map[string]string{}
	for _, tool := range must(NewDocument(&Metadata{Identity: Identity{"a", "1"}, Schema: contract}))(t).Schema.Tools {
		got[tool.Name] = string(tool.Annotations)
	}
	if want := map[string]string{
		"export_orders": `{"destructiveHint":false,"readOnlyHint":false,"sh.holon/fn":{"task":true}}`,
		"look":          `{"readOnlyHint":true}`,
		"order_placed":  `{"readOnlyHint":true,"sh.holon/fn":{"effect":"read","now":true}}`,
		"orders":        `{"readOnlyHint":true,"sh.holon/fn":{"effect":"read"}}`,
		"pack":          `{"readOnlyHint":false,"destructiveHint":false}`,
		"summary":       `{"readOnlyHint":true,"sh.holon/fn":{"effect":"read","task":true}}`,
	}; !maps.Equal(got, want) {
		t.Errorf("annotations = %v, want %v", got, want)
	}
	if len(contract.Events) != 2 || contract.Events[1].Name != "order_placed" {
		t.Fatalf("events = %+v, want audit and order_placed", contract.Events)
	}
	placed := contract.Events[1]
	if want := `{"properties":{"store":{"maxLength":64,"type":"string"}},"required":["store"],"type":"object"}`; string(placed.Input) != want {
		t.Errorf("arguments = %s, want %s", placed.Input, want)
	}
	if !strings.HasPrefix(string(placed.Payload), `{"$defs":{"Order":`) || !strings.HasSuffix(string(placed.Payload), `"$ref":"#/$defs/Order"}`) {
		t.Errorf("data = %s, want an Order", placed.Payload)
	}
	for _, output := range []string{``, `,"outputSchema":{"type":"object","properties":{"a":{"type":"string"}}}`, `,"outputSchema":{"type":"object","properties":{"a":{"type":"array"},"b":{"type":"array"}}}`} {
		page := json.RawMessage(`{"tools":[{"name":"get","inputSchema":{"type":"object"}` + output + `,"_meta":{"sh.holon/fn":{"effect":"read","now":true}}}]}`)
		if _, err := listCatalog(&mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}, func(string) ([]json.RawMessage, error) { return []json.RawMessage{page}, nil }); err == nil {
			t.Errorf("accepted an event source without one list: %s", page)
		}
	}
	writeROPage := json.RawMessage(`{"tools":[{"name":"mut","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true},"_meta":{"sh.holon/fn":{"effect":"write","now":true}}}]}`)
	writeRO := must(listCatalog(&mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}, func(string) ([]json.RawMessage, error) { return []json.RawMessage{writeROPage}, nil }))(t)
	if len(writeRO.Events) != 0 || string(writeRO.Tools[0].Annotations) != `{"readOnlyHint":true,"sh.holon/fn":{"effect":"write"}}` {
		t.Fatalf("write+readOnlyHint: events=%+v annotations=%s", writeRO.Events, writeRO.Tools[0].Annotations)
	}
	for _, tc := range []struct{ name, input, output, absent, want string }{
		{"$ref+allOf cursor", `{"$ref":"#/$defs/A","$defs":{"A":{"allOf":[{"type":"object","properties":{"store":{"type":"string"}},"required":["store"]},{"$ref":"#/$defs/C"}]},"C":{"type":"object","properties":{"since":{"type":"string"}},"required":["since"]}}}`, `{"type":"object","properties":{"o":{"type":"array","items":{"type":"string"}}}}`, `"since"`, `"store"`},
		{"item $defs + local $ref", `{"type":"object","properties":{"since":{"type":"string"}}}`, `{"type":"object","$defs":{"Order":{"type":"number"},"Cur":{"type":"string"}},"properties":{"sample":{"type":"object","properties":{"c":{"$ref":"#/$defs/Cur"}}},"o":{"type":"array","items":{"type":"object","$defs":{"Order":{"type":"string"}},"properties":{"a":{"$ref":"#/$defs/Order"},"b":{"$ref":"#/properties/sample"},"d":{"$ref":"#/properties/sample"}}}}}}`, `#/properties/sample`, `"Order":{"type":"string"}`},
		{"cyclic local $ref", `{"$ref":"#/$defs/L","$defs":{"L":{"$ref":"#/$defs/L","properties":{"since":{"type":"string"}}}}}`, `{"type":"object","properties":{"sample":{"type":"object","properties":{"sku":{"type":"string"},"next":{"$ref":"#/properties/sample"}}},"o":{"type":"array","items":{"$ref":"#/properties/sample"}}}}`, `"since"`, `"sku":{"type":"string"}`},
	} {
		ev := must(Tool{Name: "f", Input: json.RawMessage(tc.input), Output: json.RawMessage(tc.output)}.event())(t)
		both := string(ev.Input) + string(ev.Payload)
		if strings.Contains(both, tc.absent) || !strings.Contains(both, tc.want) {
			t.Errorf("%s: in=%s out=%s", tc.name, ev.Input, ev.Payload)
		}
		if tc.name == "item $defs + local $ref" {
			c := jsonschema.NewCompiler()
			ok(t, c.AddResource("p.json", must(jsonschema.UnmarshalJSON(bytes.NewReader(ev.Payload)))(t)))
			ok(t, must(c.Compile("p.json"))(t).Validate(map[string]any{"a": "ok", "b": map[string]any{"c": "USD"}, "d": map[string]any{"c": "EUR"}}))
		}
	}
}

func TestClientsKeepWhatFunctionsDeclare(t *testing.T) {
	doc := must(NewDocument(&Metadata{Identity: Identity{"example.com/reports", "1"}, Schema: must(functionsContract(t, `[]`))(t)}))(t)
	metadata := &Metadata{Identity: Identity{"example.com/shop", "1"}, Requires: map[string]string{"re-ports": doc.Digest}, Schema: doc.Schema}
	for target, want := range map[string]map[string][]string{
		TargetTS: {
			"index.mjs":                   {`"re-ports": { tools: tools0, events: events0, annotations: {"export_orders":{"destructiveHint":false,"readOnlyHint":false},`, `tasks: {"export_orders":true,"summary":true}, reads: {"order_placed":true,"orders":true,"summary":true} },`},
			"index.d.mts":                 {`occurrences: events0.Outputs; tasks: {"export_orders":true,"summary":true}; reads: {"order_placed":true,"orders":true,"summary":true} };`, `occurrences: {} };`},
			"events/re-ports/index.d.mts": {"order_placed: {\n    /** @maxLength 64 */\n    store: string;\n  };", `order_placed: OutputOrder;`},
		},
		TargetUI: {
			"index.mjs":   {`"shop": { tools: tools1, events: events1,`, `reads: {"order_placed":true,"orders":true,"summary":true} },`},
			"index.d.mts": {`export declare const connect: Connect<Contracts["shop"]>;`},
		},
		TargetPy: {
			"__init__.py": {`"export_orders": {"destructiveHint": False, "readOnlyHint": False, "sh.holon/fn": {"task": True}}`, "from . import re_ports as _re_ports\nfrom . import shop as _shop\n\n"},
			"re_ports/__init__.pyi": {
				"\nfrom holon.client import EventMark as _EventMark, ReadMark as _ReadMark, TaskMark as _TaskMark\nfrom .events import Outputs as _Events\n",
				"\nclass OrderPlacedInput(TypedDict):\n    since: NotRequired[str]\n\n    store: str\n", "\nclass _OrderPlacedInput(TypedDict):\n    since: NotRequired[Union[str, None]]\n\n    store: str\n    \"\"\"maxLength 64\"\"\"\n",
				`    async def export_orders(self, _: _TaskMark = ..., /, **arguments: Unpack[InputStore]) -> ExportOrdersOutput: ...`,
				`    async def look(self, /, **arguments: object) -> _CallToolResult:`,
				`    async def order_placed(self, _: _ReadMark = ..., _event: _EventMark[_Events.order_placed] = ..., /, **arguments: Unpack[_OrderPlacedInput]) -> OutputPage:`,
				`    async def orders(self, _: _ReadMark = ..., /, **arguments: Unpack[InputStore]) -> OrdersOutput:`,
				`    async def pack(self, /, **arguments: Unpack[PackInput]) -> _CallToolResult: ...`,
				`    async def summary(self, _: _ReadMark | _TaskMark = ..., /, **arguments: object) -> _CallToolResult:`,
			},
			"shop/__init__.pyi": {`    async def export_orders(self, /, **arguments: Unpack[InputStore]) -> ExportOrdersOutput: ...`},
		},
		TargetGo: {
			"reports/types.go": {"\ntype OrderPlacedRow = OutputOrder\n"},
			"reports/functions.go": {
				`func (t Tasks) ExportOrders() holon.TaskFunc[ExportOrdersInput, ExportOrdersOutput] {`,
				`func (t Tasks) Summary() holon.TaskFunc[SummaryInput, *mcp.CallToolResult] {`,
				`func (w Watches) Orders(ctx context.Context, input OrdersInput) iter.Seq2[OrdersOutput, error] {`,
				`func (e Events) OrderPlaced(ctx context.Context, input OrderPlacedInput) (*holon.Subscription[OrderPlacedRow], error) {`,
			},
		},
	} {
		c := &preparedConsumer{Consumer: Consumer{Name: "shop", Alias: "shop"}, server: &preparedSource{}}
		files := must(c.clients(target, metadata, map[string]*Document{doc.Digest: doc}))(t)
		for file, lines := range want {
			for _, line := range lines {
				if !strings.Contains(string(files[file]), line) {
					t.Errorf("%s %s has no %s\n%s", target, file, line, files[file])
				}
			}
		}
	}
	plain := must(NewDocument(&Metadata{Identity: Identity{"example.com/reports", "1"}, Schema: &Contract{Tools: []Tool{lookupTool, statusTool}}}))(t)
	for target, file := range map[string]string{TargetPy: "reports/events/__init__.py", TargetGo: "reports/functions.go"} {
		c := &preparedConsumer{Consumer: Consumer{Name: "shop"}}
		files := must(c.clients(target, &Metadata{Identity: metadata.Identity, Requires: map[string]string{"reports": plain.Digest}}, map[string]*Document{plain.Digest: plain}))(t)
		if files[file] != nil || strings.Contains(string(files["reports/__init__.pyi"]), "holon.client") {
			t.Errorf("%s writes %s for an app without functions", target, file)
		}
	}
}

func TestEventSourcesKeepTheirNamesApart(t *testing.T) {
	for _, tc := range []struct {
		target, source, row string
		want                map[string]string
	}{
		{TargetGo, "output_order", "OrderRow", map[string]string{
			"reports/types.go":     "\ntype OutputOrderRow_ = OutputOrderRow\n",
			"reports/functions.go": `(*holon.Subscription[OutputOrderRow_], error) {`,
		}},
		{TargetPy, "list", "Order", map[string]string{
			"reports/__init__.pyi": "/, **arguments: _typing.Unpack[_ListInput]) -> ListOutput: ...\n\n" +
				"class _ListInput(_typing.TypedDict):\n    since: _typing.NotRequired[_typing.Union[_builtins.str, None]]\n",
		}},
	} {
		page := json.RawMessage(`{"tools":[{"name":"` + tc.source + `","inputSchema":{"type":"object","properties":{"since":{"type":"string"}}},"_meta":{"sh.holon/fn":{"effect":"read","now":true}},
			"outputSchema":{"type":"object","properties":{"orders":{"type":"array","items":{"$ref":"#/$defs/` + tc.row + `"}}},"$defs":{"` + tc.row + `":{"type":"object","properties":{"id":{"type":"string"}}}}}}]}`)
		contract := must(listCatalog(&mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}, func(string) ([]json.RawMessage, error) { return []json.RawMessage{page}, nil }))(t)
		doc := must(NewDocument(&Metadata{Identity: Identity{"example.com/reports", "1"}, Schema: contract}))(t)
		c := &preparedConsumer{Consumer: Consumer{Name: "shop"}, server: &preparedSource{}}
		files := must(c.clients(tc.target, &Metadata{Identity: Identity{"example.com/shop", "1"}, Requires: map[string]string{"reports": doc.Digest}}, map[string]*Document{doc.Digest: doc}))(t)
		for file, text := range tc.want {
			if !strings.Contains(string(files[file]), text) {
				t.Errorf("%s has no %s\n%s", file, text, files[file])
			}
		}
	}
}

func TestFunctionAbilitiesEdgeCases(t *testing.T) {
	noAbility := []Tool{
		{Name: "n", Input: json.RawMessage(`{"type":"object"}`), Annotations: json.RawMessage(`{"sh.holon/fn":{"now":true}}`)},
		{Name: "w", Input: json.RawMessage(`{"type":"object"}`), Annotations: json.RawMessage(`{"readOnlyHint":true,"sh.holon/fn":{"effect":"write"}}`)},
	}
	doc := must(NewDocument(&Metadata{Identity: Identity{"example.com/reports", "1"}, Schema: &Contract{Tools: noAbility}}))(t)
	for target, file := range map[string]string{TargetPy: "reports/events/__init__.py", TargetGo: "reports/functions.go", TargetTS: "events/reports/index.mjs"} {
		files := must((&preparedConsumer{Consumer: Consumer{Name: "shop"}}).clients(target, &Metadata{Identity: Identity{"example.com/shop", "1"}, Requires: map[string]string{"reports": doc.Digest}}, map[string]*Document{doc.Digest: doc}))(t)
		if files[file] != nil || strings.Contains(string(files["reports/__init__.pyi"]), "holon.client") {
			t.Errorf("%s writes %s for an app without function abilities", target, file)
		}
	}
	goClient := must(parsedGo([]byte("package r\nfunc (c Client) H() string { return \"x\" }\nfunc (c Client) R(ctx context.Context, in I) (O, error) { _ = \"decoy\"; _, o, e := structured[O](ctx, c.Caller, \"real\", in); return o, e }\n")))(t)
	if m := goClient.methods(); len(m) != 1 || m["real"].Name != "R" {
		t.Fatalf("methods = %+v", m)
	}
	if cyc := must(parsedGo([]byte("package r\ntype A = *B\ntype B = *A\n")))(t); func() error { _, err := cyc.row("A", "o", cyc.named()); return err }() == nil {
		t.Fatal("cyclic types.row() succeeded")
	}
	emptyGo := slotFiles{target: TargetGo, files: map[string][]byte{"r/client.go": []byte("package r\ntype Client struct{}\n")}}
	if ok(t, emptyGo.goAbilities("r", &Contract{Tools: []Tool{{Name: "m", Annotations: json.RawMessage(`{"sh.holon/fn":{"task":true}}`)}}})); emptyGo.files["r/functions.go"] != nil {
		t.Fatalf("wrote empty functions.go: %s", emptyGo.files["r/functions.go"])
	}
	for _, tc := range []struct{ stub, want string }{
		{"# Code generated by flong. DO NOT EDIT.\nfrom __future__ import annotations\n\nclass R:\n    async def run(self, /) -> None: ...\n", "from __future__ import annotations\nfrom holon.client import TaskMark as _TaskMark\n"},
		{"# Code generated by flong. DO NOT EDIT.\n\nclass R:\n    async def run(self, /) -> None: ...\n", "# Code generated by flong. DO NOT EDIT.\n\nfrom holon.client import TaskMark as _TaskMark\nclass R:"},
	} {
		s := slotFiles{target: TargetPy, files: map[string][]byte{"r/__init__.py": []byte("_METHODS: dict[str, str] = {\"run\": \"run\"}\n"), "r/__init__.pyi": []byte(tc.stub)}}
		if ok(t, s.pythonMarks("r", "r", &Contract{Tools: []Tool{{Name: "run", Annotations: json.RawMessage(`{"sh.holon/fn":{"task":true}}`)}}})); !strings.Contains(string(s.files["r/__init__.pyi"]), tc.want) {
			t.Errorf("stub = %s", s.files["r/__init__.pyi"])
		}
	}
	if got := resumable("class I(TypedDict):\n    since: str\n", "I"); got != "class _I(TypedDict):\n    since: NotRequired[Union[str, None]]\n" {
		t.Errorf("resumable(required since) = %q", got)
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
			tool := must(jsonschema.UnmarshalJSON(bytes.NewReader(acceptNewFields(json.RawMessage(`{"outputSchema":` + tc.schema + `}`)))))(t).(map[string]any)
			compiler := jsonschema.NewCompiler()
			compiler.AssertFormat()
			ok(t, compiler.AddResource("output.json", tool["outputSchema"]))
			err := must(compiler.Compile("output.json"))(t).Validate(must(jsonschema.UnmarshalJSON(strings.NewReader(tc.value)))(t))
			if (err == nil) != tc.accepted {
				t.Fatalf("%s: %v", tc.value, err)
			}
		})
	}
}

func TestCheck(t *testing.T) {
	const get, run = `{"name":"get","inputSchema":{"type":"object"}}`, `{"name":"run","inputSchema":{"type":"object"}}`
	for _, tc := range []struct {
		name                   string
		pages                  []string
		rules                  map[string]protocol.AccessRule
		descriptor, serverInfo string
		refused                bool
		findings               int
	}{
		{"rules for listed tools", []string{"[" + get + "]", "[" + run + "]", "null"}, map[string]protocol.AccessRule{"get": {}, "run": {}}, "", "", false, -1},
		{"rule for an unlisted tool", []string{"[" + get + "]"}, map[string]protocol.AccessRule{"remove": {}}, "", "", true, -1},
		{"listed twice", []string{"[" + get + "]", "[" + get + "]"}, nil, "", "", true, -1},
		{"matching server.json name", nil, nil, "example.com/orders", `{"name":"example.com/orders"}`, false, 0},
		{"mismatched server.json name", nil, nil, "example.com/orders", `{"name":"orders"}`, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			served := &Served{ServerInfo: json.RawMessage(tc.serverInfo), Capabilities: &mcp.ServerCapabilities{}}
			if tc.pages != nil {
				var pages []json.RawMessage
				for _, page := range tc.pages {
					pages = append(pages, json.RawMessage(`{"tools":`+page+`}`))
				}
				served.Capabilities.Tools = &mcp.ToolCapabilities{}
				served.Lists = map[string]ServedList{"tools/list": {Pages: pages}}
			}
			var desc *mcpregistry.Descriptor
			if tc.descriptor != "" {
				desc = &mcpregistry.Descriptor{Name: tc.descriptor}
			}
			findings, err := served.Check(desc, tc.rules)
			if (err != nil) != tc.refused {
				t.Fatalf("Check = %v, want refused %t", err, tc.refused)
			}
			if tc.findings >= 0 && len(findings) != tc.findings {
				t.Fatalf("findings = %+v, want %d", findings, tc.findings)
			}
		})
	}
}

func TestCheckReadsFunctionMetadata(t *testing.T) {
	const object = `"outputSchema":{"type":"object","properties":{"id":{"type":"string"}}}`
	for _, tc := range []struct{ name, fields, want string }{
		{"text output", `"_meta":{"sh.holon/fn":{"effect":"read","output":"text"}}`, ""},
		{"no output", `"_meta":{"sh.holon/fn":{"effect":"write","output":"void"}}`, ""},
		{"file output", `"_meta":{"sh.holon/fn":{"effect":"read","output":"file"}}`, ""},
		{"confirmed", `"_meta":{"sh.holon/fn":{"effect":"destructive","output":"object","confirm":true}},` + object, "act: destructive [confirmed]"},
		{"unconfirmed", `"_meta":{"sh.holon/fn":{"effect":"destructive","output":"object","confirm":false}},` + object, ""},
		{"confirmed write", `"_meta":{"sh.holon/fn":{"effect":"write","output":"object","confirm":true}},` + object, "act: write [confirmed]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const described = `"inputSchema":{"type":"object"},"annotations":{"readOnlyHint":false,"destructiveHint":true,"idempotentHint":false,"openWorldHint":false}`
			tools := `[{"name":"plain","description":"List orders.",` + described + `},{"name":"act","description":"Remove an order.",` + described + `,` + tc.fields + `}]`
			served := &Served{
				Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
				Lists:        map[string]ServedList{"tools/list": {Pages: []json.RawMessage{json.RawMessage(`{"tools":` + tools + `}`)}}},
			}
			findings, err := served.Check(nil, nil)
			ok(t, err)
			var got []string
			for _, finding := range findings {
				if finding.Tool == "act" {
					got = append(got, finding.Message)
				}
			}
			if len(findings) != len(got)+1 || strings.Join(got, "\n") != tc.want {
				t.Fatalf("findings = %+v, want one for plain and %q", findings, tc.want)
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
		{"a web server beside an MCP server and a page", map[string]string{"server.js": "import \"./server/server.ts\";", "src/page.ts": node, "server/server.ts": node}, "server", false},
		{"a compiled binary named server", map[string]string{"server": ""}, "", false},
		{"two servers", map[string]string{"server.py": pythonProvider, "server/server.py": pythonProvider}, "", true},
		{"a Python client of holon.apps", map[string]string{"server.py": "from holon.apps import apps\nimport .tools\nprint(apps)\n"}, "", false},
		{"a Python app", map[string]string{"server.py": "from holon.app import App\napp = App('orders')\n"}, ".", false},
		{"a Python entry whose imports lead to its app", map[string]string{"src/server.py": "from .orders import app\n", "src/orders/__init__.py": "from . import (\n    listing as app,\n)\nimport shop.stock\n", "src/orders/listing.py": "", "shop/stock.py": "", "shop/__init__.py": "from holon.app import App\n"}, ".", false},
		{"a TypeScript entry whose imports lead to its app", map[string]string{"src/server.ts": "export { app as default } from \"./tools/index.js\";\n", "src/tools/index.ts": "import \"./greet\";\n", "src/tools/greet.ts": "import { App } from \"holon-sh/app\";\n"}, ".", false},
		{"a Go package that makes its app beside its entry", map[string]string{"server.go": "package main\n\nfunc main() { serve(app) }\n", "app.go": "package main\n\nvar app = holon.MustNewApp(config)\n"}, ".", false},
		{"a Go module that makes its app in its own package, under another import name", map[string]string{"go.mod": "module example.com/shop\n", "server.go": "package main\n\nimport \"example.com/shop/orders\"\n\nfunc main() { orders.App.Serve(ctx) }\n", "orders/orders.go": "package orders\n\nimport sdk \"github.com/holon-sh/sdk-go\"\n\nvar App = sdk.MustNewApp(config)\n"}, ".", false},
		{"a Go web server that calls apps", map[string]string{"go.mod": "module example.com/shop\n", "server.go": "package main\n\nimport (\n\tholon \"github.com/holon-sh/sdk-go\"\n\t\"example.com/shop/web\"\n)\n\nfunc main() { web.NewApp(holon.Peer).Listen() }\n", "web/web.go": "package web\n\nfunc NewApp(peer Peer) *App { return &App{peer} }\n", "web/demo.go": "//go:build demo\n\npackage web\n\nvar demo = holon.MustNewApp(config)\n"}, "", false},
		{"a web server whose agent calls MCP servers", map[string]string{"server.ts": "import { apps } from \"#holon-sh\";\nimport { run } from \"./agent.js\";\n", "agent.ts": "export const run = () => query({ options: { mcpServers: { orders: apps.orders } } });\n"}, "", false},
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

func TestResolveDocumentReadsCommittedContracts(t *testing.T) {
	need(t, "typescript")
	const (
		descriptor  = `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`
		uninstalled = "import { McpServer, createMcpHandler } from \"@modelcontextprotocol/server\";\nimport Database from \"better-sqlite3\";\nexport const driver = Database;\nexport default createMcpHandler(() => new McpServer({ name: \"orders\", version: \"1\" }));"
		openAPI     = `{"openapi":"3.1.0","info":{"title":"Pets","version":"1.0.0"},"servers":[{"url":"https://pets.example.test"}],"paths":{"/pets/{id}":{"get":{"operationId":"getPet","parameters":[{"name":"id","in":"path","required":true,"schema":{"type":"string"}}],"responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}}}}}}}}}`
	)
	contract := string(mustJSON(t, ordersMetadata()))
	for _, tc := range []struct {
		name, source string
		files        map[string]string
		noGo         bool
		want         string
	}{
		{name: "a server whose package is missing", source: "server.ts", files: map[string]string{"server.ts": uninstalled, "server.json": descriptor}, want: "better-sqlite3 is not installed"},
		{name: "its committed contract", source: "server.ts", files: map[string]string{"server.ts": uninstalled, "server.json": descriptor, ContractFile: contract}, want: "lookup"},
		{name: "its committed contract beside a holon-sh without signatures", source: "server.ts", files: map[string]string{"server.ts": uninstalled, "server.json": descriptor, ContractFile: contract, "node_modules/holon-sh/package.json": `{"name":"holon-sh","exports":{}}`}, want: "lookup"},
		{name: "a contract of another version", source: "server.ts", files: map[string]string{"server.ts": uninstalled, "server.json": descriptor, ContractFile: strings.Replace(contract, "1.0.0", "2.0.0", 1)}, want: "describes example.com/orders"},
		{name: "a Go server without go installed", source: "server.go", files: map[string]string{"server.go": "package main\n", "server.json": descriptor, ContractFile: contract}, noGo: true, want: "lookup"},
		{name: "a contract beside two servers", source: ".", files: map[string]string{"server.py": pythonProvider, "server.ts": "export default {};\n", ContractFile: contract}, want: "exactly one server entry"},
		{name: "a directory with only a contract", source: ".", files: map[string]string{ContractFile: contract}, want: "lookup"},
		{name: "a directory with only another server's contract", source: ".", files: map[string]string{ContractFile: contract, "server.json": strings.Replace(descriptor, "orders", "other", 1)}, want: "describes example.com/orders"},
		{name: "a contract file", source: "custom.json", files: map[string]string{"custom.json": contract}, want: "lookup"},
		{name: "a contract file without a contract", source: "custom.json", files: map[string]string{"custom.json": `{"identity":{"name":"example.com/broken","version":"1.0.0"}}`}, want: "has no contract"},
		{name: "an OpenAPI document named like a contract", source: ContractFile, files: map[string]string{ContractFile: openAPI}, want: "getPet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
	if _, err := resolve(Path{Dir: orders}, run(&RunnerError{Status: 3, Stderr: "ModuleNotFoundError: No module named 'holon'\nholon\n"})); err == nil || !strings.Contains(err.Error(), "holon-sh") {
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
		{Path{Dir: orders}, run(answers), Identity{"example.com/orders", "1.0.0"}},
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
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		default:
			http.Error(w, "forbidden", http.StatusForbidden)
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
			signIn := func(_ context.Context, resource string) (string, error) {
				if signedIn || resource != endpoint {
					t.Errorf("signed in again, or for %s rather than %s", resource, endpoint)
				}
				signedIn = true
				return tc.signedIn, tc.signInErr
			}
			doc, err := ResolveDocument(t.Context(), Source{Alias: tc.alias, Server: Endpoint(endpoint)}, Options{HTTPClient: client, SignIn: signIn})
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
		return Consumer{Name: alias, Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{{Alias: alias, Server: Endpoint("https://orders.example")}}}
	}
	t.Setenv("SIGNED_MCP_TOKEN", "good-value")
	if _, err := Prepare(t.Context(), []Consumer{consumer("signed"), consumer("unsigned")}, Options{HTTPClient: client}); err == nil {
		t.Fatal("Prepare shared a signed consumer's result with an unsigned alias")
	}
	t.Setenv("DOCS_MCP_TOKEN", "secret")
	follow := &http.Client{Transport: client.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	must(ResolveDocument(t.Context(), Source{Alias: "docs", Server: Endpoint("https://named.example")}, Options{HTTPClient: follow}))(t)

	meta := must(ResolveDocument(t.Context(), Source{Server: Endpoint("https://live.example")}, Options{HTTPClient: client}))(t)
	bare := must(ResolveDocument(t.Context(), Source{Server: Endpoint("https://bare.example")}, Options{HTTPClient: client}))(t)
	if meta.Identity != (Identity{"Orders Live", "99"}) || bare.Identity != (Identity{"bare", "0.0.0"}) {
		t.Fatalf("identities: %+v, %+v", meta.Identity, bare.Identity)
	}
	if resources := string(mustJSON(t, meta.Schema.Resources)); resources != `[{"uri":"orders://typed","outputSchema":{"type":"string"}},{"uri":"orders://untyped","outputSchema":{}}]` {
		t.Fatalf("resource schemas: %s", resources)
	}
	if events := string(mustJSON(t, meta.Schema.Events)); events != `[{"name":"order.opened","inputSchema":{"type":"object"},"payloadSchema":{}},{"name":"order.shipped","inputSchema":{"type":"object","properties":{"id":{"type":"string"}}},"payloadSchema":{"type":"string"}}]` || bare.Schema.Events != nil {
		t.Fatalf("events = %s, bare = %v", events, bare.Schema.Events)
	}
	c := Consumer{Name: "app", Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{{Server: Endpoint("https://live.example")}}}
	prepared := must(Prepare(t.Context(), []Consumer{c}, Options{HTTPClient: client}))(t)
	if ref := prepared.Metadata()["app"].Requires["orders-live"]; prepared.Documents()[ref] == nil {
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

func TestValidateBinding(t *testing.T) {
	const valid = `{"type":"object","properties":{}}`
	for _, tc := range []struct {
		name, input string
		wantErr     bool
	}{
		{"strict empty properties", `{"type":"object","properties":{},"additionalProperties":false}`, false},
		{"optional parameter", `{"type":"object","properties":{"note":{"type":"string"}}}`, false},
		{"reference", `{"$defs":{"Empty":{"type":"object","properties":{}}},"$ref":"#/$defs/Empty"}`, false},
		{"draft 7", `{"$schema":"http://json-schema.org/draft-07/schema#","definitions":{"Empty":{"type":"object","properties":{},"additionalProperties":false}},"$ref":"#/definitions/Empty"}`, false},
		{"draft 2019-09", `{"$schema":"https://json-schema.org/draft/2019-09/schema","type":"object","properties":{}}`, false},
		{"optional keys with an ECMA-262 pattern", `{"type":"object","patternProperties":{"^x-(?!holon-)":{"type":"string"}}}`, false},
		{"optional parameter defined elsewhere", `{"type":"object","properties":{"note":{"$ref":"https://schemas.example.com/note.json#/$defs/Note"}}}`, false},
		{"optional parameter via local defs to external schema", `{"type":"object","$defs":{"Note":{"$ref":"https://schemas.example.com/note.json"}},"properties":{"note":{"$ref":"#/$defs/Note"}}}`, false},
		{"optional parameter defined elsewhere, by a dynamic reference in a list", `{"type":"object","allOf":[{"properties":{"note":{"$dynamicRef":"https://schemas.example.com/note.json#note"}}}]}`, false},
		{"optional relative external reference under root id", `{"$id":"https://schemas.example.com/root.json","type":"object","properties":{"note":{"$ref":"note.json"}}}`, false},
		{"optional external parameter with unused schema id", `{"type":"object","properties":{"note":{"$id":"https://example.com/note-option.json","$ref":"https://example.com/note.json"}}}`, false},
		{"identified optional property with nested external property", `{"type":"object","properties":{"a":{"$id":"https://local.invalid/a.json","properties":{"x":{"$ref":"https://example.invalid/ext.json"}}}},"allOf":[{"$ref":"https://local.invalid/a.json"}]}`, false},
		{"draft 7 anchor id on optional property with nested external property", `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"a":{"$id":"#foo","properties":{"x":{"$ref":"https://example.invalid/ext.json"}}}},"allOf":[{"$ref":"#foo"}]}`, false},
		{"anchored optional property requiring nested external property", `{"type":"object","properties":{"a":{"$anchor":"foo","required":["x"],"properties":{"x":{"$ref":"https://example.invalid/ext.json"}}}},"allOf":[{"$ref":"#foo"}]}`, true},
		{"anchored optional property with sibling id ref and nested external ref", `{"type":"object","properties":{"b":{"$id":"https://local.invalid/b.json","type":"object"},"a":{"$anchor":"foo","properties":{"x":{"$ref":"https://local.invalid/b.json"},"ext":{"$ref":"https://example.invalid/ext.json"}}}},"allOf":[{"$ref":"#/properties/a/properties/x"}]}`, false},
		{"nested property with external ref before broken local anchor", `{"type":"object","properties":{"a":{"$anchor":"foo","properties":{"x":{"allOf":[{"$ref":"https://example.invalid/external.json"},{"$ref":"#missing"}]}}}},"allOf":[{"$ref":"#foo"}]}`, true},
		{"draft 7 ignored id beside ref does not block sibling external ref", `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","definitions":{"Text":{"type":"string"}},"properties":{"a":{"$id":"https://example.invalid/text.json","$ref":"#/definitions/Text"},"b":{"$ref":"https://example.invalid/text.json"}}}`, false},
		{"optional external parameter with draft 2019 colon anchor ref", `{"type":"object","properties":{"note":{"$ref":"https://example.invalid/note.json#note:v1"}}}`, false},
		{"allOf referencing external anchor is rejected", `{"type":"object","allOf":[{"$ref":"https://example.invalid/note.json#opt"}]}`, true},
		{"external meta-schema is rejected", `{"$schema":"https://example.invalid/custom-meta.json","type":"object"}`, true},
		{"nested custom keyword schema reached via embedded id ref with unavailable dialect is rejected", `{"$ref":"#/x-schemas/Outer","x-schemas":{"Outer":{"$id":"https://local.invalid/outer","$ref":"#/Inner","Inner":{"$id":"https://local.invalid/inner","$schema":"https://example.invalid/custom-meta.json","type":"object"}}}}`, true},
		{"schema keyword in examples or unreferenced custom data does not block external ref", `{"type":"object","properties":{"note":{"$ref":"https://example.invalid/note.json"}},"examples":[{"$schema":"https://example.invalid/note.json"}],"x-unused":{"$schema":"https://example.invalid/note.json"}}`, false},
		{"opposite polarity external refs in anyOf are rejected", `{"type":"object","anyOf":[{"$ref":"https://example.invalid/u1.json"},{"not":{"$ref":"https://example.invalid/u2.json"}}]}`, true},
		{"allOf referencing optional external parameter schema id", `{"type":"object","properties":{"note":{"$id":"https://example.com/note-option.json","$ref":"https://example.com/note.json"}},"allOf":[{"$ref":"https://example.com/note-option.json"}]}`, true},
		{"dynamicAnchor override in property with external ref and required field", `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","$dynamicRef":"base.json#input","$defs":{"Base":{"$id":"base.json","$dynamicAnchor":"input","type":"object"},"Remote":{"$ref":"https://schemas.example.com/remote.json"}},"properties":{"options":{"$dynamicAnchor":"input","required":["token"],"$ref":"#/$defs/Remote"}}}`, true},
		{"optional external parameter beside a pointer to a schema that a sibling names by id", `{"type":"object","$ref":"#/x-schemas/Input","allOf":[{"$ref":"https://example.invalid/input.json"}],"properties":{"note":{"$ref":"https://example.invalid/note.json"}},"x-schemas":{"Input":{"$id":"https://example.invalid/input.json","type":"object"}}}`, false},
		{"optional external parameter beside a broken reference that draft 7 ignores", `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","$dynamicRef":"#/definitions/Missing","properties":{"note":{"$ref":"https://example.invalid/note.json"}}}`, false},
		{"optional external parameter beside a malformed reference", `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"note":{"$ref":"https://example.invalid/note.json"},"alias":{"$ref":"#/x-schemas/Alias"}},"x-schemas":{"Alias":{"$ref":"https://example.invalid/a\\b.json"}}}`, true},
		{"optional external parameter beside broken local reference", `{"type":"object","properties":{"bad":{"$ref":"#/$defs/Missing"},"note":{"$ref":"https://schemas.example.com/note.json#/$defs/Note"}}}`, true},
		{"allOf referencing optional external parameter", `{"type":"object","properties":{"note":{"$ref":"https://schemas.example.com/note.json#/$defs/Note"}},"allOf":[{"$ref":"#/properties/note"}]}`, true},
		{"required parameter", `{"type":"object","properties":{"extra":{"type":"string"}},"required":["extra"]}`, true},
		{"minProperties", `{"type":"object","minProperties":1}`, true},
		{"boolean false schema", `false`, true},
		{"nullable object", `{"type":["object","null"]}`, true},
		{"object or boolean", `{"type":["object","boolean"]}`, true},
		{"object or number", `{"type":["object","number"]}`, true},
		{"object or string", `{"type":["object","string"]}`, true},
		{"object or array", `{"type":["object","array"]}`, true},
		{"optional parameter with a broken reference", `{"type":"object","properties":{"note":{"$ref":"#/$defs/Missing"}}}`, true},
		{"root defined elsewhere", `{"$ref":"https://schemas.example.com/binding.json"}`, true},
		{"cyclic reference", `{"$defs":{"Loop":{"$ref":"#/$defs/Loop"}},"$ref":"#/$defs/Loop"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, tools := range [][]Tool{
				{{Name: protocol.ToolBind, Input: json.RawMessage(tc.input)}, {Name: protocol.ToolUnbind, Input: json.RawMessage(valid)}},
				{{Name: protocol.ToolBind, Input: json.RawMessage(valid)}, {Name: protocol.ToolUnbind, Input: json.RawMessage(tc.input)}},
			} {
				if err := ValidateBinding(&Contract{Tools: tools}); (err != nil) != tc.wantErr {
					t.Fatalf("ValidateBinding = %v, want err=%t", err, tc.wantErr)
				}
			}
		})
	}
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
	put(t, app, "server.json", `{"name":"example.com/app","version":"1.0.0","description":"App"}`)
	put(t, app, "server.ts", `import { createMcpHandler, McpServer } from "@modelcontextprotocol/server";
import { toolName } from "@acme/schemas";
export default createMcpHandler(() => {
  const server = new McpServer({ name: "example.com/app", version: "1.0.0" });
  server.registerTool(toolName, {}, () => ({ content: [] }));
  return server;
});
`)
	ok(t, os.MkdirAll(filepath.Join(app, "node_modules", "@acme"), 0o755))
	ok(t, os.Symlink(filepath.Join(shared, "packages", "schemas"), filepath.Join(app, "node_modules", "@acme", "schemas")))
	err := Check(t.Context(), Consumer{Server: Path{Dir: app}}, Options{})
	if _, crashed := errors.AsType[*RunnerError](err); err == nil || crashed {
		t.Fatalf("Check with linked workspace package = %v", err)
	}
	doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{})
	if err != nil || doc.Schema == nil || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "read_linked" {
		t.Fatalf("ResolveDocument with linked workspace package and NODE_OPTIONS = %+v, %v", doc, err)
	}
}

func TestTypeScriptRunnerInsideTheApp(t *testing.T) {
	need(t, "typescript")
	app := t.TempDir()
	put(t, app, "package.json", `{"type":"module"}`)
	put(t, app, "server.json", `{"name":"example.com/app","version":"1.0.0","description":"App"}`)
	put(t, app, "server.ts", `import { createMcpHandler, McpServer } from "@modelcontextprotocol/server";
export default createMcpHandler(() => {
  const server = new McpServer({ name: "example.com/app", version: "1.0.0" });
  server.registerTool("read", {}, () => ({ content: [] }));
  return server;
});
`)
	// A deploy unpacks the runner into the app's source and runs it from there.
	deploy := func(ctx context.Context, language, toolingDir, _ string, args []string, stdout io.Writer) error {
		tooling := filepath.Join(".holon", "tooling")
		if err := os.CopyFS(filepath.Join(args[0], tooling), os.DirFS(filepath.Join(toolingDir, language))); err != nil {
			return err
		}
		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, "node", slices.Concat(RunnerCommand(language, tooling, "."), []string{"."}, args[1:])...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = args[0], stdout, &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%w: %s", err, &stderr)
		}
		return nil
	}
	doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{Run: deploy})
	if err != nil || doc.Schema == nil || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "read" {
		t.Fatalf("ResolveDocument with the runner inside the app = %+v, %v", doc, err)
	}
}
