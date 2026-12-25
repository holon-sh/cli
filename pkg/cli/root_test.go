package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
	bindingServer    = "from mcp.server import MCPServer\nserver = MCPServer('db')\n@server.tool()\ndef bind() -> dict[str, object]:\n    return {}\n@server.tool()\ndef unbind() -> None:\n    pass\n"
	sdkServer        = "import { createMcpHandler, McpServer } from \"@modelcontextprotocol/server\";\nexport default createMcpHandler(() => new McpServer({ name: \"example.com/orders\", version: \"1.0.0\" }));\n"
	tsconfig         = `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":true,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext"}}`
	pythonServer     = "from mcp.server import MCPServer\nserver = MCPServer('provider')\n@server.tool()\ndef read(id: str) -> str:\n    return id\n"
)

// nodeModules holds the packages the TypeScript tooling installs, which tests link in place of an npm install.
var nodeModules, _ = filepath.Abs("../../tooling/typescript/node_modules")

var npmInstall = `#!/bin/sh
if [ "$1" = "install" ]; then
  mkdir -p node_modules/vite
  for entry in "` + nodeModules + `"/*; do
    name="$(basename "$entry")"
    if [ "$name" = "typescript-5" ]; then
      continue
    fi
    ln -s "$entry" "node_modules/$name"
  done
  printf '{"name":"vite","types":"index.d.ts"}\n' > node_modules/vite/package.json
  printf 'export function defineConfig(config: unknown): unknown;\n' > node_modules/vite/index.d.ts
fi
`

func run(t *testing.T, wantErr bool, args ...string) string {
	t.Helper()
	output, _ := runCLI(t, wantErr, args...)
	return output
}

func runCLI(t *testing.T, wantErr bool, args ...string) (string, error) {
	t.Helper()
	var output bytes.Buffer
	command := NewCommand("test", func(context.Context, string) (string, error) { return "signed-in", nil }, nil)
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

func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// programs puts scripts first on PATH.
func programs(t *testing.T, scripts map[string]string) {
	t.Helper()
	bin := t.TempDir()
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func link(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}

// clientFor reports whether holon types generate has written the app in dir a client for the server named name.
func clientFor(dir, name string) bool {
	return typegen.IsFile(filepath.Join(dir, "generated", "holon-sh", "tools", name, "index.d.mts"))
}

// writeCaller writes an app to dir whose TypeScript calls other servers.
func writeCaller(t *testing.T, dir, name, holon string) {
	t.Helper()
	testfiles.Write(t, dir, map[string]string{
		"server.json": descriptor(name, holon), "server.py": pythonServer, "tsconfig.json": tsconfig, ".gitignore": "node_modules\n",
		"package.json": `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
	})
	link(t, nodeModules, filepath.Join(dir, "node_modules"))
}

func runFails(t *testing.T, want string, args ...string) {
	t.Helper()
	if _, err := runCLI(t, true, args...); !strings.Contains(err.Error(), want) {
		t.Fatalf("%v = %v, want %q", args, err, want)
	}
}

func descriptor(name, holon string) string {
	return `{"name":"example.com/` + name + `","version":"1.0.0","description":"App","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{` + holon + `}}}}`
}

func TestProjectRunsForEachApp(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":         "apps:\n- {name: pricing, path: pricing}\n- {name: orders, path: orders}\n- {name: site, path: site}\n",
		"pricing/go.mod":     "module example.com/pricing\nrequire github.com/holon-sh/sdk-go v0.0.1\n",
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
	if output := run(t, false, "types", "check"); output != "pricing: run go vet ./... to type-check the Go code.\n" {
		t.Errorf("types check printed %q", output)
	}
	if output := run(t, false, "check"); !strings.Contains(output, "example.com/orders") || !strings.Contains(output, "provider") {
		t.Errorf("check printed %q, want mismatch between example.com/orders and provider", output)
	}
	run(t, true, "types", "generate")
	release()
	run(t, false, "types", "generate")
	run(t, true, "types", "generate", "-s", "x")
}

func TestSourceFlagWithProjectFile(t *testing.T) {
	root := tempDir(t)
	testfiles.Write(t, root, map[string]string{
		"orders/server.py":   pythonServer,
		"orders/server.json": ordersDescriptor,
		"shop/holon.yaml":    "apps:\n- {name: shop, path: \".\"}\n",
		"shop/package.json":  `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
		"shop/server.py":     pythonServer,
		"shop/server.json":   `{"name":"example.com/shop","version":"1.0.0","description":"Shop"}`,
		"shop/.gitignore":    "node_modules\n",
	})
	shop := filepath.Join(root, "shop")
	link(t, nodeModules, filepath.Join(shop, "node_modules"))
	t.Chdir(shop)
	run(t, false, "types", "generate", "-s", "../orders")
	if !clientFor(shop, "orders") {
		t.Fatal("no client for orders")
	}
	testfiles.Write(t, shop, map[string]string{
		"holon.yaml": "apps:\n- {name: shop, path: \".\"}\n- {name: orders, path: ../orders}\n",
	})
	run(t, false, "types", "generate", "-s", "../orders")

	testfiles.Write(t, root, map[string]string{"holon.yaml": "apps:\n- {name: shop, path: shop}\n"})
	runFails(t, "-s names one app's dependencies", "types", "generate", "-s", "../orders", root)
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

	parent := tempDir(t)
	shop := filepath.Join(parent, "shop")
	testfiles.Write(t, shop, map[string]string{
		"package.json": `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
		"server.py":    pythonServer,
		"server.json":  `{"name":"example.com/shop","version":"1.0.0","description":"Shop"}`,
		".gitignore":   "node_modules\n",
		"contracts/orders/" + typegen.ContractFile: output,
	})
	link(t, nodeModules, filepath.Join(shop, "node_modules"))
	t.Chdir(shop)
	run(t, false, "types", "generate", "-s", "orders=./contracts/orders")
	if !clientFor(shop, "orders") {
		t.Fatal("no client for orders")
	}
	if !clientFor(shop, "shop") {
		t.Fatal("no client for shop")
	}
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
		return &mcp.CallToolResult{StructuredContent: request.Params.Arguments, IsError: arguments["id"] == "0", Content: []mcp.Content{&mcp.TextContent{Text: "unused"}}}, nil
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
	if got := run(t, false, "call", "orders", "read", "id=A-1", "count=9007199254740993"); got != "{\n  \"count\": 9007199254740993,\n  \"id\": \"A-1\"\n}\n" {
		t.Errorf("call printed %s", got)
	}
	if got := run(t, false, "call", live.URL, "read", `--args={"id":"9","count":9007199254740993}`, "id=12e4567"); got != "{\n  \"count\": 9007199254740993,\n  \"id\": \"12e4567\"\n}\n" {
		t.Errorf("--args with an overriding pair sent %s", got)
	}
	run(t, true, "call", live.URL, "write")
	run(t, true, "call", live.URL, "read", `id="0"`)
}

func TestCallSignsInForAToolTheServerDoesNotList(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "example.com/orders", Version: "1.0.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "refund"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, map[string]bool, error) {
		return nil, map[string]bool{"refunded": true}, nil
	})
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			if method == "tools/list" {
				return &mcp.ListToolsResult{Tools: []*mcp.Tool{{Name: "read", InputSchema: json.RawMessage(`{"type":"object"}`)}}}, nil
			}
			return next(ctx, method, request)
		}
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if bytes.Contains(body, []byte(`"tools/call"`)) && r.Header.Get("Authorization") != "Bearer signed-in" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(live.Close)
	if got := run(t, false, "call", live.URL, "refund"); got != "{\n  \"refunded\": true\n}\n" {
		t.Errorf("call printed %s", got)
	}
	if _, err := runCLI(t, true, "call", live.URL, "write"); !strings.Contains(err.Error(), `unknown tool "write"; `+live.URL+` lists read`) {
		t.Errorf("calling a tool the server lacks = %v", err)
	}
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

func TestBindings(t *testing.T) {
	bindingDesc := descriptor("db", `"binding":true`)
	consumerDesc := func(holon string) string { return descriptor("consumer", holon) }

	standalone := t.TempDir()
	testfiles.Write(t, standalone, map[string]string{"server.json": bindingDesc})
	withoutUnbind, _, _ := strings.Cut(bindingServer, "@server.tool()\ndef unbind")
	for server, wantErr := range map[string]bool{bindingServer: false, withoutUnbind: true, strings.ReplaceAll(bindingServer, "bind()", "bind(app: str)"): true} {
		testfiles.Write(t, standalone, map[string]string{"server.py": server})
		run(t, wantErr, "check", standalone)
	}

	root := tempDir(t)
	t.Chdir(root)
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":                  "apps:\n- {name: db, path: db}\n- {name: orders, path: orders}\n- {name: binapp, path: binapp}\n- {name: consumer, path: consumer}\n",
		"db/server.json":              bindingDesc,
		"db/server.py":                bindingServer,
		"orders/server.json":          ordersDescriptor,
		"orders/server.py":            pythonServer,
		"binapp/server":               "compiled-binary",
		"consumer/server.json":        consumerDesc(`"requires":{"orders":{}},"bindings":["db","external-db"]`),
		"consumer/server/server.json": consumerDesc(`"requires":{"orders":{}}`),
		"consumer/server.py":          pythonServer,
		"consumer/.gitignore":         "node_modules\n",
		"consumer/package.json":       `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
		"consumer/tsconfig.json":      tsconfig,
	})
	link(t, nodeModules, filepath.Join(root, "consumer", "node_modules"))
	run(t, false, "types", "generate")
	if !clientFor(filepath.Join(root, "consumer"), "orders") {
		t.Fatal("no client for orders")
	}
	for _, excluded := range []string{"db", "external-db"} {
		if _, err := os.Stat(filepath.Join(root, "consumer", "generated", "holon-sh", "tools", excluded)); !os.IsNotExist(err) {
			t.Fatalf("binding %s generated a peer client: %v", excluded, err)
		}
	}
	run(t, false, "check")

	for _, tc := range []struct {
		name, contains string
		files          map[string]string
		remove         []string
	}{
		{"binding in requires", "is a binding", map[string]string{"consumer/server.json": consumerDesc(`"requires":{"db":{}}`)}, nil},
		{"non-binding in bindings", "is not a binding", map[string]string{"consumer/server.json": consumerDesc(`"bindings":["orders"]`)}, nil},
		{"binding with mount", "browser mount", map[string]string{"holon.yaml": "apps:\n- {name: db, path: db, mount: /db}\n- {name: orders, path: orders}\n- {name: consumer, path: consumer}\n", "consumer/server.json": consumerDesc(`"bindings":["db"]`)}, nil},
		{"nested binding missing server", "bind and unbind", map[string]string{"holon.yaml": "apps:\n- {name: db, path: db}\n- {name: orders, path: orders}\n", "db/server/server.json": bindingDesc}, []string{"db/server.json", "db/server.py"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, p := range tc.remove {
				if err := os.Remove(filepath.Join(root, p)); err != nil {
					t.Fatal(err)
				}
			}
			testfiles.Write(t, root, tc.files)
			for _, args := range [][]string{{"check"}, {"types", "check"}, {"types", "generate"}} {
				runFails(t, tc.contains, args...)
			}
		})
	}
}

func TestCheckRejectsMissingMcpServerPackage(t *testing.T) {
	dir := t.TempDir()
	testfiles.Write(t, dir, map[string]string{
		".gitignore":   "node_modules\n",
		"package.json": `{"type":"module"}`,
		"server.json":  ordersDescriptor,
		"server.ts":    sdkServer,
	})
	run(t, true, "check", dir)
	link(t, nodeModules, filepath.Join(dir, "node_modules"))
	run(t, true, "check", dir)
	testfiles.Write(t, dir, map[string]string{
		"package.json": `{"type":"module","dependencies":{"@modelcontextprotocol/server":"^2.3.1"}}`,
	})
	run(t, false, "check", dir)
	for _, name := range []string{"server.json", "server.ts"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	testfiles.Write(t, dir, map[string]string{"holon.yaml": "origin: acme.holon.tools\n"})
	runFails(t, "no apps found", "check", dir)
	testfiles.Write(t, dir, map[string]string{"server/server.json": ordersDescriptor, "server/server.ts": sdkServer})
	run(t, false, "check", dir)

	ws := t.TempDir()
	testfiles.Write(t, ws, map[string]string{
		"package.json":                          `{"private":true,"workspaces":["packages/*"],"dependencies":{"@modelcontextprotocol/server":"^2.3.1"}}`,
		"packages/mcp-handler/package.json":     `{"type":"module","exports":{".":"./index.ts"}}`,
		"packages/mcp-handler/index.ts":         "export { default } from \"./sub/handler.ts\";\n",
		"packages/mcp-handler/sub/package.json": `{"type":"module"}`,
		"packages/mcp-handler/sub/handler.ts":   sdkServer,
		"packages/api/.gitignore":               "node_modules\n",
		"packages/api/package.json":             `{"type":"module","scripts":{"start":"node server.ts"}}`,
		"packages/api/server.json":              ordersDescriptor,
		"packages/api/server.ts":                sdkServer,
	})
	link(t, nodeModules, filepath.Join(ws, "node_modules"))
	if err := os.MkdirAll(filepath.Join(ws, "packages", "api", "node_modules", "@acme"), 0o755); err != nil {
		t.Fatal(err)
	}
	link(t, filepath.Join(ws, "packages", "mcp-handler"), filepath.Join(ws, "packages", "api", "node_modules", "@acme", "mcp-handler"))
	apiDir := filepath.Join(ws, "packages", "api")
	run(t, true, "check", apiDir)
	for _, step := range []struct {
		name, content string
		wantErr       bool
	}{
		{"api/package.json", `{"type":"module","dependencies":{"@acme/mcp-handler":"*"}}`, true},
		{"api/server.ts", "export { default } from \"@acme/mcp-handler\";\n", true},
		{"api/server.ts", "export { default } from \"../mcp-handler/sub/handler.ts\";\n", true},
		{"mcp-handler/package.json", `{"type":"module","exports":{".":"./index.ts"},"dependencies":{"@modelcontextprotocol/server":"^2.3.1"}}`, false},
		{"api/server.ts", "export { default } from \"@acme/mcp-handler\";\n", false},
	} {
		testfiles.Write(t, filepath.Join(ws, "packages"), map[string]string{step.name: step.content})
		run(t, step.wantErr, "check", apiDir)
	}
}

func TestCheckValidatesManifest(t *testing.T) {
	validDigest := "ghcr.io/example/orders@sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, file, manifest, wantErr string
		flagFile                      bool
	}{
		{"obsolete root field", "holon.yml", "access: public\napps:\n- name: orders\n  path: orders\n", "access", false},
		{"unpinned image", "holon.yaml", "apps:\n- name: orders\n  image: ghcr.io/example/orders:latest\n", ".image", false},
		{"descriptor without image", "holon.yaml", "apps:\n- name: orders\n  path: orders\n  descriptor: orders/server.json\n", ".descriptor", false},
		{"both path and image", "holon.yaml", "apps:\n- name: orders\n  path: orders\n  image: " + validDigest + "\n", "apps.0", false},
		{"invalid origin", "holon.yaml", "origin: http://bad/path\napps:\n- name: orders\n  path: orders\n", "origin", false},
		{"duplicate app names", "holon.yaml", "apps:\n- name: orders\n  path: orders\n- name: orders\n  path: orders\n  mount: /other\n", ".name", false},
		{"invalid mount", "holon.yaml", "apps:\n- name: orders\n  path: orders\n  mount: bad\n", "mount", false},
		{"empty manifest", "holon.yaml", "{}\n", "origin or at least one app", false},
		{"custom -f valid path manifest", "custom.yaml", "apps:\n- name: orders\n  path: orders\n", "", true},
		{"valid image-only manifest", "holon.yaml", "apps:\n- name: orders\n  image: " + validDigest + "\n  descriptor: orders/server.json\n", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			testfiles.Write(t, root, map[string]string{
				tc.file:              tc.manifest,
				"orders/server.py":   pythonServer,
				"orders/server.json": ordersDescriptor,
			})
			args := []string{"check", root}
			if tc.flagFile {
				args = []string{"check", "-f", filepath.Join(root, tc.file)}
			}
			_, err := runCLI(t, tc.wantErr != "", args...)
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("check err = %v, want %q", err, tc.wantErr)
			}
		})
	}
	root := t.TempDir()
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":         "apps:\n- name: orders\n  image: " + validDigest + "\n  descriptor: bad-transport.json\n",
		"bad-transport.json": `{"name":"example.com/orders","version":"1.0.0","description":"Orders","packages":[{"registryType":"oci","transport":{"type":"streamable-http","url":"http://localhost:3000/"}}]}`,
		"target.json":        ordersDescriptor,
		"real.yaml":          "apps:\n- name: orders\n  image: " + validDigest + "\n  descriptor: target.json\n",
	})
	run(t, true, "check", root)
	link(t, filepath.Join(root, "target.json"), filepath.Join(root, "link.json"))
	testfiles.Write(t, root, map[string]string{
		"holon.yaml": "apps:\n- name: orders\n  image: " + validDigest + "\n  descriptor: link.json\n",
	})
	run(t, true, "check", root)
	link(t, filepath.Join(root, "real.yaml"), filepath.Join(root, "link.yaml"))
	run(t, true, "check", "-f", filepath.Join(root, "link.yaml"))
	run(t, true, "check", "-f", filepath.Join(root, "real.yaml"), root)
	nested := t.TempDir()
	testfiles.Write(t, nested, map[string]string{
		"holon.yaml":                "apps:\n- name: orders\n  path: orders\n",
		"orders/server/server.py":   pythonServer,
		"orders/server/server.json": `{"name":"example.com/orders","version":"1.0.0","description":"Orders","packages":[{"registryType":"npm","identifier":"orders","transport":{"type":"stdio"}}]}`,
	})
	run(t, false, "check", nested)
}

func TestCheckRejectsMissingGoServerEntry(t *testing.T) {
	sdkMod := "module example.com/orders\nrequire github.com/holon-sh/sdk-go v0.0.1\n"
	mcpMod := "module example.com/orders\nrequire github.com/modelcontextprotocol/go-sdk v1.0.0\n"
	cmdServer := "package main\nimport holon \"github.com/holon-sh/sdk-go\"\nvar app = holon.MustNewApp(holon.AppConfig{})\nfunc main() {}\n"
	cmdMCP := "package main\nimport \"github.com/modelcontextprotocol/go-sdk/mcp\"\nfunc main() { _ = mcp.NewServer(nil, nil) }\n"

	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{
			name:  "sdk-go app under cmd/server/main.go",
			files: map[string]string{"go.mod": sdkMod, "cmd/server/main.go": cmdServer},
			want:  "cmd/server/main.go",
		},
		{
			name:  "go-sdk app under cmd/server/main.go",
			files: map[string]string{"go.mod": mcpMod, "cmd/server/main.go": cmdMCP},
			want:  "cmd/server/main.go",
		},
		{
			name:  "go app with server.json and no server.go",
			files: map[string]string{"go.mod": sdkMod, "server.json": ordersDescriptor},
			want:  "expected server.go",
		},
		{
			name: "workspace manifest with broken Go path app",
			files: map[string]string{
				"holon.yaml":                "apps:\n- {name: orders, path: orders}\n",
				"orders/go.mod":             mcpMod,
				"orders/cmd/server/main.go": cmdMCP,
			},
			want: "cmd/server/main.go",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testfiles.Write(t, dir, tc.files)
			if _, err := runCLI(t, true, "check", dir); !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "server.go") {
				t.Fatalf("check err = %v, want %q and server.go", err, tc.want)
			}
		})
	}

	t.Run("pure Go client without server.json passes", func(t *testing.T) {
		dir := t.TempDir()
		testfiles.Write(t, dir, map[string]string{
			"go.mod":                    sdkMod,
			"client.go":                 "package client\nimport holon \"github.com/holon-sh/sdk-go\"\nvar _ = holon.Connect\n",
			"docs.go":                   "package client\n// Servers call mcp.NewServer(nil, nil).\nconst help = \"holon.NewApp(config)\"\n",
			"examples/orders/go.mod":    mcpMod,
			"examples/orders/server.go": cmdMCP,
			"web/demo.go":               "//go:build demo\n\npackage web\nimport holon \"github.com/holon-sh/sdk-go\"\nvar _ = holon.MustNewApp\n",
		})
		run(t, false, "check", dir)
	})
}

func TestInitGoScaffoldsSourceAppWithTypedPage(t *testing.T) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	repository, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	programs(t, map[string]string{
		"go": `#!/bin/sh
case "$1" in
get) sed 's|^module .*|module orders|' "` + repository + `/go.mod" > go.mod && cp "` + repository + `/go.sum" . ;;
build) exec "` + goTool + `" "$@" ;;
esac
`,
		"npm": npmInstall,
	})

	workspace := tempDir(t)
	testfiles.Write(t, workspace, map[string]string{
		"holon.yaml": "apps:\n  - name: existing\n    path: existing\n",
	})
	t.Chdir(workspace)
	out := run(t, false, "init", "orders", "--lang", "go", "--name", "io.github.acme/orders")
	if !strings.Contains(out, "holon dev orders\n") {
		t.Errorf("workspace init output:\n%s", out)
	}
	if got := testfiles.Read(t, workspace, "holon.yaml"); !strings.Contains(got, "path: orders") {
		t.Fatalf("Go init did not list orders in holon.yaml:\n%s", got)
	}
	run(t, false, "check", filepath.Join(workspace, "orders"))
	run(t, false, "types", "check", filepath.Join(workspace, "orders"))
	page := testfiles.Read(t, filepath.Join(workspace, "orders"), "ui/main.ts")
	testfiles.Write(t, filepath.Join(workspace, "orders"), map[string]string{
		"ui/main.ts": strings.Replace(page, "app.greet(", "app.great(", 1),
	})
	run(t, true, "types", "check", filepath.Join(workspace, "orders"))
}

func TestInitBesideEachManifest(t *testing.T) {
	programs(t, map[string]string{
		"uv": `#!/bin/sh
if [ "$1" = "lock" ]; then
  printf 'version = 1\n' > uv.lock
fi
`,
		"npm": npmInstall,
	})
	// As on macOS, the temporary directory is a symlink.
	temporary := filepath.Join(t.TempDir(), "temporary")
	link(t, t.TempDir(), temporary)
	t.Setenv("TMPDIR", temporary)

	const originOnly, apps = "origin: acme.holon.tools\n", "apps:\n  - name: first\n    path: first\n"
	for _, tc := range []struct{ name, manifest, dir, language, next, wantManifest string }{
		{"alone", "", "my-app", "py", "  cd my-app\n  holon dev\n", ""},
		{"beside a holon.yaml that lists no apps", originOnly, "my-app", "ts", "  holon dev my-app\n", originOnly},
		{"deeper than holon dev looks", originOnly, "services/orders", "ts", "  holon dev orders=services/orders\n", originOnly},
		{"beside a holon.yaml that lists apps", apps, "second", "ts", "  holon dev second\n", apps + "  - name: second\n    path: second\n"},
		{"beside a holon.yaml with an empty apps list", "apps: []\n", "second", "ts", "  holon dev second\n", "apps:\n  - name: second\n    path: second\n"},
		{"beside a holon.yaml with an origin and an empty apps list", originOnly + "apps: []\n", "second", "ts", "  holon dev second\n", originOnly + "apps: []\n"},
		{"beside a holon.yaml with an apps key alone", "apps:\n", "second", "ts", "  holon dev second\n", "apps:\n  - name: second\n    path: second\n"},
		{"beside a holon.yaml that already lists the app", "apps:\n  - {name: second, path: ./second}\n", "second", "ts", "  holon dev second\n", "apps:\n  - {name: second, path: ./second}\n"},
		{"in place", originOnly, ".", "py", "  holon dev\n", originOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := filepath.Join(t.TempDir(), "project")
			if err := os.Mkdir(project, 0o755); err != nil {
				t.Fatal(err)
			}
			t.Chdir(project)
			if tc.manifest != "" {
				testfiles.Write(t, ".", map[string]string{"holon.yaml": tc.manifest})
			}
			if next := run(t, false, "init", tc.dir, "--lang", tc.language); next != "Next:\n"+tc.next {
				t.Errorf("init printed %s", next)
			}
			if manifest, err := os.ReadFile("holon.yaml"); string(manifest) != tc.wantManifest || (err == nil) != (tc.wantManifest != "") {
				t.Errorf("holon.yaml = %q, %v", manifest, err)
			}
			if tc.dir != "." && ProjectFile(tc.dir) != "" {
				t.Errorf("init wrote %s", ProjectFile(tc.dir))
			}
			run(t, false, "check", tc.dir)
		})
	}
	t.Chdir(t.TempDir())
	testfiles.Write(t, ".", map[string]string{"holon.yaml": apps + "---\nnotes: keep\n"})
	if _, err := runCLI(t, true, "init", "second", "--lang", "ts"); !strings.Contains(err.Error(), "could not add second") {
		t.Fatalf("init beside a holon.yaml with two documents = %v", err)
	}
	testfiles.Write(t, ".", map[string]string{"holon.yaml": "apps:\n  - name: taken\n    path: elsewhere\n"})
	run(t, true, "init", "taken", "--lang", "ts")
}

func TestProjectWithoutAnAppsList(t *testing.T) {
	for _, manifest := range []map[string]string{{".git/HEAD": "ref: refs/heads/main\n"}, {"holon.yaml": "origin: https://example.com\n"}} {
		t.Run(fmt.Sprint(manifest), func(t *testing.T) {
			root := tempDir(t)
			alpha, site := filepath.Join(root, "alpha"), filepath.Join(root, "site")
			testfiles.Write(t, root, manifest)
			writeCaller(t, alpha, "alpha", `"requires":{"beta":{}}`)
			testfiles.Write(t, root, map[string]string{
				"beta/server.py":      strings.Replace(pythonServer, "'provider'", "'example.com/beta', version='1.0.0', description='Beta'", 1),
				"beta/pyproject.toml": "[project]\ndependencies = [\"mcp>=2.4\"]\n",
				"site/server.js":      "import { apps } from \"#holon-sh\";\n",
				"site/package.json":   `{"private":true,"dependencies":{"@modelcontextprotocol/server":"^2.6.0","holon-sh":"^0.0.1"}}`,
				"site/tsconfig.json":  tsconfig,
			})
			link(t, nodeModules, filepath.Join(site, "node_modules"))
			t.Chdir(root)
			run(t, false, "types", "generate", "site", "-s", "beta=./beta")
			generatesBeta := func(args ...string) {
				t.Helper()
				if err := os.RemoveAll(filepath.Join(alpha, "generated")); err != nil {
					t.Fatal(err)
				}
				run(t, false, append([]string{"types", "generate"}, args...)...)
				if !clientFor(alpha, "beta") {
					t.Fatal("alpha has no client for beta")
				}
			}
			generatesBeta()
			if !clientFor(site, "beta") {
				t.Fatal("site lost its client for beta")
			}
			run(t, false, "check")
			runFails(t, "-s names one app's dependencies", "types", "generate", "-s", "./beta")
			testfiles.Write(t, root, map[string]string{
				"package.json": `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`, "tsconfig.json": tsconfig, "page.ts": "export const total: number = \"\";\n",
			})
			link(t, nodeModules, filepath.Join(root, "node_modules"))
			run(t, false, "types", "generate", "-s", "beta=./beta")
			run(t, false, "types", "generate")
			if !clientFor(root, "beta") {
				t.Fatal("the website at the root has no client for beta")
			}
			runFails(t, "does not type-check", "check")
			generatesBeta("alpha")
			t.Chdir(alpha)
			generatesBeta()
			run(t, false, "check")
			run(t, false, "types", "generate", "-s", "../beta")
			testfiles.Write(t, root, map[string]string{
				"db/server.json": descriptor("db", `"binding":true`), "db/server.py": bindingServer, "alpha/server.json": descriptor("alpha", `"requires":{"db":{}}`),
			})
			runFails(t, "is a binding", "check")
			t.Chdir(root)
			runFails(t, "is a binding", "check")
		})
	}

	helper := map[string]string{"server.json": descriptor("helper", ""), "server.py": pythonServer}
	repo := map[string]string{".git/HEAD": "ref: refs/heads/main\n"}
	for _, tc := range []struct {
		name, dir, app, requires string
		files                    map[string]map[string]string
		client, wantErr          string
	}{
		{name: "an app is named by its descriptor", dir: "checkout-123", app: "orders", client: "orders"},
		{name: "an app in a checkout is named by its folder", dir: "orders", app: "billing", files: map[string]map[string]string{"": repo}, client: "orders"},
		{name: "an app finds a sibling deep in a checkout", dir: "apps/web", app: "web", requires: `"requires":{"helper":{}}`, files: map[string]map[string]string{"": repo, "apps/helper": helper}, client: "helper"},
		{name: "a sibling in another checkout is not found", dir: "mine", app: "orders", requires: `"requires":{"helper":{}}`, files: map[string]map[string]string{"mine": repo, "helper": helper, "helper/.": repo}, wantErr: "dependency helper has no server"},
		{name: "a folder in an app is not an app", app: "web", requires: `"requires":{"helper":{}}`, files: map[string]map[string]string{"helper": helper}, wantErr: "dependency helper has no server"},
		{name: "a broken holon.yaml above the app is reported", dir: "alpha", app: "alpha", files: map[string]map[string]string{"": {"holon.yaml": "origin: [invalid\n"}}, wantErr: "holon.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := tempDir(t)
			for dir, files := range tc.files {
				testfiles.Write(t, filepath.Join(root, dir), files)
			}
			dir := filepath.Join(root, tc.dir)
			writeCaller(t, dir, tc.app, tc.requires)
			t.Chdir(dir)
			if tc.wantErr != "" {
				runFails(t, tc.wantErr, "types", "generate")
				return
			}
			run(t, false, "types", "generate")
			if !clientFor(dir, tc.client) {
				t.Fatalf("no client for %s", tc.client)
			}
			run(t, false, "check")
		})
	}
}
