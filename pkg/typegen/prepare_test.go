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
	event := &Contract{Events: []Event{{Name: "order.shipped", Input: json.RawMessage(`{"type":"object"}`), Payload: json.RawMessage(`{}`)}}}
	eventSource := func(alias string) Source {
		return Source{Alias: alias, Server: document(t, &Metadata{Identity: Identity{Name: alias, Version: "1"}, Schema: event})}
	}
	source := func(name string) Source { return Source{Server: Path{Dir: filepath.Join(root, name)}} }
	orders := source("orders")
	for _, test := range []struct {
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
		t.Run(test.name, func(t *testing.T) {
			target := test.target
			if target == "" {
				target = TargetTS
			}
			c := Consumer{Name: "app", Dir: app, Targets: []string{target}, Server: test.server, ServerUnread: test.unread, Sources: test.sources}
			if _, err := Prepare(t.Context(), []Consumer{c}, Options{Run: fakeRun(results)}); err == nil || (test.want != "" && !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("Prepare = %v, want %q", err, test.want)
			}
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
		options := Options{Run: fakeRun(map[string]any{"example.com/orders": listing(lookupTool)})}
		err := Generate(t.Context(), []Consumer{{Name: "orders", Dir: dir, Server: Path{Dir: dir}, Targets: []string{test.target}}}, options)
		if test.kept && (err == nil || read(t, dir, test.name) != test.text) || !test.kept && err != nil {
			t.Errorf("%+v: %v", test, err)
		}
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
// declares, page by page and sorted; a declared list that failed fails it, and a Path with Served
// answers for itself without running the server.
func TestARunnersAnswersMakeTheContract(t *testing.T) {
	orders := t.TempDir()
	put(t, orders, "server.py", pythonProvider)
	answers := listing(Tool{Name: "read", Input: json.RawMessage(`{"type":"object"}`)}, lookupTool)
	answers.ServerInfo = json.RawMessage(`{"name":"example.com/live","version":"99","description":"live"}`)
	answers.Lists["resources/list"] = ServedList{Error: "Method not found"}
	answers.Lists["events/list"] = ServedList{Error: "events are broken"}
	answers.Capabilities.AddExtension("io.modelcontextprotocol/events", nil)
	noRun := Options{Run: func(context.Context, string, string, []string, io.Writer) error { return errors.New("ran the server") }}
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders, Served: &answers}}, noRun); err == nil {
		t.Fatal("accepted a declared list that failed")
	}
	delete(answers.Capabilities.Extensions, "io.modelcontextprotocol/events")
	document, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: orders, Served: &answers}}, noRun)
	if err != nil || document.Identity != (Identity{"example.com/live", "99"}) || len(document.Schema.Tools) != 2 || document.Schema.Tools[0].Name != "lookup" || document.Schema.Resources != nil {
		t.Fatalf("served contract without server.json = %+v, %v", document, err)
	}
	writeProvider(t, orders, "orders", pythonProvider)
	document, err = ResolveDocument(t.Context(), Source{Server: Path{Dir: orders}}, Options{Run: fakeRun(map[string]any{"example.com/orders": answers})})
	if err != nil || document.Identity != (Identity{"example.com/orders", "1.0.0"}) || len(document.Schema.Tools) != 2 {
		t.Fatalf("runner contract with server.json = %+v, %v", document, err)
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
