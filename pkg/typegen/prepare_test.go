package typegen

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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
	c := Consumer{Name: "checkout", Dir: checkout, Targets: targets, Server: Path{Dir: filepath.Join(checkout, "server.ts")}, Sources: []Source{{Server: Path{Dir: orders}}}}
	return c, fakeRun(map[string]any{"example.com/checkout": own, "example.com/orders": listing(lookupTool)})
}

func committedContract(t *testing.T, dir string, metadata *Metadata) {
	t.Helper()
	data, err := json.MarshalIndent(metadata, "", "  ")
	noErr(t, err)
	put(t, dir, ContractFile, string(data)+"\n")
}

func TestClientsAreWrittenUnderEachAppsName(t *testing.T) {
	c, extract := checkoutConsumer(t, TargetTS, TargetUI, TargetPy)
	c.Name = "till"
	for _, test := range []struct{ alias, server, page string }{{"", "till", "checkout"}, {"shop", "shop", "shop"}} {
		c.Alias = test.alias
		prepared, err := Prepare(t.Context(), []Consumer{c}, Options{Run: extract})
		noErr(t, err)
		stage := t.TempDir()
		for range 2 {
			noErr(t, prepared.WriteClients("till", stage))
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
	}
}

func TestPrepareRefusesNamesItCannotGenerate(t *testing.T) {
	event := &Contract{Events: []Event{{Name: "order.shipped", Input: json.RawMessage(`{"type":"object"}`), Payload: json.RawMessage(`{}`)}}}
	for _, test := range []struct {
		name, target, want string
		aliases            []string
	}{
		{"events and tools in one Python package", TargetPy, "the events of alias orders and the tools of alias orders-events both become holon/apps/orders_events; write ALIAS= for one of them", []string{"orders", "orders-events"}},
		{"two aliases in one Go package", TargetGo, "the tools of alias my-orders and the tools of alias myorders both become holon/myorders; write ALIAS= for one of them", []string{"my-orders", "myorders"}},
		{"a dependency under the own server's name", TargetTS, "the own server and a dependency both become apps.app; write ALIAS= for one of them", []string{"app"}},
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
		{"go.mod", map[string]string{"go.mod": "module example.com/checkout\n\ngo 1.27\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n"}, []string{TargetGo}, Identity{Name: "example.com/checkout", Version: "0.0.0"}},
		{"only manifests of declared slots", map[string]string{"package.json": `{"name":"frontend"}`, "pyproject.toml": python}, []string{TargetPy}, Identity{Name: "checkout", Version: "2.0"}},
		{"server.json first", map[string]string{"package.json": node, "server.json": `{"name":"example.com/checkout","version":"3.0.0","description":"Checkout"}`}, []string{TargetTS}, Identity{Name: "example.com/checkout", Version: "3.0.0"}},
		{"an unnamed project", map[string]string{"package.json": `{"private":true}`}, []string{TargetTS}, Identity{Name: "app", Version: "0.0.0"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			testfiles.Write(t, dir, test.files)
			prepared, err := Prepare(t.Context(), []Consumer{{Name: "app", Dir: dir, Targets: test.targets, Sources: []Source{{Server: document(t, ordersMetadata())}}}}, Options{})
			noErr(t, err)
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
	for _, name := range []string{"orders", "orders-copy", "broken", "odd"} {
		writeProvider(t, filepath.Join(root, name), map[string]string{"orders-copy": "orders"}[name]+map[string]string{"orders": "orders", "broken": "broken", "odd": "odd"}[name], pythonProvider)
	}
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
			if err := errors.Join(os.MkdirAll(filepath.Join(dir, filepath.Dir(test.link)), 0o755), os.Symlink(filepath.Join(dir, test.to), filepath.Join(dir, test.link))); err != nil {
				t.Fatal(err)
			}
		}
		err := Generate(t.Context(), []Consumer{{Name: "orders", Dir: dir, Server: Path{Dir: dir}, Targets: []string{test.target}}}, Options{Run: fakeRun(map[string]any{"example.com/orders": listing(lookupTool)})})
		if test.kept && (err == nil || read(t, dir, test.name) != test.text) || !test.kept && err != nil {
			t.Errorf("%+v: %v", test, err)
		}
	}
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
	if contract, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, Options{}); err != nil || len(contract.Schema.Tools) != 1 || contract.Schema.Tools[0].Name != "lookup" {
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
	_, err := Prepare(t.Context(), []Consumer{c}, options)
	noErr(t, err)
	for _, tools := range [][]Tool{{}, {lookupTool, statusTool}} {
		stale := ordersMetadata()
		stale.Schema.Tools = tools
		committedContract(t, orders, stale)
		if _, err := Prepare(t.Context(), []Consumer{c}, options); err == nil {
			t.Fatal("accepted a stale committed contract")
		}
	}
	if contract, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, options); err != nil || contract.Schema.Tools[0].Name != "lookup" {
		t.Fatalf("printed contract = %+v, %v", contract, err)
	}
}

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
	doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, options)
	noErr(t, err)
	if len(doc.Schema.Tools) != 2 || doc.Schema.Tools[0].Name != "lookup" || doc.Schema.Resources != nil {
		t.Fatalf("contract = %+v", doc)
	}
}

func TestAServedSourceAnswersForItself(t *testing.T) {
	answers := listing(Tool{Name: "read", Input: json.RawMessage(`{"type":"object"}`)})
	answers.ServerInfo = json.RawMessage(`{"name":"example.com/live","version":"99","description":"live"}`)
	for _, test := range []struct {
		name, descriptor string
		want             Identity
	}{
		{"without server.json", "", Identity{Name: "example.com/live", Version: "99"}},
		{"with server.json", `{"name":"example.com/orders","version":"1.0.0","description":"orders"}`, Identity{Name: "example.com/orders", Version: "1.0.0"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			orders := t.TempDir()
			put(t, orders, "server.py", pythonProvider)
			if test.descriptor != "" {
				put(t, orders, "server.json", test.descriptor)
			}
			doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders, Served: &answers}}, Options{Run: func(context.Context, string, string, []string, io.Writer) error { return errors.New("ran") }})
			noErr(t, err)
			if doc.Identity != test.want || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "read" {
				t.Fatalf("contract = %+v", doc)
			}
		})
	}
}

func TestASourceThatLinksOutsideItselfIsRefused(t *testing.T) {
	orders, outside := t.TempDir(), t.TempDir()
	writeProvider(t, orders, "orders", pythonProvider)
	put(t, outside, "hosts", "")
	if err := os.Symlink(filepath.Join(outside, "hosts"), filepath.Join(orders, "hosts")); err != nil {
		t.Fatal(err)
	}
	source := Path{Dir: orders, Served: &Served{ServerInfo: json.RawMessage(`{"name":"example.com/orders","version":"1.0.0"}`)}}
	if _, err := ResolveDocument(t.Context(), Source{Server: source}, Options{}); err == nil {
		t.Fatal("ResolveDocument accepted a link out of the source")
	}
	if err := Generate(t.Context(), []Consumer{{Name: "orders", Dir: orders, Server: source}}, Options{}); err == nil {
		t.Fatal("Generate accepted a link out of the source")
	}
}

func TestParseDocumentAndLocalGraph(t *testing.T) {
	const object, pinned = `{"type":"object"}`, `"identity":{"name":"a","version":"1"}`
	schema := func(lists string) string { return `{` + pinned + `,"schema":{` + lists + `}}` }
	requires := func(alias, d string) string { return `{` + pinned + `,"requires":{"` + alias + `":"` + d + `"}}` }
	tool := `{"name":"get","inputSchema":` + object + `}`
	for _, test := range []struct {
		name, doc string
		valid     bool
	}{
		{"identity alone", `{` + pinned + `}`, true},
		{"dependency", requires("orders", "sha256:"+strings.Repeat("a", 64)), true},
		{"shared name", schema(`"tools":[` + tool + `],"resources":[{"uri":"get","outputSchema":{}}],"events":[{"name":"get","inputSchema":` + object + `,"payloadSchema":{}}]`), true},
		{"no name", `{"identity":{"name":"","version":"1"}}`, false},
		{"no version", `{"identity":{"name":"a"}}`, false},
		{"unknown member", `{` + pinned + `,"extra":1}`, false},
		{"unnamed dep", requires("", "sha256:"+strings.Repeat("a", 64)), false},
		{"dep by tag", requires("orders", "orders:latest"), false},
		{"dep by sha512", requires("orders", "sha512:"+strings.Repeat("a", 128)), false},
		{"non-object input", schema(`"tools":[{"name":"get","inputSchema":{"type":"string"}}]`), false},
		{"duplicate tool", schema(`"tools":[` + tool + `,` + tool + `]`), false},
		{"resource without schema", schema(`"resources":[{"uri":"orders://a"}]`), false},
	} {
		if doc, err := ParseDocument([]byte(test.doc)); (err == nil) != test.valid {
			t.Errorf("%s: %v", test.name, err)
		} else if err == nil && string(doc.Data) != test.doc {
			t.Errorf("%s: kept %s", test.name, doc.Data)
		}
	}
	checkout, extract := checkoutConsumer(t, TargetPy)
	path := checkout.Sources[0].Server.(Path)
	orders := Consumer{Name: "orders", Dir: path.Dir, Server: path, Targets: []string{TargetPy}, Sources: []Source{{Alias: "inventory", Server: document(t, ordersMetadata())}}}
	prepared, err := Prepare(t.Context(), []Consumer{checkout, orders}, Options{Run: extract})
	noErr(t, err)
	ref := prepared.Metadata()["checkout"].Requires["orders"]
	doc := prepared.Documents()[ref]
	if doc == nil || len(doc.Requires) != 1 || doc.Requires["inventory"] == "" {
		t.Fatalf("provider's own dependencies lost: %+v", doc)
	}
	if own, err := NewDocument(prepared.Metadata()["orders"]); err != nil || own.Digest != ref {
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
			Tools: tools, Resources: []Resource{{URI: "orders://a", Output: json.RawMessage(resource)}},
			Events: []Event{{Name: "paid", Input: json.RawMessage(input), Payload: json.RawMessage(payload)}},
		}}
	}
	get := func(in, out string) Tool { return Tool{"get", json.RawMessage(in), json.RawMessage(out)} }
	list := Tool{Name: "list", Input: json.RawMessage(order)}
	tools := []Tool{get(order, order), list}
	expected := contract(tools, order, order, order)
	for _, test := range []struct {
		name      string
		published *Metadata
		want      []string
	}{
		{"annotations and order", contract([]Tool{list, get(annotated, annotated)}, annotated, annotated, annotated), nil},
		{"a tool more", contract(append(tools, Tool{"new", list.Input, list.Input}), order, order, order), nil},
		{"everything gone", &Metadata{Identity: expected.Identity, Schema: &Contract{}}, []string{"tool get removed", "tool list removed", "resource orders://a removed", "event paid removed"}},
		{"number precision", contract([]Tool{get(rounded, order), list}, order, order, order), []string{"tool get input changed"}},
		{"property named title", contract([]Tool{get(order, named), list}, order, order, order), []string{"tool get output changed"}},
		{"const named title", contract([]Tool{get(order, untitled), list}, order, order, order), []string{"tool get output changed"}},
		{"input and output", contract([]Tool{get(named, named), list}, order, order, order), []string{"tool get input changed"}},
		{"output added", contract([]Tool{get(order, order), Tool{"list", list.Input, list.Input}}, order, order, order), []string{"tool list output changed"}},
		{"resource changed", contract(tools, named, order, order), []string{"resource orders://a contents changed"}},
		{"event input changed", contract(tools, order, named, order), []string{"event paid arguments changed"}},
		{"event payload changed", contract(tools, order, order, named), []string{"event paid data changed"}},
		{"another version", &Metadata{Identity: Identity{"a", "2"}, Schema: expected.Schema}, []string{"identity a@1 expected, a@2 published"}},
		{"no contract", &Metadata{Identity: expected.Identity}, []string{"no published contract"}},
		{"nothing", nil, []string{"no published contract"}},
	} {
		if got := Changes(expected, test.published); !slices.Equal(got, test.want) {
			t.Errorf("%s: %q, want %q", test.name, got, test.want)
		}
	}
	if got := Changes(&Metadata{Identity: expected.Identity}, expected); !slices.Equal(got, []string{"no expected contract"}) {
		t.Errorf("no expected contract: %q", got)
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
		{"rules for listed tools", []string{"[" + get + "]", "[" + run + "]", "null"}, map[string]protocol.AccessRule{"get": {}, "run": {}}, false},
		{"rule for unlisted", []string{"[" + get + "]"}, map[string]protocol.AccessRule{"remove": {}}, true},
		{"listed twice", []string{"[" + get + "]", "[" + get + "]"}, nil, true},
		{"invalid", []string{`[{"name":"get","inputSchema":{"type":"string"}}]`}, nil, true},
		{"undecodable", []string{`[{"name":5}]`}, nil, true},
	} {
		var pages []json.RawMessage
		for _, page := range test.pages {
			pages = append(pages, json.RawMessage(`{"tools":`+page+`}`))
		}
		if _, err := (&Served{Lists: map[string]ServedList{"tools/list": {Pages: pages}}}).Check(test.rules); (err != nil) != test.refused {
			t.Errorf("%s: Check = %v, want refused %t", test.name, err, test.refused)
		}
	}
}

func TestSourcesAndTargets(t *testing.T) {
	t.Run("server sources", func(t *testing.T) {
		need(t, "python")
		root := t.TempDir()
		writeProvider(t, filepath.Join(root, "nested"), "orders", pythonProvider)
		if err := errors.Join(os.Mkdir(filepath.Join(root, "nested/src"), 0o755), os.Rename(filepath.Join(root, "nested/server.py"), filepath.Join(root, "nested/src/server.py"))); err != nil {
			t.Fatal(err)
		}
		writeProvider(t, filepath.Join(root, "both"), "both", pythonProvider)
		put(t, root, "both/server.ts", "export default {};\n")
		put(t, root, "none/package.json", "{}")
		put(t, root, "nested/src/main.py", pythonProvider)
		for _, p := range []string{"nested/src/server.py", "both", "none", "nested/src/main.py", "missing"} {
			doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: filepath.Join(root, p)}}, Options{})
			if p != "nested/src/server.py" {
				if err == nil {
					t.Errorf("%s: resolved invalid path", p)
				}
			} else if err != nil || doc.Schema == nil || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "read" {
				t.Errorf("%s: contract = %+v, %v", p, doc, err)
			}
		}
	})
	t.Run("declared targets", func(t *testing.T) {
		for _, test := range []struct {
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
			dir := t.TempDir()
			testfiles.Write(t, dir, test.files)
			if got, err := DeclaredTargets(dir); !slices.Equal(got, test.want) || err != nil {
				t.Errorf("%s: targets = %v, %v; want %v", test.name, got, err, test.want)
			}
		}
		dir := t.TempDir()
		put(t, dir, "pyproject.toml", "[project\n")
		if _, err := DeclaredTargets(dir); err == nil {
			t.Fatal("accepted malformed pyproject.toml")
		}
	})
	t.Run("AddPackageMember", func(t *testing.T) {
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
	})
	t.Run("ParseSource", func(t *testing.T) {
		cwd, _ := os.Getwd()
		for _, test := range []struct {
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
			if got, err := ParseSource(test.arg); err != nil || !reflect.DeepEqual(got, test.want) {
				t.Errorf("ParseSource(%q) = %+v, %v; want %+v", test.arg, got, err, test.want)
			}
		}
		for _, arg := range []string{"orders=", "https://registry.example/v0/servers/example.com%2Forders/versions/latest", "https://user:secret@x.example/mcp"} {
			if _, err := ParseSource(arg); err == nil {
				t.Errorf("ParseSource(%q) accepted invalid source", arg)
			}
		}
	})
	t.Run("Requires and AppConsumer", func(t *testing.T) {
		const desc, meta = `{"name":"example.com/checkout","version":"1.0.0","description":"Checkout"`, `,"_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":`
		for _, test := range []struct {
			name, data string
			want       map[string]Source
		}{
			{"valid", desc + meta + `{"requires":{"orders":{"name":"example.com/orders","version":"1.0.0"},"docs":{"name":"example.com/documentation","version":"4.4.4","registry":"https://registry.example"},"chat":{"url":"https://mcp.example/mcp"}}}}}}`, map[string]Source{
				"chat":   {Alias: "chat", Server: Endpoint("https://mcp.example/mcp")},
				"docs":   {Alias: "docs", Server: Registry{Name: "example.com/documentation", Version: "4.4.4", Registry: "https://registry.example"}},
				"orders": {Alias: "orders", Server: Registry{Name: "example.com/orders", Version: "1.0.0"}},
			}},
			{"invalid descriptor", `{"name":"checkout","version":"1.0.0","description":"Checkout"}`, nil},
			{"invalid alias", desc + meta + `{"requires":{"Orders":{"name":"example.com/orders","version":"1.0.0"}}}}}}`, nil},
			{"unknown member", desc + meta + `{"requires":{"docs":{"url":"https://mcp.example/mcp","header":[]}}}}}}`, nil},
			{"url with version", desc + meta + `{"requires":{"docs":{"url":"https://mcp.example/mcp","version":"1.0.0"}}}}}}`, nil},
		} {
			root := t.TempDir()
			put(t, root, "server.json", test.data)
			requires, err := Requires(root)
			if test.want == nil {
				if err == nil {
					t.Errorf("%s: accepted %s", test.name, test.data)
				}
				continue
			}
			got := map[string]Source{}
			for alias, req := range requires {
				got[alias], err = RequiredSource(alias, req, Path{})
				noErr(t, err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Errorf("%s: got %#v, want %#v", test.name, got, test.want)
			}
		}
		if _, err := RequiredSource("docs", mcpregistry.Requirement{}, Path{}); err == nil {
			t.Fatal("accepted empty requirement")
		}
		const node = `import { McpServer } from "@modelcontextprotocol/server";`
		for _, test := range []struct {
			name  string
			files map[string]string
			want  string
			fails bool
		}{
			{"nested MCP server", map[string]string{"server.js": "export default {};", "src/page.ts": node, "server/server.ts": node}, "server", false},
			{"binary named server", map[string]string{"server": ""}, "", false},
			{"two servers", map[string]string{"server.py": pythonProvider, "server/server.py": pythonProvider}, "", true},
		} {
			dir := t.TempDir()
			testfiles.Write(t, dir, test.files)
			c, err := AppConsumer("app", dir)
			if (err != nil) != test.fails {
				t.Errorf("%s: err = %v, want failure %t", test.name, err, test.fails)
			}
			var got string
			if c != nil {
				got, _ = filepath.Rel(dir, c.Server.Dir)
			}
			if got != test.want {
				t.Errorf("%s: own server = %q, want %q", test.name, got, test.want)
			}
		}
	})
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
			if err := os.Chmod(filepath.Join(bin, cmd), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	c, extract := checkoutConsumer(t, TargetTS)
	python, page, elsewhere := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{python, page, elsewhere} {
		put(t, dir, "pyproject.toml", "[project]\nname = \"app\"\nversion = \"1\"\nrequires-python = \">=3.12\"\ndependencies = [\"holon-sh\"]\n")
		put(t, dir, "uv.lock", "version = 1\nrequires-python = \">=3.12\"\n")
	}
	put(t, page, "package.json", `{"packageManager":"pnpm@11.25.0","dependencies":{"holon-ui":"^0.0.1"}}`)
	put(t, page, ".venv/.gitignore", "*")
	if err := errors.Join(os.MkdirAll(filepath.Join(page, ".venv", "bin"), 0o755), os.Symlink("/usr/bin/env", filepath.Join(page, ".venv", "bin", "python"))); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		installed string
		commands  []string
		consumer  Consumer
	}{
		{"node_modules/holon-sh/package.json", []string{"npm"}, c},
		{".venv/bin/python", []string{"uv"}, Consumer{Name: "app", Dir: python, Targets: []string{TargetPy}}},
		{"node_modules/holon-ui/package.json", []string{"uv", "pnpm"}, Consumer{Name: "page", Dir: page, Targets: []string{TargetUI}}},
	} {
		stand(test.commands, "mkdir -p "+filepath.Dir(test.installed), "touch "+test.installed)
		var out bytes.Buffer
		if err := Generate(t.Context(), []Consumer{test.consumer}, Options{Stdout: &out, Stderr: &out, Run: extract}); err != nil {
			t.Fatalf("%s: generate: %v\n%s", test.installed, err, &out)
		}
		if _, err := os.Stat(filepath.Join(test.consumer.Dir, test.installed)); err != nil {
			t.Fatalf("%s was not installed: %v", test.installed, err)
		}
		stand(test.commands, "exit 17", "exit 17")
		if err := Generate(t.Context(), []Consumer{test.consumer}, Options{Run: extract}); err != nil {
			t.Fatalf("%s: installed runtime was reinstalled: %v", test.installed, err)
		}
	}
	stand([]string{"uv"}, "", "")
	if err := Generate(t.Context(), []Consumer{{Name: "app", Dir: elsewhere, Targets: []string{TargetPy}}}, Options{Run: extract}); err != nil {
		t.Fatalf("an environment kept outside the project: %v", err)
	}
}
