package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func evalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// run returns stdout on success or the expected error's text on failure.
func run(t *testing.T, wantErr string, args ...string) string {
	t.Helper()
	var output bytes.Buffer
	command := NewCommand("test", func(context.Context, string) (string, error) { return "signed-in", nil })
	command.SetArgs(args)
	command.SetIn(strings.NewReader(""))
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	err := command.Execute()
	if wantErr != "" {
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("%v = %v, want %q", args, err, wantErr)
		}
		return err.Error()
	}
	if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	return output.String()
}

func writeCLIFile(t *testing.T, root, name, content string) {
	t.Helper()
	testfiles.Write(t, root, map[string]string{name: content})
}

func TestConsumerSelectsTheOwnServer(t *testing.T) {
	for _, test := range []struct {
		name          string
		servers       []string
		server, alias string // the own server's directory, relative to the project
		sources       []string
		err           string
	}{
		{name: "an app finds its server and the requires beside it", server: "server", sources: []string{"orders"}},
		{name: "an alias stays on the own server", servers: []string{"shop=./server"}, server: "server", alias: "shop"},
		{name: "-s replaces the declared requires", servers: []string{"docs=https://mcp.example/mcp"}, server: "server", sources: []string{"docs"}},
		{name: "one own server", servers: []string{"./server", "./server/server.py"}, err: "one own server"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := evalTempDir(t)
			t.Chdir(root)
			writeCLIFile(t, root, "package.json", `{"dependencies":{"holon-sh":"^0.0.1"}}`)
			writeCLIFile(t, root, "server/server.py", pythonServer)
			writeCLIFile(t, root, "server/server.json", `{"name":"example.com/view","version":"1.0.0","description":"View"`+requiresOrders)
			c, err := consumer(root, test.servers, true)
			if test.err != "" {
				if err == nil || !strings.Contains(err.Error(), test.err) {
					t.Fatalf("consumer = %v, want %q", err, test.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			server, _ := filepath.Rel(root, c.Server.Dir)
			var sources []string
			for _, source := range c.Sources {
				sources = append(sources, source.Alias)
			}
			if server != test.server || c.Alias != test.alias || !slices.Equal(sources, test.sources) {
				t.Fatalf("consumer = %q %q %v, want %q %q %v", server, c.Alias, sources, test.server, test.alias, test.sources)
			}
		})
	}
}

func TestProjectRunsForEachApp(t *testing.T) {
	root := evalTempDir(t)
	t.Chdir(root)
	writeCLIFile(t, root, "holon.yaml", `apps:
  - {name: view, path: view}
  - {name: orders, path: orders}
  - {name: site, path: site}
`)
	view := filepath.Join(root, "view")
	writeCLIFile(t, view, "package.json", `{"dependencies":{"holon-sh":"^0.0.1"}}`)
	writeCLIFile(t, view, "node_modules/holon-sh/package.json", `{"name":"holon-sh"}`)
	requires := `"orders":{"name":"example.com/orders","version":"1.0.0"},"search":{"name":"example.com/search","version":"1.0.0"}`
	writeCLIFile(t, view, "server.json", `{"name":"example.com/view","version":"1.0.0","description":"View","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{`+requires+`}}}}}`)
	writeCLIFile(t, root, "orders/server.py", pythonServer)
	writeCLIFile(t, root, "orders/server.json", `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`)
	writeCLIFile(t, root, "site/index.html", "<p>no runtime and no MCP server</p>")

	// The apps holon dev builds and checks: a client, and a server that makes no calls; not the site.
	// A dependency is the file's path app of that name, even where server.json pins a version; any other
	// keeps the source server.json names.
	consumers, err := projectConsumers(root, true)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range consumers {
		names = append(names, c.Name)
	}
	if !slices.Equal(names, []string{"view", "orders"}) || consumers[1].Server.Dir == "" {
		t.Fatalf("consumers = %+v", consumers)
	}
	sources := consumers[0].Sources
	if len(sources) != 2 || sources[0].Server != (typegen.Path{Dir: filepath.Join(root, "orders")}) ||
		sources[1].Server != (typegen.Registry{Name: "example.com/search", Version: "1.0.0"}) {
		t.Fatalf("view sources = %+v", sources)
	}

	// check reaches the app's clients, not the project root, which declares no runtime of its own. It only
	// reads, so it runs while holon dev holds the clients' lock.
	release, err := typegen.AcquireLocks(consumers)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	run(t, filepath.Join(view, "generated/holon-sh")+" has no generated clients; run holon types generate", "types", "check")
	run(t, "-s names one app's dependencies; pass that app's DIR", "types", "generate", "-s", "x")
}

func TestErrorsNameTheAppAndItsServer(t *testing.T) {
	root := evalTempDir(t)
	view := filepath.Join(root, "view")
	unused := "  - {path: nameless}\n"
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":            "apps:\n  - {name: view, path: view}\n  - {name: 9docs, path: docs}\n" + unused,
		"docs/server.py":        pythonServer,
		"view/package.json":     `{"dependencies":{"holon-sh":"^0.0.1"}}`,
		"view/server.json":      `{"name":"example.com/view","version":"1.0.0","description":"View","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"9docs":{}}}}}}`,
		"nameless/package.json": `{"dependencies":{"holon-sh":"^0.0.1"}}`,
	})
	if _, err := projectConsumers(root, false); err != nil {
		t.Fatalf("check: %v", err)
	}
	if _, err := projectConsumers(root, true); err == nil || !strings.HasPrefix(err.Error(), "view: "+filepath.Join(root, "docs")+`: alias "9docs" must be a DNS label`) {
		t.Errorf("generate with a sibling alias that is no client name = %v", err)
	}
	for want, servers := range map[string][]string{
		"view: dependency 9docs has no server to read":             nil,
		"view: https://user:secret@x.example/mcp: MCP URL must be": {"docs=https://user:secret@x.example/mcp"},
		`view: alias "aaaaa`: {strings.Repeat("a", 50) + "=" + view},
	} {
		if _, err := consumer(view, servers, true); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("consumer(%q) = %v, want %q", servers, err, want)
		}
	}
	writeCLIFile(t, root, "holon.yaml", "apps:\n"+unused)
	if _, err := projectConsumers(root, true); err == nil {
		t.Fatalf("generate with a nameless app = %v", err)
	}
}

func TestUsageErrors(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	run(t, "is not a directory", "check", "missing-dir")
	run(t, "takes one SERVER and nothing else", "types", "generate", "--contract", "a", "-s", "b")
	run(t, "--output writes a --contract document", "types", "generate", "-o", "contract.json")
	writeCLIFile(t, root, "package.json", `{"dependencies":{"holon-sh":"^0.0.1"}}`)
	run(t, "holon-sh is not installed", "check")
	writeCLIFile(t, root, "node_modules/holon-sh/package.json", `{"name":"holon-sh"}`)
	writeCLIFile(t, root, "server.json", `{"name":"example.com/checkout","version":"1.0.0","description":"Checkout"`+requiresOrders)
	run(t, "example.com/orders@1.0.0", "types", "generate")
}

// requiresOrders ends a server.json that requires an orders server from an unreachable registry.
const requiresOrders = `,"_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"orders":{"name":"example.com/orders","version":"1.0.0","registry":"https://127.0.0.1:1"}}}}}}`

const pythonServer = "from mcp.server import MCPServer\nserver = MCPServer('provider')\n@server.tool()\ndef read(id: str) -> str:\n    return id\n"

func TestInitRefusals(t *testing.T) {
	for _, test := range []struct {
		args []string
		err  string
	}{
		{[]string{"orders"}, "--lang is required"},
		{[]string{"orders", "--lang", "rb"}, "use go, py or ts"},
		{[]string{"_", "--lang", "py"}, "cannot name an app"},
		{[]string{"orders", "--lang", "py", "--name", "Order Desk"}, "is not an MCP server name"},
		{[]string{"orders", "--lang", "py", "--name", "io.github.acme/" + strings.Repeat("a", 200)}, "is not an MCP server name"},
	} {
		t.Run(strings.Join(test.args, " "), func(t *testing.T) {
			t.Chdir(t.TempDir())
			run(t, test.err, append([]string{"init"}, test.args...)...)
			if files, err := os.ReadDir("."); err != nil || len(files) != 0 {
				t.Fatalf("init wrote files: %v, %v", files, err)
			}
		})
	}
}

func TestInitManifest(t *testing.T) {
	for _, test := range []struct{ manifest, dir, file, path string }{
		{"holon.yaml", "orders", "holon.yaml", "orders"},
		{"", "orders", "orders/holon.yaml", "."},
		{"holon.yml", ".", "holon.yml", "."},
		{"holon.yaml", "../outside", "../outside/holon.yaml", "."},
	} {
		t.Run(test.manifest+"/"+test.dir, func(t *testing.T) {
			t.Chdir(t.TempDir())
			working, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if test.manifest != "" {
				writeCLIFile(t, working, test.manifest, "apps: []\n")
			}
			file, path, err := manifestFor(filepath.Join(working, test.dir))
			if err != nil || file != filepath.Join(working, test.file) || path != test.path {
				t.Fatalf("manifest = %s, %s, %v; want %s, %s", file, path, err, test.file, test.path)
			}
		})
	}
}

func TestOnlyCheckReadsTheOwnServersTools(t *testing.T) {
	dir := t.TempDir()
	writeCLIFile(t, dir, "holon.yaml", "apps:\n  - {name: orders, path: orders}\n")
	writeCLIFile(t, dir, "orders/server.json", `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`)
	writeCLIFile(t, dir, "orders/server.py", pythonServer)
	const finding = "orders: read: "
	if output := run(t, "", "types", "check", dir); strings.Contains(output, finding) {
		t.Errorf("types check printed %q", output)
	}
	if output := run(t, "", "check", dir); !strings.Contains(output, finding) {
		t.Errorf("check printed %q, want findings in read", output)
	}
}

func TestContractOfAPathSource(t *testing.T) {
	dir := t.TempDir()
	writeCLIFile(t, dir, "server.json", `{"name":"example.com/provider","version":"1.0.0","description":"Provider"}`)
	writeCLIFile(t, dir, "server.py", pythonServer)
	output := run(t, "", "types", "generate", "--contract", filepath.Join(dir, "server.py"))
	var metadata typegen.Metadata
	if err := json.Unmarshal([]byte(output), &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.Identity.Name != "example.com/provider" || metadata.Schema == nil || len(metadata.Schema.Tools) != 1 || metadata.Schema.Tools[0].Name != "read" {
		t.Fatalf("provider contract = %s", output)
	}
	// -o commits the same document beside server.json, where it is checked against the server.
	committed := filepath.Join(dir, typegen.ContractFile)
	if printed := run(t, "", "types", "generate", "--contract", dir, "-o", committed); printed != "" {
		t.Fatalf("-o also printed %s", printed)
	}
	if data, err := os.ReadFile(committed); err != nil || string(data) != output {
		t.Fatalf("committed contract = %s, %v", data, err)
	}
}

func TestAddApp(t *testing.T) {
	const entry = "  - name: orders\n    path: orders\n"
	for _, test := range []struct{ name, before, after, err string }{
		{"new file", "", "apps:\n" + entry, ""},
		{"appends in place", "# Apps\napps:\n  - name: chat\n    path: chat", "# Apps\napps:\n  - name: chat\n    path: chat\n" + entry, ""},
		{"list not last", "apps:\n  - name: chat\n    path: chat\nsettings: {}\n", "apps:\n  - name: chat\n    path: chat\n" + entry + "settings: {}\n", ""},
		{"missing apps list", "settings: {}\n", "", "could not add orders to the apps list"},
		{"duplicate", "apps:\n  - name: orders\n    path: orders\n", "", "already has an app named orders"},
	} {
		t.Run(test.name, func(t *testing.T) {
			manifest := filepath.Join(t.TempDir(), "holon.yaml")
			if test.before != "" {
				writeCLIFile(t, filepath.Dir(manifest), "holon.yaml", test.before)
			}
			added, err := addApp(manifest, "orders", "orders")
			if (err == nil) != (test.err == "") || err != nil && !strings.Contains(err.Error(), test.err) {
				t.Fatalf("addApp = %v, want %q", err, test.err)
			}
			if test.err == "" {
				if diff := cmp.Diff(test.after, string(added)); diff != "" {
					t.Errorf("holon.yaml (-want +got):\n%s", diff)
				}
			}
		})
	}
}

// ordersServer serves one tool that echoes its arguments as structured content, failing for id "0".
func ordersServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "example.com/orders", Version: "1.2.0"}, &mcp.ServerOptions{Instructions: "Look orders up by id."})
	schema := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"},"count":{"type":"integer"}},"required":["id"]}`)
	server.AddTool(&mcp.Tool{Name: "read", Description: "Read an order.\nMore detail.", InputSchema: schema}, func(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var arguments map[string]any
		if err := json.Unmarshal(request.Params.Arguments, &arguments); err != nil {
			return nil, err
		}
		return &mcp.CallToolResult{StructuredContent: arguments, IsError: arguments["id"] == "0", Content: []mcp.Content{&mcp.TextContent{Text: "unused"}}}, nil
	})
	server.AddPrompt(&mcp.Prompt{Name: "summarize", Arguments: []*mcp.PromptArgument{{Name: "id", Required: true}, {Name: "tone"}}}, func(context.Context, *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{}, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer signed-in" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(live.Close)
	return live
}

func TestListAndCall(t *testing.T) {
	live := ordersServer(t)
	got := run(t, "", "list", live.URL)
	for _, want := range []string{"example.com/orders 1.2.0 (protocol ", "\nLook orders up by id.\n", "\nTools (1)\n  read(id, count?)\n      Read an order.\n\nPrompts (1)\n  summarize(id, tone?)\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("list output lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Resources") {
		t.Errorf("list printed resources the server does not advertise:\n%s", got)
	}
	// A dependency the working directory's server.json declares is a TARGET too.
	dir := t.TempDir()
	writeCLIFile(t, dir, "server.json", `{"name":"example.com/shop","version":"0.1.0","description":"Shop","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"orders":{"url":"`+live.URL+`"}}}}}}`)
	t.Chdir(dir)
	if got := run(t, "", "call", "orders", "read", "id=A-1", "count=2"); got != "{\n  \"count\": 2,\n  \"id\": \"A-1\"\n}\n" {
		t.Errorf("call printed %s, want the structured content with id as a string and count as a number", got)
	}
	if got := run(t, "", "call", live.URL, "read", `--args={"id":"9","count":1}`, "count=3"); got != "{\n  \"count\": 3,\n  \"id\": \"9\"\n}\n" {
		t.Errorf("--args with an overriding pair sent %s", got)
	}
	run(t, `has no tool "write"; it has read`, "call", live.URL, "write")
	run(t, "read returned an error", "call", live.URL, "read", `id="0"`)
	for _, tc := range []struct {
		code    int64
		wantErr string
	}{{jsonrpc.CodeMethodNotFound, ""}, {jsonrpc.CodeInternalError, "template listing failed"}} {
		server := mcp.NewServer(&mcp.Implementation{Name: "catalog", Version: "1"}, nil)
		server.AddResource(&mcp.Resource{URI: "file:///orders", Name: "orders"}, nil)
		server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if method == "resources/templates/list" {
					return nil, &jsonrpc.Error{Code: tc.code, Message: "template listing failed"}
				}
				return next(ctx, method, req)
			}
		})
		srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
		t.Cleanup(srv.Close)
		got := run(t, tc.wantErr, "list", srv.URL, "--json")
		if tc.wantErr == "" {
			var c catalog
			if err := json.Unmarshal([]byte(got), &c); err != nil || len(c.Resources) != 1 || c.Resources[0].Name != "orders" || c.ResourceTemplates == nil || len(c.ResourceTemplates) != 0 {
				t.Fatalf("unexpected catalog: %s", got)
			}
		}
	}
}
