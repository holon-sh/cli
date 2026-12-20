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
	requiresOrders   = `,"_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"orders":{"name":"example.com/orders","version":"1.0.0","registry":"https://127.0.0.1:1"}}}}}}`
	ordersDescriptor = `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`
	pythonServer     = "from mcp.server import MCPServer\nserver = MCPServer('provider')\n@server.tool()\ndef read(id: str) -> str:\n    return id\n"
)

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

func TestProjectAndUsage(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":        "apps:\n- {name: view, path: view}\n- {name: orders, path: orders}\n- {name: site, path: site}\n",
		"view/package.json": `{"dependencies":{"holon-sh":"^0.0.1"}}`, "view/node_modules/holon-sh/package.json": `{"name":"holon-sh"}`,
		"view/server.json": `{"name":"example.com/view","version":"1.0.0","description":"View"` + requiresOrders,
		"orders/server.py": pythonServer, "orders/server.json": ordersDescriptor,
		"site/index.html": "<p>no runtime and no MCP server</p>",
	})
	view := filepath.Join(root, "view")
	release, err := typegen.AcquireLocks([]typegen.Consumer{{Dir: view}})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	run(t, filepath.Join(view, "generated/holon-sh")+" has no generated clients; run holon types generate", "types", "check")
	run(t, "-s names one app's dependencies; pass that app's DIR", "types", "generate", "-s", "x")

	usage := t.TempDir()
	t.Chdir(usage)
	run(t, "is not a directory", "check", "missing-dir")
	run(t, "takes one SERVER and nothing else", "types", "generate", "--contract", "a", "-s", "b")
	run(t, "--output writes a --contract document", "types", "generate", "-o", "contract.json")
	testfiles.Write(t, usage, map[string]string{"package.json": `{"dependencies":{"holon-sh":"^0.0.1"}}`})
	run(t, "holon-sh is not installed", "check")
	testfiles.Write(t, usage, map[string]string{
		"node_modules/holon-sh/package.json": `{"name":"holon-sh"}`,
		"server.json":                        `{"name":"example.com/checkout","version":"1.0.0","description":"Checkout"` + requiresOrders,
	})
	run(t, "example.com/orders@1.0.0", "types", "generate")
}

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
		t.Chdir(t.TempDir())
		run(t, test.err, append([]string{"init"}, test.args...)...)
		if files, err := os.ReadDir("."); err != nil || len(files) != 0 {
			t.Fatalf("%v wrote files: %v, %v", test.args, files, err)
		}
	}
}

func TestCheckAndContract(t *testing.T) {
	dir := t.TempDir()
	testfiles.Write(t, dir, map[string]string{"holon.yaml": "apps:\n- {name: orders, path: orders}\n", "orders/server.json": ordersDescriptor, "orders/server.py": pythonServer})
	if out := run(t, "", "types", "check", dir); strings.Contains(out, "orders: read: ") {
		t.Errorf("types check printed %q", out)
	}
	if out := run(t, "", "check", dir); !strings.Contains(out, "orders: read: ") {
		t.Errorf("check printed %q, want findings in read", out)
	}
	output := run(t, "", "types", "generate", "--contract", filepath.Join(dir, "orders/server.py"))
	var metadata typegen.Metadata
	if err := json.Unmarshal([]byte(output), &metadata); err != nil || metadata.Identity.Name != "example.com/orders" || metadata.Schema == nil || len(metadata.Schema.Tools) != 1 || metadata.Schema.Tools[0].Name != "read" {
		t.Fatalf("provider contract = %s, %v", output, err)
	}
	committed := filepath.Join(dir, "orders", typegen.ContractFile)
	if printed := run(t, "", "types", "generate", "--contract", filepath.Join(dir, "orders"), "-o", committed); printed != "" {
		t.Fatalf("-o also printed %s", printed)
	}
	if data, err := os.ReadFile(committed); err != nil || string(data) != output {
		t.Fatalf("committed contract = %s, %v", data, err)
	}
}

func ordersServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "example.com/orders", Version: "1.2.0"}, &mcp.ServerOptions{Instructions: "Look orders up by id."})
	schema := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"},"count":{"type":"integer"}},"required":["id"]}`)
	server.AddTool(&mcp.Tool{Name: "read", Description: "Read an order.\nMore detail.", InputSchema: schema}, func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args map[string]any
		if err := json.Unmarshal(r.Params.Arguments, &args); err != nil {
			return nil, err
		}
		return &mcp.CallToolResult{StructuredContent: args, IsError: args["id"] == "0", Content: []mcp.Content{&mcp.TextContent{Text: "unused"}}}, nil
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
		t.Errorf("list printed resources:\n%s", got)
	}
	for _, tc := range []struct {
		code    int64
		wantErr string
	}{
		{jsonrpc.CodeMethodNotFound, ""},
		{jsonrpc.CodeInternalError, "template listing failed"},
	} {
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
		s := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
		t.Cleanup(s.Close)
		out := run(t, tc.wantErr, "list", s.URL, "--json")
		if tc.wantErr == "" {
			var c struct {
				Resources         []struct{ Name string }
				ResourceTemplates []any
			}
			if err := json.Unmarshal([]byte(out), &c); err != nil || len(c.Resources) != 1 || c.Resources[0].Name != "orders" || c.ResourceTemplates == nil || len(c.ResourceTemplates) != 0 {
				t.Fatalf("unexpected catalog: %s", out)
			}
		}
	}
	dir := t.TempDir()
	testfiles.Write(t, dir, map[string]string{"server.json": `{"name":"example.com/shop","version":"0.1.0","description":"Shop","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"orders":{"url":"` + live.URL + `"}}}}}}`})
	t.Chdir(dir)
	if out := run(t, "", "call", "orders", "read", "id=A-1", "count=2"); out != "{\n  \"count\": 2,\n  \"id\": \"A-1\"\n}\n" {
		t.Errorf("call printed %s", out)
	}
	if out := run(t, "", "call", live.URL, "read", `--args={"id":"9","count":1}`, "count=3"); out != "{\n  \"count\": 3,\n  \"id\": \"9\"\n}\n" {
		t.Errorf("--args sent %s", out)
	}
	run(t, `has no tool "write"; it has read`, "call", live.URL, "write")
	run(t, "read returned an error", "call", live.URL, "read", `id="0"`)
}
