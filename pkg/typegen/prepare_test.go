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
		if err != nil {
			t.Fatal(err)
		}
		stage := t.TempDir()
		for range 2 {
			if err := prepared.WriteClients("till", stage); err != nil {
				t.Fatal(err)
			}
		}
		var written []string
		for _, target := range c.Targets {
			files, err := readSlot(stage, target)
			if err != nil {
				t.Fatal(err)
			}
			for name := range files {
				written = append(written, slots[target].directory+"/"+name)
			}
		}
		want := []string{
			"generated/holon-sh/index.mjs", "generated/holon-sh/index.d.mts", "generated/holon-sh/tools/orders/index.mjs", "generated/holon-sh/tools/orders/index.d.mts",
			"generated/holon-sh/tools/" + test.server + "/index.d.mts",
			"generated/holon-ui/index.mjs", "generated/holon-ui/index.d.mts", "generated/holon-ui/tools/orders/index.mjs", "generated/holon-ui/tools/orders/index.d.mts",
			"generated/holon-ui/tools/" + test.page + "/index.mjs", "generated/holon-ui/tools/" + test.page + "/index.d.mts",
			"generated/holon-ui/resources/" + test.page + "/index.mjs", "generated/holon-ui/resources/" + test.page + "/index.d.mts",
			"holon/apps/__init__.py", "holon/apps/orders/__init__.py", "holon/apps/" + test.server + "/__init__.py",
		}
		slices.Sort(written)
		slices.Sort(want)
		if !slices.Equal(written, want) {
			t.Fatalf("under alias %q wrote %q, want %q", test.alias, written, want)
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

func TestAPageWithoutItsServersContractConnectsToNothing(t *testing.T) {
	dir := t.TempDir()
	writeProvider(t, dir, "orders", "")
	if err := os.Rename(filepath.Join(dir, "server.py"), filepath.Join(dir, "server.go")); err != nil {
		t.Fatal(err)
	}
	prepared, err := Prepare(t.Context(), []Consumer{{Name: "orders", Dir: dir, Server: Path{Dir: dir}, Targets: []string{TargetUI}}}, Options{})
	if err == nil {
		err = prepared.WriteClients("orders", dir)
	}
	if err != nil {
		t.Fatal(err)
	}
	if index := read(t, dir, "generated/holon-ui/index.mjs"); strings.Contains(index, "connect") {
		t.Fatalf("index = %s", index)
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
			if _, err := Prepare(t.Context(), []Consumer{c}, Options{}); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Prepare = %v, want %q", err, test.want)
			}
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
			if err != nil {
				t.Fatal(err)
			}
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
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Prepare = %v, want %q", err, test.want)
			}
		})
	}
}

// Holon writes clients only through real directories inside the project.
func TestGenerateRefusesSymlinks(t *testing.T) {
	for _, link := range []string{"generated", "generated/holon-sh/index.mjs"} {
		dir, outside := t.TempDir(), t.TempDir()
		put(t, dir, "package.json", `{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`)
		runtimePackage(t, dir, "holon-sh")
		target := outside
		if link != "generated" {
			put(t, dir, filepath.Join(filepath.Dir(link), "index.d.mts"), "// "+header+"\n")
			put(t, outside, "index.mjs", "// "+header+"\n")
			target = filepath.Join(outside, "index.mjs")
		}
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
		c := Consumer{Name: "caller", Dir: dir, Targets: []string{TargetTS}, Sources: []Source{{Server: document(t, ordersMetadata())}}}
		if err := Generate(t.Context(), []Consumer{c}, Options{}); err == nil {
			t.Fatalf("generated through a symlinked %s", link)
		}
		if _, err := os.Stat(filepath.Join(outside, "index.d.mts")); err == nil {
			t.Fatal("wrote outside the project")
		}
	}
}

func TestGenerateKeepsFilesItDidNotWrite(t *testing.T) {
	const mine, generated = "mine\n", " Code generated by flong. DO NOT EDIT.\n"
	for _, test := range []struct {
		target string
		files  map[string]string
		kept   string
	}{
		{TargetTS, map[string]string{"generated/holon-sh/tools/orders/notes.ts": mine}, "generated/holon-sh/tools/orders/notes.ts"},
		{TargetTS, map[string]string{"generated/holon-sh/index.mjs": mine + "//" + generated}, "generated/holon-sh/index.mjs"},
		{TargetTS, map[string]string{"generated/holon-sh/tools/gone/index.mjs": "//" + generated}, ""},
		{TargetPy, map[string]string{"holon/__init__.py": mine}, "holon/__init__.py"},
		{TargetPy, map[string]string{"holon/apps/__pycache__/x.pyc": mine, "holon/apps/orders/__pycache__/x.pyc": mine, "holon/apps/orders/__init__.py": "#" + generated}, ""},
		{TargetGo, map[string]string{"holon/apps/orders/__init__.py": "#" + generated}, "holon/apps/orders/__init__.py"},
	} {
		dir := t.TempDir()
		writeProvider(t, dir, "orders", pythonProvider)
		testfiles.Write(t, dir, test.files)
		put(t, dir, "package.json", "{}")
		runtimePackage(t, dir, "holon-sh")
		runtimePackage(t, dir, "holon-ui")
		put(t, dir, ".venv/bin/python", "")
		listings := 0
		options := Options{Run: func(ctx context.Context, language, tooling string, args []string, stdout io.Writer) error {
			listings++
			return fakeRun(map[string]any{"example.com/orders": listing(lookupTool)})(ctx, language, tooling, args, stdout)
		}}
		err := Generate(t.Context(), []Consumer{{Name: "orders", Dir: dir, Server: Path{Dir: dir}, Targets: []string{test.target}}}, options)
		if test.kept == "" && err != nil {
			t.Errorf("%v: %v", test.files, err)
		}
		if test.kept != "" && (err == nil || !strings.Contains(err.Error(), test.kept) || listings != 0 || read(t, dir, test.kept) != test.files[test.kept]) {
			t.Errorf("%v: %v after %d listings", test.files, err, listings)
		}
	}
}

func TestAServerThatImportsItsOwnClientsExtractsBeforeTheyExist(t *testing.T) {
	for _, test := range []struct {
		target string
		files  map[string]string
	}{
		{TargetPy, map[string]string{
			"server.py": "from holon.apps import Apps, Inputs, InputTypes, Outputs, OutputTypes, apps, create_apps\nfrom mcp.server import MCPServer\nserver = MCPServer(\"example.com/orders\", version=\"1.0.0\", description=\"Orders\")\nREMINDER = apps.orders.prepare(apps.orders.Tools.read, id=\"1\")\n@server.tool()\ndef read(id: str) -> str:\n    return id\n",
			// Stands in for the installed holon-sh package that generated clients import.
			"holon/client.py": "def __getattr__(name):\n    return object\n",
		}},
		{TargetTS, map[string]string{
			"server.ts":                          "import { McpServer } from \"@modelcontextprotocol/server\";\nimport * as clients from \"./generated/holon-sh/index.mjs\";\nconst server = new McpServer({ name: \"example.com/orders\", version: \"1.0.0\", description: \"Orders\" });\nserver.registerTool(Object.keys(clients).sort().join(\"_\"), {}, () => ({ content: [] }));\nexport default server;\n",
			"node_modules/holon-sh/package.json": `{"name":"holon-sh","type":"module","exports":{"./runtime":"./runtime.mjs"}}`,
			"node_modules/holon-sh/runtime.mjs":  "export const createApps = () => ({});\nexport const bindApps = createApps;\nexport class ToolCallError extends Error {}\n",
		}},
	} {
		t.Run(test.target, func(t *testing.T) {
			if test.target == TargetPy {
				needPython(t)
			} else {
				needNode(t)
			}
			orders := t.TempDir()
			testfiles.Write(t, orders, test.files)
			before, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(slotDirectory(orders, test.target)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("extraction wrote the generated slot: %v", err)
			}
			prepared, err := Prepare(t.Context(), []Consumer{{Name: "orders", Dir: orders, Targets: []string{test.target}, ServerUnread: true}}, Options{})
			if err == nil {
				err = prepared.WriteClients("orders", orders)
			}
			if err != nil {
				t.Fatal(err)
			}
			after, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, Options{})
			if err != nil || len(before.Schema.Tools) != 1 || len(Changes(before.Metadata, after.Metadata))+len(Changes(after.Metadata, before.Metadata)) != 0 {
				t.Fatalf("before its clients exist the server lists %+v; with them %+v, %v", before.Schema, after, err)
			}
		})
	}
}

// committedContract writes metadata as holon types generate --contract prints it.
func committedContract(t *testing.T, dir string, metadata *Metadata) {
	t.Helper()
	data, err := json.MarshalIndent(metadata, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	put(t, dir, ContractFile, string(data)+"\n")
}

func TestACommittedContractStandsInForMissingDependencies(t *testing.T) {
	needNode(t)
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
	needPython(t)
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
	live := liveServer(t, "example.com/live", "99", false)
	t.Cleanup(live.Close)
	answers, err := ServedContract(t.Context(), live.URL, live.Client())
	if err != nil {
		t.Fatal(err)
	}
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
			document, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders, Served: answers}}, options)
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
