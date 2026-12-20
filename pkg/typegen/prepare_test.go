package typegen

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var statusTool = Tool{Name: "status", Input: json.RawMessage(`{"type":"object","additionalProperties":false}`)}

func checkoutConsumer(t *testing.T, targets ...string) (Consumer, func(context.Context, string, string, []string, io.Writer) error) {
	t.Helper()
	root := t.TempDir()
	checkout, orders := filepath.Join(root, "checkout"), filepath.Join(root, "orders")
	writeProvider(t, orders, "orders", pythonProvider)
	put(t, checkout, "package.json", `{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`)
	put(t, checkout, "server.ts", "export default {};\n")
	put(t, checkout, "server.json", string(mustJSON(t, map[string]any{"name": "example.com/checkout", "version": "1.0.0", "description": "Checkout"})))
	own := listing(statusTool)
	own.Capabilities.Resources = &mcp.ResourceCapabilities{}
	own.Lists["resources/list"] = ServedList{Pages: []json.RawMessage{json.RawMessage(`{"resources":[{"uri":"checkout://cart"}]}`)}}
	results := map[string]any{
		"example.com/checkout": own,
		"example.com/orders":   listing(lookupTool),
	}
	c := Consumer{Name: "checkout", Dir: checkout, Targets: targets, Server: Path{Dir: filepath.Join(checkout, "server.ts")}, Sources: []Source{{Server: Path{Dir: orders}}}}
	return c, fakeRun(results)
}

func TestClientsAreWrittenUnderEachAppsName(t *testing.T) {
	c, extract := checkoutConsumer(t, TargetTS, TargetUI, TargetPy)
	c.Name = "till"
	for _, test := range []struct{ alias, server, page string }{{"", "till", "checkout"}, {"shop", "shop", "shop"}} {
		c.Alias = test.alias
		prepared, err := Prepare(t.Context(), []Consumer{c}, Options{Run: extract})
		must(t, err)
		stage := t.TempDir()
		for range 2 {
			must(t, prepared.WriteClients("till", stage))
		}
		for _, name := range []string{
			"generated/holon-sh/tools/" + test.server + "/index.d.mts", "generated/holon-ui/tools/" + test.page + "/index.mjs",
			"generated/holon-ui/resources/" + test.page + "/index.mjs", "holon/apps/" + test.server + "/__init__.py",
		} {
			read(t, stage, name)
		}
		for _, name := range []string{"tools/" + test.server + "/index.mjs", "resources", "events"} {
			if _, err := os.Stat(filepath.Join(stage, "generated/holon-sh", name)); err == nil {
				t.Fatalf("under alias %q wrote generated/holon-sh/%s", test.alias, name)
			}
		}
		if requires := prepared.Metadata()["till"].Requires; len(requires) != 1 {
			t.Fatalf("requires = %v", requires)
		}
		put(t, stage, "generated/holon-sh/notes.ts", "mine")
		if err := prepared.WriteClients("till", stage); err == nil || read(t, stage, "generated/holon-sh/notes.ts") != "mine" {
			t.Fatalf("wrote over a file that is not generated: %v", err)
		}
	}
}

func TestPrepareRefusesNamesItCannotGenerate(t *testing.T) {
	event := &Contract{Events: []Event{{Name: "order.shipped", Input: json.RawMessage(`{"type":"object"}`), Payload: json.RawMessage(`{}`)}}}
	for _, test := range []struct {
		name, target string
		aliases      []string
		want         string
	}{
		{"events and tools in one Python package", TargetPy, []string{"orders", "orders-events"}, "the events of alias orders and the tools of alias orders-events both become holon/apps/orders_events; write ALIAS= for one of them"},
		{"a class Python cannot have", TargetPy, []string{"none"}, "choose another name"},
		{"two aliases in one Go package", TargetGo, []string{"my-orders", "myorders"}, "the tools of alias my-orders and the tools of alias myorders both become holon/myorders; write ALIAS= for one of them"},
		{"a dependency under the own server's name", TargetTS, []string{"app"}, "the own server and a dependency both become apps.app; write ALIAS= for one of them"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := Consumer{Name: "app", Dir: t.TempDir(), Targets: []string{test.target}, ServerUnread: true}
			for _, alias := range test.aliases {
				c.Sources = append(c.Sources, Source{Alias: alias, Server: document(t, &Metadata{Identity: Identity{Name: alias, Version: "1"}, Schema: event})})
			}
			_, err := Prepare(t.Context(), []Consumer{c}, Options{})
			assertErr(t, err, test.want)
		})
	}
}

// A consumer without a server.json or a server of its own announces the identity its project
// manifest gives it, read for the first of its targets whose manifest names the project.
func TestConsumersAnnounceTheirManifestIdentity(t *testing.T) {
	const node = `{"name":"@example/checkout","version":"1.2.3","dependencies":{"holon-sh":"*"}}`
	const python = "[build-system]\nrequires = ['hatchling']\n\n[project]\nname = 'checkout'\nversion = \"2.0\" # released\ndependencies = [\n  \"holon-sh\",\n]\n\n[project.urls]\nname = \"https://example.com\"\n"
	for _, test := range []struct {
		name    string
		files   map[string]string
		targets []string
		want    Identity
	}{
		{"package.json", map[string]string{"package.json": node}, []string{TargetTS}, Identity{Name: "@example/checkout", Version: "1.2.3"}},
		{"pyproject.toml", map[string]string{"pyproject.toml": python}, []string{TargetPy}, Identity{Name: "checkout", Version: "2.0"}},
		{"go.mod", map[string]string{"go.mod": "module example.com/checkout\n\ngo 1.27\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n"}, []string{TargetGo}, Identity{Name: "example.com/checkout", Version: "0.0.0"}},
		{"only manifests of declared slots", map[string]string{"package.json": `{"name":"frontend"}`, "pyproject.toml": python}, []string{TargetPy}, Identity{Name: "checkout", Version: "2.0"}},
		{"server.json first", map[string]string{"package.json": node, "server.json": `{"name":"example.com/checkout","version":"3.0.0","description":"Checkout"}`}, []string{TargetTS}, Identity{Name: "example.com/checkout", Version: "3.0.0"}},
		{"an unnamed project", map[string]string{"package.json": `{"private":true}`}, []string{TargetTS}, Identity{Name: "app", Version: "0.0.0"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			testfiles.Write(t, dir, test.files)
			c := Consumer{Name: "app", Dir: dir, Targets: test.targets, Sources: []Source{{Server: document(t, ordersMetadata())}}}
			prepared, err := Prepare(t.Context(), []Consumer{c}, Options{})
			must(t, err)
			if got := prepared.Metadata()["app"].Identity; got != test.want {
				t.Fatalf("identity = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestPrepareRejectsWhatItCannotResolve(t *testing.T) {
	root := t.TempDir()
	app := filepath.Join(root, "app")
	put(t, app, "package.json", `{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`)
	writeProvider(t, filepath.Join(root, "orders"), "orders", pythonProvider)
	writeProvider(t, filepath.Join(root, "orders-copy"), "orders", pythonProvider)
	writeProvider(t, filepath.Join(root, "broken"), "broken", pythonProvider)
	writeProvider(t, filepath.Join(root, "odd"), "odd", pythonProvider)
	put(t, filepath.Join(root, "odd"), "server.json", `{"name":"example.com/---","version":"1.0.0","description":"Odd"}`)
	put(t, filepath.Join(root, "nameless"), "server.py", pythonProvider)
	put(t, filepath.Join(root, "go"), "server.go", "package main\n")
	results := map[string]any{
		"example.com/orders": listing(lookupTool),
		"example.com/broken": &RunnerError{Status: 2, Stderr: "tools are registered dynamically"},
		"example.com/---":    listing(lookupTool),
		"":                   Served{ServerInfo: json.RawMessage(`{"name":"provider"}`)},
	}
	source := func(name string) Source { return Source{Server: Path{Dir: filepath.Join(root, name)}} }
	orders := source("orders")
	for _, test := range []struct {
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
		t.Run(test.name, func(t *testing.T) {
			_, err := Prepare(t.Context(), []Consumer{{Name: "app", Dir: app, Targets: []string{TargetTS}, Server: test.server, Sources: test.sources}}, Options{Run: fakeRun(results)})
			assertErr(t, err, test.want)
		})
	}
}

func TestGenerateKeepsFilesItDidNotWrite(t *testing.T) {
	const mine, generated = "mine\n", " Code generated by flong. DO NOT EDIT.\n"
	for _, test := range []struct {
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
		testfiles.Write(t, dir, map[string]string{"package.json": "{}", ".venv/bin/python": "", test.name: test.text})
		writeProvider(t, dir, "orders", pythonProvider)
		runtimePackage(t, dir, "holon-sh")
		if test.link != "" {
			must(t, errors.Join(os.MkdirAll(filepath.Join(dir, filepath.Dir(test.link)), 0o755), os.Symlink(filepath.Join(dir, test.to), filepath.Join(dir, test.link))))
		}
		listings := 0
		options := Options{Run: func(ctx context.Context, language, tooling string, args []string, stdout io.Writer) error {
			listings++
			return fakeRun(map[string]any{"example.com/orders": listing(lookupTool)})(ctx, language, tooling, args, stdout)
		}}
		err := Generate(t.Context(), []Consumer{{Name: "orders", Dir: dir, Server: Path{Dir: dir}, Targets: []string{test.target}}}, options)
		if test.kept && (err == nil || listings != 0 || read(t, dir, test.name) != test.text) || !test.kept && err != nil {
			t.Errorf("%+v: %v after %d listings", test, err, listings)
		}
	}
}

// committedContract writes metadata as holon types generate --contract prints it.
func committedContract(t *testing.T, dir string, metadata *Metadata) {
	t.Helper()
	data, err := json.MarshalIndent(metadata, "", "  ")
	must(t, err)
	put(t, dir, ContractFile, string(data)+"\n")
}

func TestACommittedContractStandsInForMissingDependencies(t *testing.T) {
	need(t, "typescript")
	orders := t.TempDir()
	put(t, orders, "server.ts", `import { McpServer, createMcpHandler } from "@modelcontextprotocol/server";
import Database from "better-sqlite3";
export const driver = Database;
export default createMcpHandler(() => new McpServer({ name: "orders", version: "1" }));`)
	put(t, orders, "server.json", `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`)
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, Options{}); err == nil {
		t.Fatal("resolved without the package or a committed contract")
	}
	committedContract(t, orders, ordersMetadata())
	contract, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, Options{})
	if err != nil || len(contract.Schema.Tools) != 1 || contract.Schema.Tools[0].Name != "lookup" {
		t.Fatalf("committed contract = %+v, %v", contract, err)
	}
	other := ordersMetadata()
	other.Identity.Version = "2.0.0"
	committedContract(t, orders, other)
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, Options{}); err == nil {
		t.Fatal("accepted a committed contract for another version")
	}
}

func TestACommittedContractThatDiffersFromTheServerIsStale(t *testing.T) {
	root := t.TempDir()
	orders, app := filepath.Join(root, "orders"), filepath.Join(root, "app")
	writeProvider(t, orders, "orders", pythonProvider)
	put(t, app, "package.json", "{}")
	c := Consumer{Name: "app", Dir: app, Targets: []string{TargetTS}, Sources: []Source{{Server: Path{Dir: orders}}}}
	options := Options{Run: fakeRun(map[string]any{"example.com/orders": listing(ordersMetadata().Schema.Tools...)})}
	committedContract(t, orders, ordersMetadata())
	if _, err := Prepare(t.Context(), []Consumer{c}, options); err != nil {
		t.Fatalf("matching committed contract: %v", err)
	}
	for _, tools := range [][]Tool{{}, {lookupTool, statusTool}} {
		stale := ordersMetadata()
		stale.Schema.Tools = tools
		committedContract(t, orders, stale)
		if _, err := Prepare(t.Context(), []Consumer{c}, options); err == nil {
			t.Fatal("accepted a stale committed contract")
		}
	}
	// Printing the contract regenerates the file, so it answers what the server does.
	if contract, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, options); err != nil || contract.Schema.Tools[0].Name != "lookup" {
		t.Fatalf("printed contract = %+v, %v", contract, err)
	}
}

// A runner prints each list's pages or the error listing it. The contract takes the lists the server
// declares, page by page and sorted, and a declared list that failed fails it.
func TestARunnersAnswersMakeTheContract(t *testing.T) {
	orders := t.TempDir()
	writeProvider(t, orders, "orders", pythonProvider)
	answers := listing(Tool{Name: "read", Input: json.RawMessage(`{"type":"object"}`)}, lookupTool)
	answers.Lists["resources/list"] = ServedList{Error: "Method not found"}
	answers.Lists["events/list"] = ServedList{Error: "events are broken"}
	answers.Capabilities.AddExtension(eventsExtension, nil)
	options := Options{Run: fakeRun(map[string]any{"example.com/orders": answers})}
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, options); err == nil {
		t.Fatal("accepted a declared list that failed")
	}
	delete(answers.Capabilities.Extensions, eventsExtension)
	document, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, options)
	if err != nil || len(document.Schema.Tools) != 2 || document.Schema.Tools[0].Name != "lookup" || document.Schema.Resources != nil {
		t.Fatalf("contract = %+v, %v", document, err)
	}
}

func TestAServerThatDoesNotAnswerIsStopped(t *testing.T) {
	need(t, "python")
	limit := serverTimeout
	serverTimeout = time.Second
	t.Cleanup(func() { serverTimeout = limit })
	orders := t.TempDir()
	writeProvider(t, orders, "orders", "while True:\n    pass\n")
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, Options{}); err == nil {
		t.Fatal("resolved a server that never answers")
	}
}

func TestAServedSourceAnswersForItself(t *testing.T) {
	answers := listing(Tool{Name: "read", Input: json.RawMessage(`{"type":"object"}`)})
	answers.ServerInfo = json.RawMessage(`{"name":"example.com/live","version":"99","description":"live"}`)
	for _, test := range []struct {
		name, descriptor string
		want             Identity
	}{
		{"the running server names a source without a server.json", "", Identity{Name: "example.com/live", Version: "99"}},
		{"a server.json keeps naming its source", `{"name":"example.com/orders","version":"1.0.0","description":"orders"}`, Identity{Name: "example.com/orders", Version: "1.0.0"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			orders := t.TempDir()
			put(t, orders, "server.py", pythonProvider)
			if test.descriptor != "" {
				put(t, orders, "server.json", test.descriptor)
			}
			options := Options{Run: func(context.Context, string, string, []string, io.Writer) error {
				return errors.New("ran the server")
			}}
			document, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders, Served: &answers}}, options)
			if err != nil || document.Identity != test.want || len(document.Schema.Tools) != 1 || document.Schema.Tools[0].Name != "read" {
				t.Fatalf("contract = %+v, %v", document, err)
			}
		})
	}
}

func TestASourceThatLinksOutsideItselfIsRefused(t *testing.T) {
	orders, outside := t.TempDir(), t.TempDir()
	writeProvider(t, orders, "orders", pythonProvider)
	put(t, outside, "hosts", "")
	must(t, os.Symlink(filepath.Join(outside, "hosts"), filepath.Join(orders, "hosts")))
	source := Path{Dir: orders, Served: &Served{ServerInfo: json.RawMessage(`{"name":"example.com/orders","version":"1.0.0"}`)}}
	if _, err := ResolveDocument(t.Context(), Source{Server: source}, Options{}); err == nil {
		t.Fatal("ResolveDocument accepted a link out of the source")
	}
	if err := Generate(t.Context(), []Consumer{{Name: "orders", Dir: orders, Server: source}}, Options{}); err == nil {
		t.Fatal("Generate accepted a link out of the source")
	}
}

func TestParseDocumentAndLocalDependencies(t *testing.T) {
	const object, pinned = `{"type":"object"}`, `"identity":{"name":"a","version":"1"}`
	schema := func(lists string) string { return `{` + pinned + `,"schema":{` + lists + `}}` }
	requires := func(alias, digest string) string { return `{` + pinned + `,"requires":{"` + alias + `":"` + digest + `"}}` }
	tool := `{"name":"get","inputSchema":` + object + `}`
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
		{"an unnamed dependency", requires("", "sha256:"+strings.Repeat("a", 64)), false},
		{"a dependency by tag", requires("orders", "orders:latest"), false},
		{"a dependency by another digest", requires("orders", "sha512:"+strings.Repeat("a", 128)), false},
		{"a tool whose input is not an object", schema(`"tools":[{"name":"get","inputSchema":{"type":"string"}}]`), false},
		{"a tool twice", schema(`"tools":[` + tool + `,` + tool + `]`), false},
		{"a resource without a schema", schema(`"resources":[{"uri":"orders://a"}]`), false},
	} {
		if document, err := ParseDocument([]byte(test.document)); (err == nil) != test.valid {
			t.Errorf("%s: %v", test.name, err)
		} else if err == nil && string(document.Data) != test.document {
			t.Errorf("%s: kept %s", test.name, document.Data)
		}
	}
	checkout, extract := checkoutConsumer(t, TargetPy)
	path := checkout.Sources[0].Server.(Path)
	orders := Consumer{Name: "orders", Dir: path.Dir, Server: path, Targets: []string{TargetPy}, Sources: []Source{{Alias: "inventory", Server: document(t, ordersMetadata())}}}
	prepared, err := Prepare(t.Context(), []Consumer{checkout, orders}, Options{Run: extract})
	must(t, err)
	reference := prepared.Metadata()["checkout"].Requires["orders"]
	doc := prepared.Documents()[reference]
	if doc == nil || len(doc.Requires) != 1 || doc.Requires["inventory"] == "" {
		t.Fatalf("provider's own dependencies lost: %+v", doc)
	}
	if own, err := NewDocument(prepared.Metadata()["orders"]); err != nil || own.Digest != reference {
		t.Fatalf("consumer did not pin provider's published document: %v", err)
	}
	orders.Sources = []Source{{Server: Path{Dir: checkout.Dir}}}
	if _, err := Prepare(t.Context(), []Consumer{checkout, orders}, Options{Run: extract}); err == nil {
		t.Fatal("Prepare accepted a cyclic document graph")
	}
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
			Tools:     tools,
			Resources: []Resource{{URI: "orders://a", Output: json.RawMessage(resource)}},
			Events:    []Event{{Name: "paid", Input: json.RawMessage(input), Payload: json.RawMessage(payload)}},
		}}
	}
	get := func(input, output string) Tool { return Tool{"get", json.RawMessage(input), json.RawMessage(output)} }
	list := Tool{Name: "list", Input: json.RawMessage(order)}
	typed, added := Tool{"list", list.Input, list.Input}, Tool{"new", list.Input, list.Input}
	tools := []Tool{get(order, order), list}
	expected := contract(tools, order, order, order)
	for _, test := range []struct {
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
		if changes := Changes(expected, test.published); !slices.Equal(changes, test.want) {
			t.Errorf("%s: %q, want %q", test.name, changes, test.want)
		}
	}
	if changes := Changes(&Metadata{Identity: expected.Identity}, expected); !slices.Equal(changes, []string{"no expected contract"}) {
		t.Errorf("no expected contract: %q", changes)
	}
}

func TestCheck(t *testing.T) {
	const get, run = `{"name":"get","inputSchema":{"type":"object"}}`, `{"name":"run","inputSchema":{"type":"object"}}`
	for _, test := range []struct {
		name    string
		pages   []string
		rules   map[string]protocol.AccessRule
		refused bool
	}{
		{"rules for listed tools", []string{get, run}, map[string]protocol.AccessRule{"get": {}, "run": {}}, false},
		{"rule for an unlisted tool", []string{get}, map[string]protocol.AccessRule{"remove": {}}, true},
		{"listed twice", []string{get, get}, nil, true},
		{"invalid", []string{`{"name":"get","inputSchema":{"type":"string"}}`}, nil, true},
		{"undecodable", []string{`{"name":5}`}, nil, true},
	} {
		var pages []json.RawMessage
		for _, page := range test.pages {
			pages = append(pages, json.RawMessage(`{"tools":[`+page+`]}`))
		}
		if _, err := (&Served{Lists: map[string]ServedList{"tools/list": {Pages: pages}}}).Check(test.rules); (err != nil) != test.refused {
			t.Errorf("%s: Check = %v, want refused %t", test.name, err, test.refused)
		}
	}
}
