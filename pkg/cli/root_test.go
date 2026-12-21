package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	ordersDescriptor = `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`
	pythonServer     = "from mcp.server import MCPServer\nserver = MCPServer('provider')\n@server.tool()\ndef read(id: str) -> str:\n    return id\n"
)

func run(t *testing.T, wantErr bool, args ...string) string {
	t.Helper()
	var output bytes.Buffer
	command := NewCommand("test", func(context.Context, string) (string, error) { return "signed-in", nil })
	command.SetArgs(args)
	command.SetIn(strings.NewReader(""))
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	err := command.Execute()
	if (err != nil) != wantErr {
		t.Fatalf("%v = %v, want error=%t", args, err, wantErr)
	}
	return output.String()
}

func TestProjectRunsForEachApp(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":         "apps:\n- {name: orders, path: orders}\n- {name: site, path: site}\n",
		"orders/server.py":   pythonServer,
		"orders/server.json": ordersDescriptor,
		"site/index.html":    "<p>no runtime and no MCP server</p>",
	})
	orders := filepath.Join(root, "orders")
	release, err := typegen.AcquireLocks([]typegen.Consumer{{Dir: orders}})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if output := run(t, false, "types", "check"); output != "" {
		t.Errorf("types check printed %q", output)
	}
	if output := run(t, false, "check"); !strings.Contains(output, "orders: ") {
		t.Errorf("check printed %q, want findings for orders", output)
	}
	run(t, true, "types", "generate")
	release()
	run(t, false, "types", "generate")
	run(t, true, "types", "generate", "-s", "x")
}

func TestContractOfAPathSource(t *testing.T) {
	dir := t.TempDir()
	testfiles.Write(t, dir, map[string]string{"server.json": ordersDescriptor, "server.py": pythonServer})
	output := run(t, false, "types", "generate", "--contract", filepath.Join(dir, "server.py"))
	var metadata typegen.Metadata
	if err := json.Unmarshal([]byte(output), &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.Identity.Name != "example.com/orders" || metadata.Schema == nil || len(metadata.Schema.Tools) != 1 || metadata.Schema.Tools[0].Name != "read" {
		t.Fatalf("provider contract = %s", output)
	}
	committed := filepath.Join(dir, typegen.ContractFile)
	if printed := run(t, false, "types", "generate", "--contract", dir, "-o", committed); printed != "" {
		t.Fatalf("-o also printed %s", printed)
	}
	if data, err := os.ReadFile(committed); err != nil || string(data) != output {
		t.Fatalf("committed contract = %s, %v", data, err)
	}
	run(t, true, "types", "generate", "--contract", dir, "-s", dir)
}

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
	got := run(t, false, "list", live.URL)
	for _, want := range []string{"example.com/orders 1.2.0 (protocol ", "\nLook orders up by id.\n", "\nTools (1)\n  read(id, count?)\n      Read an order.\n\nPrompts (1)\n  summarize(id, tone?)\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("list output lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Resources") {
		t.Errorf("list printed resources the server does not advertise:\n%s", got)
	}
	dir := t.TempDir()
	testfiles.Write(t, dir, map[string]string{"server.json": `{"name":"example.com/shop","version":"0.1.0","description":"Shop","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"orders":{"url":"` + live.URL + `"}}}}}}`})
	t.Chdir(dir)
	if got := run(t, false, "call", "orders", "read", "id=A-1", "count=2"); got != "{\n  \"count\": 2,\n  \"id\": \"A-1\"\n}\n" {
		t.Errorf("call printed %s", got)
	}
	if got := run(t, false, "call", live.URL, "read", `--args={"id":"9","count":1}`, "count=3"); got != "{\n  \"count\": 3,\n  \"id\": \"9\"\n}\n" {
		t.Errorf("--args with an overriding pair sent %s", got)
	}
	run(t, true, "call", live.URL, "write")
	run(t, true, "call", live.URL, "read", `id="0"`)
}

func TestListWithUnsupportedResourceTemplates(t *testing.T) {
	for _, tc := range []struct {
		code    int64
		wantErr bool
	}{{jsonrpc.CodeMethodNotFound, false}, {jsonrpc.CodeInternalError, true}} {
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
		live := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
		t.Cleanup(live.Close)
		got := run(t, tc.wantErr, "list", live.URL, "--json")
		if !tc.wantErr {
			var c catalog
			if err := json.Unmarshal([]byte(got), &c); err != nil || len(c.Resources) != 1 || c.Resources[0].Name != "orders" || c.ResourceTemplates == nil || len(c.ResourceTemplates) != 0 {
				t.Fatalf("unexpected catalog: %s", got)
			}
		}
	}
}

func TestAddAppRejectsMultipleDocuments(t *testing.T) {
	file := filepath.Join(t.TempDir(), "holon.yaml")
	original := "apps:\n  - name: first\n    path: ./first\n---\nnotes: keep\n"
	if err := os.WriteFile(file, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := addApp(file, "second", "./second"); err == nil {
		t.Fatal("addApp succeeded on a multi-document manifest, want error")
	}
}

const (
	providerDescriptor = `{"name":"example.com/db","version":"1.0.0","description":"DB","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"bindingProvider":true}}}}`
	validProviderPy    = "from mcp.server import MCPServer\nserver = MCPServer('db')\n@server.tool()\ndef bind(app: str, session: str) -> dict[str, object]:\n    return {'env': {}}\n@server.tool()\ndef unbind(app: str, session: str) -> None:\n    pass\n"
	invalidProviderPy  = "from mcp.server import MCPServer\nserver = MCPServer('db')\n@server.tool()\ndef bind(app: str, session: str) -> dict[str, object]:\n    return {'env': {}}\n"
)

func runWithContracts(t *testing.T, wantErr bool, resolver func(string) typegen.AppContract, args ...string) (string, error) {
	t.Helper()
	var output bytes.Buffer
	var command = NewCommand("test", func(context.Context, string) (string, error) { return "signed-in", nil })
	if resolver != nil {
		command = NewCommand("test", func(context.Context, string) (string, error) { return "signed-in", nil }, resolver)
	}
	command.SetArgs(args)
	command.SetIn(strings.NewReader(""))
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	err := command.Execute()
	if (err != nil) != wantErr {
		t.Fatalf("%v = %v, want error=%t", args, err, wantErr)
	}
	return output.String(), err
}

func TestCheckBindingProvidersAndBindings(t *testing.T) {
	t.Run("standalone binding provider without holon-sh", func(t *testing.T) {
		dir := t.TempDir()
		testfiles.Write(t, dir, map[string]string{"server.json": providerDescriptor, "server.py": validProviderPy})
		run(t, false, "check", dir)
		testfiles.Write(t, dir, map[string]string{"server.py": invalidProviderPy})
		run(t, true, "check", dir)
	})
	t.Run("project binding relationships and typegen exclusion", func(t *testing.T) {
		nodeModules, err := filepath.Abs("../../tooling/typescript/node_modules")
		if err != nil {
			t.Fatal(err)
		}
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Chdir(root)
		consumerDescriptor := func(holon string) string {
			return `{"name":"example.com/consumer","version":"1.0.0","description":"Consumer","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{` + holon + `}}}}`
		}
		testfiles.Write(t, root, map[string]string{
			"holon.yaml":             "apps:\n- {name: db, path: db}\n- {name: consumer, path: consumer}\n- {name: orders, path: orders}\n",
			"db/server.json":         providerDescriptor,
			"db/server.py":           validProviderPy,
			"orders/server.json":     ordersDescriptor,
			"orders/server.py":       pythonServer,
			"consumer/server.json":   consumerDescriptor(`"bindings":["db","external-db"]`),
			"consumer/server.py":     pythonServer,
			"consumer/.gitignore":    "node_modules\n",
			"consumer/package.json":  `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
			"consumer/tsconfig.json": `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":true,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext"}}`,
		})
		if err := os.Symlink(nodeModules, filepath.Join(root, "consumer", "node_modules")); err != nil {
			t.Fatal(err)
		}
		run(t, false, "types", "generate")
		run(t, false, "check")
		if _, err := os.Stat(filepath.Join(root, "consumer", "generated", "holon-sh", "tools", "db")); !os.IsNotExist(err) {
			t.Fatalf("bindings generated a peer client for db: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "consumer", "generated", "holon-sh", "tools", "external-db")); !os.IsNotExist(err) {
			t.Fatalf("bindings generated a peer client for external-db: %v", err)
		}

		for _, tc := range []struct {
			name     string
			files    map[string]string
			contains string
		}{
			{"provider in requires", map[string]string{"consumer/server.json": consumerDescriptor(`"requires":{"db":{}}`)}, "binding provider"},
			{"non-provider in bindings", map[string]string{"consumer/server.json": consumerDescriptor(`"bindings":["orders"]`)}, "not a binding provider"},
			{"provider with mount", map[string]string{"holon.yaml": "apps:\n- {name: db, path: db, mount: /db}\n- {name: consumer, path: consumer}\n- {name: orders, path: orders}\n", "consumer/server.json": consumerDescriptor(`"bindings":["db"]`)}, "browser routing"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				testfiles.Write(t, root, tc.files)
				for _, args := range [][]string{{"check"}, {"types", "check"}, {"types", "generate"}} {
					if _, err := runWithContracts(t, true, nil, args...); !strings.Contains(err.Error(), tc.contains) {
						t.Fatalf("%v err = %v, want %q", args, err, tc.contains)
					}
				}
			})
		}
	})
}

func TestTypesGenerateResolvesInstalledRequires(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":            "origin: acme.example\napps:\n- {name: consumer, path: consumer}\n- {name: local, path: local}\n",
		"local/server.json":     ordersDescriptor,
		"local/server.py":       pythonServer,
		"consumer/server.json":  `{"name":"example.com/consumer","version":"1.0.0","description":"Consumer","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"local":{},"hosted":{}},"bindings":["db"]}}}}`,
		"consumer/package.json": `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
	})
	testfiles.Write(t, filepath.Join(root, "consumer", "node_modules", "holon-sh"), map[string]string{"package.json": `{"name":"holon-sh","version":"0.0.1"}`})
	hostedDoc, err := typegen.NewDocument(&typegen.Metadata{
		Identity: typegen.Identity{Name: "example.com/hosted", Version: "1.0.0"},
		Schema:   &typegen.Contract{Tools: []typegen.Tool{{Name: "ping", Input: json.RawMessage(`{"type":"object"}`)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotManifest string
	var resolved []string
	resolver := func(manifestFile string) typegen.AppContract {
		gotManifest = manifestFile
		return func(_ context.Context, app string) (*typegen.Document, error) {
			resolved = append(resolved, app)
			return hostedDoc, nil
		}
	}
	runWithContracts(t, false, resolver, "types", "generate")
	if gotManifest != filepath.Join(root, "holon.yaml") || len(resolved) != 1 || resolved[0] != "hosted" {
		t.Fatalf("manifest=%q resolved=%v", gotManifest, resolved)
	}
	if _, err := os.Stat(filepath.Join(root, "consumer", "generated", "holon-sh", "tools", "hosted", "index.mjs")); err != nil {
		t.Fatalf("hosted client not generated: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "consumer", "generated", "holon-sh", "tools", "local", "index.mjs")); err != nil {
		t.Fatalf("local client not generated: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "consumer", "generated", "holon-sh", "tools", "db")); !os.IsNotExist(err) {
		t.Fatalf("binding db generated a client: %v", err)
	}
}
