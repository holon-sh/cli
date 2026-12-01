package typegen

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/holon-sh/cli/internal/testfiles"
	flong "github.com/holon-sh/flong/go"
)

var statusTool = flong.Tool{Name: "status", Input: json.RawMessage(`{"type":"object","additionalProperties":false}`)}

func checkoutConsumer(t *testing.T, targets ...string) (Consumer, func(context.Context, string, string, []string, io.Writer) error) {
	t.Helper()
	root := t.TempDir()
	checkout, orders := filepath.Join(root, "checkout"), filepath.Join(root, "orders")
	writeProvider(t, orders, "orders", pythonProvider)
	put(t, checkout, "package.json", `{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`)
	put(t, checkout, "server.ts", "export default {};\n")
	put(t, checkout, "server.json", string(mustJSON(t, map[string]any{"name": "example.com/checkout", "version": "1.0.0", "description": "Checkout"})))
	results := map[string]any{
		"example.com/checkout": listing(statusTool),
		"example.com/orders":   listing(lookupTool),
	}
	c := Consumer{Name: "checkout", Dir: checkout, Targets: targets, Server: Path{Dir: filepath.Join(checkout, "server.ts")}, Sources: []Source{{Server: Path{Dir: orders}}}}
	return c, fakeRun(results)
}

func TestTheOwnServerIsPreparedByServerCodeAndCalledByBrowserCode(t *testing.T) {
	c, extract := checkoutConsumer(t, TargetTS, TargetUI, TargetPy)
	checkout, status, orders := flong.Identity{Name: "example.com/checkout", Version: "1.0.0"}, &flong.Contract{Tools: []flong.Tool{statusTool}}, ordersMetadata()
	for _, test := range []struct{ alias, key string }{{"", "checkout"}, {"shop", "shop"}} {
		c.Alias = test.alias
		prepared, err := Prepare(t.Context(), []Consumer{c}, Options{Run: extract})
		if err != nil {
			t.Fatal(err)
		}
		stage := t.TempDir()
		if err := prepared.WriteClients("checkout", stage); err != nil {
			t.Fatal(err)
		}
		node := flong.GenerateRequest{Target: flong.TargetNode, Identity: checkout, Requires: map[string]flong.Identity{"orders": orders.Identity}, Contracts: map[string]*flong.Contract{"orders": orders.Schema}, Own: test.key, OwnTools: status, App: "checkout"}
		python := node
		python.Target = flong.TargetPython
		browser := flong.GenerateRequest{Target: flong.TargetBrowser, Identity: checkout, Requires: map[string]flong.Identity{"orders": orders.Identity, test.key: checkout},
			Contracts: map[string]*flong.Contract{"orders": orders.Schema, test.key: status}, Own: test.key, App: "checkout", Endpoint: "/mcp/checkout"}
		for slot, request := range map[string]flong.GenerateRequest{"generated/holon-sh": node, "generated/holon-ui": browser, "holon/apps": python} {
			files, err := flong.Generate(request)
			if err != nil {
				t.Fatal(err)
			}
			for name, content := range files {
				if read(t, stage, slot+"/"+name) != string(content) {
					t.Fatalf("%s under alias %q differs from what flong generates for %+v", slot+"/"+name, test.alias, request)
				}
			}
		}
		if requires := prepared.Metadata()["checkout"].Requires; len(requires) != 1 {
			t.Fatalf("requires = %v", requires)
		}
		put(t, stage, "holon/apps/__pycache__/__init__.cpython-313.pyc", "bytecode")
		if err := prepared.WriteClients("checkout", stage); err != nil {
			t.Fatal(err)
		}
	}
	c.Sources[0].Alias = "shop"
	if _, err := Prepare(t.Context(), []Consumer{c}, Options{Run: extract}); err == nil {
		t.Fatal("Prepare accepted a dependency under the own server's alias")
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
		want    flong.Identity
	}{
		{"package.json", map[string]string{"package.json": node}, []string{TargetTS}, flong.Identity{Name: "@example/checkout", Version: "1.2.3"}},
		{"pyproject.toml", map[string]string{"pyproject.toml": python}, []string{TargetPy}, flong.Identity{Name: "checkout", Version: "2.0"}},
		{"go.mod", map[string]string{"go.mod": "module example.com/checkout\n\ngo 1.27\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n"}, []string{TargetGo}, flong.Identity{Name: "example.com/checkout", Version: "0.0.0"}},
		{"only manifests of declared slots", map[string]string{"package.json": `{"name":"frontend"}`, "pyproject.toml": python}, []string{TargetPy}, flong.Identity{Name: "checkout", Version: "2.0"}},
		{"server.json first", map[string]string{"package.json": node, "server.json": `{"name":"example.com/checkout","version":"3.0.0","description":"Checkout"}`}, []string{TargetTS}, flong.Identity{Name: "example.com/checkout", Version: "3.0.0"}},
		{"an unnamed project", map[string]string{"package.json": `{"private":true}`}, []string{TargetTS}, flong.Identity{Name: "app", Version: "0.0.0"}},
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
func TestGenerateRefusesASymlinkOutOfTheProject(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	put(t, dir, "package.json", `{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`)
	runtimePackage(t, dir, "holon-sh")
	if err := os.Symlink(outside, filepath.Join(dir, "generated")); err != nil {
		t.Fatal(err)
	}
	c := Consumer{Name: "caller", Dir: dir, Targets: []string{TargetTS}, Sources: []Source{{Server: document(t, ordersMetadata())}}}
	if err := Generate(t.Context(), []Consumer{c}, Options{}); err == nil {
		t.Fatal("generated through a symlinked directory")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatal("wrote outside the project")
	}
}

func TestAServerThatImportsItsOwnClientsExtractsBeforeTheyExist(t *testing.T) {
	for _, test := range []struct {
		target flong.Target
		slot   string
		files  map[string]string
	}{
		{flong.TargetPython, "holon/apps", map[string]string{
			"server.py": "import holon.apps\nfrom mcp.server import MCPServer\nserver = MCPServer(\"example.com/orders\", version=\"1.0.0\", description=\"Orders\")\n@server.tool(name=\"_\".join(sorted(name for name in vars(holon.apps) if not name.startswith(\"_\"))))\ndef read(id: str) -> str:\n    return id\n",
			// Stands in for the installed holon-sh package that generated clients import.
			"holon/client.py": "class Apps:\n    def __init__(self, *args, **kwargs):\n        pass\ndef __getattr__(name):\n    return object\n",
		}},
		{flong.TargetNode, "generated/holon-sh", map[string]string{
			"server.ts":                          "import { McpServer } from \"@modelcontextprotocol/server\";\nimport * as clients from \"./generated/holon-sh/index.mjs\";\nconst server = new McpServer({ name: \"example.com/orders\", version: \"1.0.0\", description: \"Orders\" });\nserver.registerTool(Object.keys(clients).sort().join(\"_\"), {}, () => ({ content: [] }));\nexport default server;\n",
			"node_modules/holon-sh/package.json": `{"name":"holon-sh","type":"module","exports":{"./runtime":"./runtime.mjs"}}`,
			"node_modules/holon-sh/runtime.mjs":  "export const createApps = () => ({});\nexport const bindApps = createApps;\nexport class ToolCallError extends Error {}\n",
		}},
	} {
		t.Run(string(test.target), func(t *testing.T) {
			if test.target == flong.TargetPython {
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
			if _, err := os.Stat(filepath.Join(orders, test.slot)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("extraction wrote the generated slot: %v", err)
			}
			clients, err := flong.Generate(flong.GenerateRequest{Target: test.target, Identity: flong.Identity{Name: "example.com/orders", Version: "1.0.0"}, App: "orders"})
			if err != nil {
				t.Fatal(err)
			}
			for name, text := range clients {
				put(t, orders, filepath.Join(test.slot, name), string(text))
			}
			after, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, Options{})
			if err != nil || len(before.Schema.Tools) != 1 || len(after.Schema.Tools) != 1 || before.Schema.Tools[0].Name != after.Schema.Tools[0].Name {
				t.Fatalf("before its clients exist the server lists %+v; with them %+v, %v", before.Schema.Tools, after.Schema.Tools, err)
			}
		})
	}
}

// committedContract writes metadata as holon types generate --contract prints it.
func committedContract(t *testing.T, dir string, metadata *flong.Metadata) {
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
	stale := ordersMetadata()
	stale.Schema.Tools[0].Name = "find"
	committedContract(t, orders, stale)
	if _, err := Prepare(t.Context(), []Consumer{c}, options); err == nil {
		t.Fatal("accepted a stale committed contract")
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
	answers := listing(flong.Tool{Name: "read", Input: json.RawMessage(`{"type":"object"}`)}, lookupTool)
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
		want             flong.Identity
	}{
		{"the running server names a source without a server.json", "", flong.Identity{Name: "example.com/live", Version: "99"}},
		{"a server.json keeps naming its source", `{"name":"example.com/orders","version":"1.0.0","description":"orders"}`, flong.Identity{Name: "example.com/orders", Version: "1.0.0"}},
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
