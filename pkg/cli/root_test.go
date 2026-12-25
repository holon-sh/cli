package cli

import (
	"bytes"
	"context"
	"encoding/json"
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
	command := NewCommand("test", func(context.Context, string) (string, error) { return "signed-in", nil })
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

func TestProjectBesideAnImageOnlyManifest(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "orders")
	testfiles.Write(t, dir, map[string]string{
		"holon.yaml":  "apps:\n- {name: orders, image: \"ghcr.io/example/orders@sha256:" + strings.Repeat("a", 64) + "\"}\n",
		"server.py":   pythonServer,
		"server.json": ordersDescriptor,
	})
	if output := run(t, false, "check", dir); !strings.Contains(output, "provider") {
		t.Errorf("check printed %q, want the server's findings", output)
	}
	testfiles.Write(t, dir, map[string]string{"go.mod": "module example.com/orders\nrequire github.com/holon-sh/sdk-go v0.0.1\n"})
	run(t, false, "types", "generate", dir)
	if output := run(t, false, "types", "check", dir); output != "orders: run go vet ./... to type-check the Go code.\n" {
		t.Errorf("types check printed %q", output)
	}
}

func TestSourceFlagWithProjectFile(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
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
	if err := os.Symlink(nodeModules, filepath.Join(shop, "node_modules")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(shop)
	run(t, false, "types", "generate", "-s", "../orders")
	if _, err := os.Stat(filepath.Join(shop, "generated", "holon-sh", "tools", "orders", "index.mjs")); err != nil {
		t.Fatalf("orders client not generated: %v", err)
	}
	testfiles.Write(t, shop, map[string]string{
		"holon.yaml": "apps:\n- {name: shop, path: \".\"}\n- {name: orders, path: ../orders}\n",
	})
	run(t, false, "types", "generate", "-s", "../orders")

	testfiles.Write(t, root, map[string]string{"holon.yaml": "apps:\n- {name: shop, path: shop}\n"})
	if _, err := runCLI(t, true, "types", "generate", "-s", "../orders", root); !strings.Contains(err.Error(), "-s names one app's dependencies") {
		t.Fatalf("err = %v, want -s rejection", err)
	}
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

	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	shop := filepath.Join(parent, "shop")
	testfiles.Write(t, shop, map[string]string{
		"package.json":                             `{"name":"@acme/orders","private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
		"server/server.py":                         pythonServer,
		"server/server.json":                       `{"name":"example.com/shop","version":"1.0.0","description":"Shop"}`,
		".gitignore":                               "node_modules\n",
		"contracts/orders/" + typegen.ContractFile: output,
	})
	if err := os.Symlink(nodeModules, filepath.Join(shop, "node_modules")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(shop)
	run(t, false, "types", "generate", "-s", "orders=./contracts/orders")
	if _, err := os.Stat(filepath.Join(shop, "generated", "holon-sh", "tools", "orders", "index.mjs")); err != nil {
		t.Fatalf("vendored contract dir did not generate orders client: %v", err)
	}
	if _, err := os.Stat(filepath.Join(shop, "generated", "holon-sh", "tools", "shop", "index.d.mts")); err != nil {
		t.Fatalf("vendored contract dir overwrote own server: %v", err)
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

func TestBindings(t *testing.T) {
	bindingDesc := `{"name":"example.com/db","version":"1.0.0","description":"DB","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"binding":true}}}}`
	validBinding := "from mcp.server import MCPServer\nserver = MCPServer('db')\n@server.tool()\ndef bind() -> dict[str, object]:\n    return {}\n@server.tool()\ndef unbind() -> None:\n    pass\n"
	invalidBinding := "from mcp.server import MCPServer\nserver = MCPServer('db')\n@server.tool()\ndef bind() -> dict[str, object]:\n    return {}\n"
	legacyBinding := "from mcp.server import MCPServer\nserver = MCPServer('db')\n@server.tool()\ndef bind(app: str, session: str) -> dict[str, object]:\n    return {}\n@server.tool()\ndef unbind(app: str, session: str) -> None:\n    pass\n"
	consumerDesc := func(holon string) string {
		return `{"name":"example.com/consumer","version":"1.0.0","description":"Consumer","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{` + holon + `}}}}`
	}

	standalone := t.TempDir()
	testfiles.Write(t, standalone, map[string]string{"server.json": bindingDesc, "server.py": validBinding})
	run(t, false, "check", standalone)
	testfiles.Write(t, standalone, map[string]string{"server.py": invalidBinding})
	run(t, true, "check", standalone)
	testfiles.Write(t, standalone, map[string]string{"server.py": legacyBinding})
	run(t, true, "check", standalone)

	image := t.TempDir()
	testfiles.Write(t, image, map[string]string{
		"server.json": strings.Replace(bindingDesc, `"DB"`, `"`+strings.Repeat("DB", 60)+`"`, 1),
		"holon.yaml":  "apps:\n- name: db\n  descriptor: server.json\n  image: ghcr.io/example/db@sha256:" + strings.Repeat("a", 64) + "\n",
	})
	run(t, false, "check", image)
	testfiles.Write(t, image, map[string]string{
		"go.mod":      "module example.com/db\nrequire github.com/holon-sh/sdk-go v0.0.1\n",
		"server.json": bindingDesc,
	})
	run(t, false, "check", image)
	if err := os.Remove(filepath.Join(image, "holon.yaml")); err != nil {
		t.Fatal(err)
	}
	run(t, true, "check", image)
	if err := os.Remove(filepath.Join(image, "server.json")); err != nil {
		t.Fatal(err)
	}
	testfiles.Write(t, image, map[string]string{"server/server.json": bindingDesc})
	run(t, true, "check", image)

	if venv, err := filepath.Abs("../../tooling/python/.venv"); err == nil {
		if _, err := os.Stat(filepath.Join(venv, "bin", "python")); err == nil {
			fresh := t.TempDir()
			if err := os.Symlink(venv, filepath.Join(fresh, ".venv")); err != nil {
				t.Fatal(err)
			}
			testfiles.Write(t, fresh, map[string]string{
				".gitignore":     ".venv\nholon/\n",
				"pyproject.toml": "[project]\nname = \"db\"\nversion = \"1\"\ndependencies = [\"holon-sh\"]\n",
				"server.json":    bindingDesc,
				"server.py":      "from holon.context import IdentityClaims\nfrom mcp.server import MCPServer\nserver = MCPServer('example.com/db')\nCLAIMS: IdentityClaims = {'name': 'db'}\n@server.tool()\ndef bind() -> dict[str, object]:\n    return {}\n@server.tool()\ndef unbind() -> None:\n    pass\n",
			})
			run(t, false, "check", fresh)
			run(t, false, "types", "check", fresh)
			testfiles.Write(t, fresh, map[string]string{
				"server.json": consumerDesc(`"requires":{"orders":{}}`),
			})
			for _, args := range [][]string{{"check", fresh}, {"types", "check", fresh}} {
				if _, err := runCLI(t, true, args...); !strings.Contains(err.Error(), "has no generated clients; run holon types generate") {
					t.Fatalf("%v err = %v, want missing-clients error", args, err)
				}
			}
		}
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":                  "apps:\n- {name: db, path: db}\n- {name: orders, path: orders}\n- {name: binapp, path: binapp}\n- {name: consumer, path: consumer}\n",
		"db/server.json":              bindingDesc,
		"db/server.py":                validBinding,
		"orders/server.json":          ordersDescriptor,
		"orders/server.py":            pythonServer,
		"binapp/server":               "compiled-binary",
		"consumer/server.json":        consumerDesc(`"requires":{"orders":{}},"bindings":["db","external-db"]`),
		"consumer/server/server.json": consumerDesc(`"requires":{"orders":{}}`),
		"consumer/server.py":          pythonServer,
		"consumer/.gitignore":         "node_modules\n",
		"consumer/package.json":       `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
		"consumer/tsconfig.json":      `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":true,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext"}}`,
	})
	if err := os.Symlink(nodeModules, filepath.Join(root, "consumer", "node_modules")); err != nil {
		t.Fatal(err)
	}
	run(t, false, "types", "generate")
	if _, err := os.Stat(filepath.Join(root, "consumer", "generated", "holon-sh", "tools", "orders", "index.mjs")); err != nil {
		t.Fatalf("orders client not generated: %v", err)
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
				if _, err := runCLI(t, true, args...); !strings.Contains(err.Error(), tc.contains) {
					t.Fatalf("%v err = %v, want %q", args, err, tc.contains)
				}
			}
		})
	}
}

func TestCheckRejectsMissingMcpServerPackage(t *testing.T) {
	sdkServer := "import { createMcpHandler, McpServer } from \"@modelcontextprotocol/server\";\nexport default createMcpHandler(() => new McpServer({ name: \"example.com/orders\", version: \"1.0.0\" }));\n"
	dir := t.TempDir()
	testfiles.Write(t, dir, map[string]string{
		".gitignore":   "node_modules\n",
		"package.json": `{"type":"module"}`,
		"server.json":  ordersDescriptor,
		"server.ts":    sdkServer,
	})
	run(t, true, "check", dir)
	if err := os.Symlink(nodeModules, filepath.Join(dir, "node_modules")); err != nil {
		t.Fatal(err)
	}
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
	testfiles.Write(t, dir, map[string]string{
		"server/server.json": ordersDescriptor,
		"server/server.ts":   sdkServer,
	})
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
	if err := os.Symlink(nodeModules, filepath.Join(ws, "node_modules")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "packages", "api", "node_modules", "@acme"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(ws, "packages", "mcp-handler"), filepath.Join(ws, "packages", "api", "node_modules", "@acme", "mcp-handler")); err != nil {
		t.Fatal(err)
	}
	apiDir := filepath.Join(ws, "packages", "api")
	run(t, true, "check", apiDir)
	testfiles.Write(t, ws, map[string]string{
		"packages/api/package.json": `{"type":"module","dependencies":{"@acme/mcp-handler":"*"}}`,
		"packages/api/server.ts":    "export { default } from \"@acme/mcp-handler\";\n",
	})
	run(t, true, "check", apiDir)
	testfiles.Write(t, ws, map[string]string{
		"packages/api/server.ts": "export { default } from \"../mcp-handler/sub/handler.ts\";\n",
	})
	run(t, true, "check", apiDir)
	testfiles.Write(t, ws, map[string]string{
		"packages/mcp-handler/package.json": `{"type":"module","exports":{".":"./index.ts"},"dependencies":{"@modelcontextprotocol/server":"^2.3.1"}}`,
	})
	run(t, false, "check", apiDir)
	testfiles.Write(t, ws, map[string]string{
		"packages/api/server.ts": "export { default } from \"@acme/mcp-handler\";\n",
	})
	run(t, false, "check", apiDir)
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
		"holon.yaml":       "apps:\n- name: orders\n  image: " + validDigest + "\n  descriptor: bad-transport.json\n",
		"bad-transport.json": `{"name":"example.com/orders","version":"1.0.0","description":"Orders","packages":[{"registryType":"oci","transport":{"type":"streamable-http","url":"http://localhost:3000/"}}]}`,
		"target.json":      ordersDescriptor,
		"real.yaml":        "apps:\n- name: orders\n  image: " + validDigest + "\n  descriptor: target.json\n",
	})
	run(t, true, "check", root)
	if err := os.Symlink(filepath.Join(root, "target.json"), filepath.Join(root, "link.json")); err != nil {
		t.Fatal(err)
	}
	testfiles.Write(t, root, map[string]string{
		"holon.yaml": "apps:\n- name: orders\n  image: " + validDigest + "\n  descriptor: link.json\n",
	})
	run(t, true, "check", root)
	if err := os.Symlink(filepath.Join(root, "real.yaml"), filepath.Join(root, "link.yaml")); err != nil {
		t.Fatal(err)
	}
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

func TestInitGoScaffoldsDockerfileAndImageInstructions(t *testing.T) {
	bin := t.TempDir()
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	repository, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"go": `#!/bin/sh
case "$1" in
get) sed 's|^module .*|module orders|' "` + repository + `/go.mod" > go.mod && cp "` + repository + `/go.sum" . ;;
build) exec "` + goTool + `" "$@" ;;
esac
`,
		"npm": npmInstall,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	workspace := t.TempDir()
	initialManifest := "apps:\n  - name: existing\n    path: existing\n"
	testfiles.Write(t, workspace, map[string]string{
		"holon.yaml":          initialManifest,
		"orders/go.mod":       "module orders\n",
		"orders/package.json": `{"name":"@acme/orders-web","private":true}`,
	})
	t.Chdir(workspace)
	out := run(t, false, "init", "orders", "--lang", "go", "--name", "io.github.acme/orders")
	for _, want := range []string{"docker build -t <registry>/orders-web orders", "name: orders-web\n", "image: <registry>/orders-web@sha256:<digest>"} {
		if !strings.Contains(out, want) {
			t.Errorf("workspace init output missing %q:\n%s", want, out)
		}
	}
	if got := testfiles.Read(t, workspace, "holon.yaml"); got != initialManifest {
		t.Fatalf("Go init modified workspace holon.yaml:\n%s", got)
	}

	command := func(dir, name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
		return string(out)
	}
	testfiles.Write(t, "orders", map[string]string{"holon.yaml": "apps:\n- name: orders-web\n  image: ghcr.io/example/orders@sha256:" + strings.Repeat("a", 64) + "\n"})
	command("orders", "git", "init")
	command("orders", "git", "add", "-A")
	command("orders", "git", "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "orders")
	command(".", "git", "clone", "orders", "checkout")
	command("checkout", "npm", "install")
	run(t, false, "types", "check", "checkout")
	run(t, false, "types", "generate", "checkout")
	if changed := command("checkout", "git", "status", "--porcelain"); changed != "" {
		t.Errorf("generating in a clone changed:\n%s", changed)
	}
	page := testfiles.Read(t, "checkout", "ui/main.ts")
	testfiles.Write(t, "checkout", map[string]string{"ui/main.ts": strings.Replace(page, "tools.greet(", "tools.great(", 1)})
	run(t, true, "types", "check", "checkout")
}

func TestInitOmitsManifestUnlessAppsListExists(t *testing.T) {
	bin := t.TempDir()
	for name, script := range map[string]string{
		"uv": `#!/bin/sh
if [ "$1" = "lock" ]; then
  printf 'version = 1\n' > uv.lock
fi
`,
		"npm": npmInstall,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	standalone, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(standalone)
	out := run(t, false, "init", "my-app", "--lang", "py")
	if !strings.Contains(out, "cd my-app") || !strings.Contains(out, "holon dev") {
		t.Fatalf("standalone init output:\n%s", out)
	}
	for _, p := range []string{filepath.Join(standalone, "holon.yaml"), filepath.Join(standalone, "my-app", "holon.yaml")} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("init unexpectedly wrote %s: %v", p, err)
		}
	}
	run(t, false, "check", filepath.Join(standalone, "my-app"))

	originOnly, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const originManifest = "origin: chakra.holon.tools\n"
	testfiles.Write(t, originOnly, map[string]string{"holon.yaml": originManifest})
	t.Chdir(originOnly)
	out = run(t, false, "init", "my-app", "--lang", "ts")
	if !strings.Contains(out, "holon dev my-app") {
		t.Fatalf("origin-only init output:\n%s", out)
	}
	if got := testfiles.Read(t, originOnly, "holon.yaml"); got != originManifest {
		t.Fatalf("origin-only holon.yaml changed:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(originOnly, "my-app", "holon.yaml")); !os.IsNotExist(err) {
		t.Fatalf("init unexpectedly wrote my-app/holon.yaml: %v", err)
	}
	run(t, false, "check", filepath.Join(originOnly, "my-app"))
	out = run(t, false, "init", "services/orders", "--lang", "ts")
	if !strings.Contains(out, "holon dev orders=services/orders") {
		t.Fatalf("nested origin-only init output:\n%s", out)
	}

	explicitApps, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	testfiles.Write(t, explicitApps, map[string]string{
		"holon.yaml": "apps:\n  - name: first\n    path: first\n",
	})
	t.Chdir(explicitApps)
	run(t, false, "init", "second", "--lang", "ts")
	if got := testfiles.Read(t, explicitApps, "holon.yaml"); !strings.Contains(got, "name: second") || !strings.Contains(got, "path: second") {
		t.Fatalf("explicit-apps holon.yaml not updated:\n%s", got)
	}

	originInPlace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	originApp := filepath.Join(originInPlace, "orders")
	testfiles.Write(t, originApp, map[string]string{"holon.yaml": originManifest})
	t.Chdir(originApp)
	out = run(t, false, "init", "--lang", "py")
	if !strings.Contains(out, "holon dev") {
		t.Fatalf("in-place origin-only init output:\n%s", out)
	}
	if got := testfiles.Read(t, originApp, "holon.yaml"); got != originManifest {
		t.Fatalf("in-place origin-only holon.yaml changed:\n%s", got)
	}
	run(t, false, "check", originApp)
}

func TestOptionalManifestDiscovery(t *testing.T) {
	alphaDesc := `{"name":"io.github.acme/alpha","version":"1.0.0","description":"Alpha","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"beta":{}}}}}}`
	bindingDesc := `{"name":"io.github.acme/db","version":"1.0.0","description":"DB","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"binding":true}}}}`
	betaServer := "from mcp.server import MCPServer\nserver = MCPServer('io.github.acme/beta', version='1.0.0', description='Beta')\n"
	validBinding := "from mcp.server import MCPServer\nserver = MCPServer('db')\n@server.tool()\ndef bind() -> dict[str, object]:\n    return {}\n@server.tool()\ndef unbind() -> None:\n    pass\n"
	tsconfig := `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":true,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext"}}`

	for _, tc := range []struct {
		name     string
		manifest string
	}{
		{"without holon.yaml", ""},
		{"origin-only holon.yaml", "origin: https://example.com\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			files := map[string]string{
				"alpha/server.json":   alphaDesc,
				"alpha/server.py":     pythonServer,
				"alpha/.gitignore":    "node_modules\n",
				"alpha/package.json":  `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
				"alpha/tsconfig.json": tsconfig,
				"beta/server.py":      betaServer,
				"beta/pyproject.toml": "[project]\ndependencies = [\"mcp>=2.4\"]\n",
				"site/server.js":      "import { apps } from \"#holon-sh\";\n",
				"site/package.json":   `{"private":true,"dependencies":{"@modelcontextprotocol/server":"^2.6.0","holon-sh":"^0.0.1"}}`,
				"site/tsconfig.json":  tsconfig,
			}
			if tc.manifest != "" {
				files["holon.yaml"] = tc.manifest
			} else {
				files[".git/HEAD"] = "ref: refs/heads/main\n"
			}
			testfiles.Write(t, root, files)
			for _, app := range []string{"alpha", "site"} {
				if err := os.Symlink(nodeModules, filepath.Join(root, app, "node_modules")); err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(root)
			run(t, false, "types", "generate", "site", "-s", "beta=./beta")
			run(t, false, "types", "generate")
			for _, app := range []string{"alpha", "site"} {
				if _, err := os.Stat(filepath.Join(root, app, "generated", "holon-sh", "tools", "beta", "index.mjs")); err != nil {
					t.Fatalf("root generate missing beta client: %v", err)
				}
			}
			run(t, false, "check")
			if _, err := runCLI(t, true, "types", "generate", "-s", "./beta"); !strings.Contains(err.Error(), "-s names one app's dependencies") {
				t.Fatalf("root -s err = %v", err)
			}
			testfiles.Write(t, root, map[string]string{
				"package.json": `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`, "tsconfig.json": tsconfig, "page.ts": "export const total: number = \"\";\n",
			})
			if err := os.Symlink(nodeModules, filepath.Join(root, "node_modules")); err != nil {
				t.Fatal(err)
			}
			run(t, false, "types", "generate", "-s", "beta=./beta")
			run(t, false, "types", "generate")
			if _, err := os.Stat(filepath.Join(root, "generated", "holon-sh", "tools", "beta", "index.d.mts")); err != nil {
				t.Fatalf("website at the root missing beta client: %v", err)
			}
			if _, err := runCLI(t, true, "check"); !strings.Contains(err.Error(), "does not type-check") {
				t.Fatalf("website at the root check err = %v", err)
			}

			if err := os.RemoveAll(filepath.Join(root, "alpha", "generated")); err != nil {
				t.Fatal(err)
			}
			run(t, false, "types", "generate", "alpha")
			if _, err := os.Stat(filepath.Join(root, "alpha", "generated", "holon-sh", "tools", "beta", "index.mjs")); err != nil {
				t.Fatalf("child-arg generate missing sibling beta client: %v", err)
			}

			if err := os.RemoveAll(filepath.Join(root, "alpha", "generated")); err != nil {
				t.Fatal(err)
			}
			t.Chdir(filepath.Join(root, "alpha"))
			run(t, false, "types", "generate")
			if _, err := os.Stat(filepath.Join(root, "alpha", "generated", "holon-sh", "tools", "beta", "index.mjs")); err != nil {
				t.Fatalf("in-child generate missing sibling beta client: %v", err)
			}
			run(t, false, "check")
			run(t, false, "types", "generate", "-s", "../beta")

			testfiles.Write(t, root, map[string]string{
				"db/server.json":    bindingDesc,
				"db/server.py":      validBinding,
				"alpha/server.json": `{"name":"io.github.acme/alpha","version":"1.0.0","description":"Alpha","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"db":{}}}}}}`,
			})
			if _, err := runCLI(t, true, "check"); !strings.Contains(err.Error(), "is a binding") {
				t.Fatalf("in-child binding-in-requires err = %v", err)
			}
			t.Chdir(root)
			if _, err := runCLI(t, true, "check"); !strings.Contains(err.Error(), "is a binding") {
				t.Fatalf("root binding-in-requires err = %v", err)
			}
		})
	}

	t.Run("single app checkout uses descriptor tail name", func(t *testing.T) {
		parent, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		checkout := filepath.Join(parent, "checkout-123")
		testfiles.Write(t, checkout, map[string]string{
			"server.json":   `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders"}`,
			"server.py":     pythonServer,
			".gitignore":    "node_modules\n",
			"package.json":  `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
			"tsconfig.json": tsconfig,
		})
		if err := os.Symlink(nodeModules, filepath.Join(checkout, "node_modules")); err != nil {
			t.Fatal(err)
		}
		t.Chdir(checkout)
		run(t, false, "types", "generate")
		if _, err := os.Stat(filepath.Join(checkout, "generated", "holon-sh", "tools", "orders", "index.d.mts")); err != nil {
			t.Fatalf("single-app own client not named orders: %v", err)
		}
		run(t, false, "check")
	})

	t.Run("origin-only manifest checks nested server directory", func(t *testing.T) {
		sdkServer := "import { createMcpHandler, McpServer } from \"@modelcontextprotocol/server\";\nexport default createMcpHandler(() => new McpServer({ name: \"example.com/orders\", version: \"1.0.0\" }));\n"
		dir := t.TempDir()
		testfiles.Write(t, dir, map[string]string{
			"holon.yaml":         "origin: acme.holon.tools\n",
			".gitignore":         "node_modules\n",
			"package.json":       `{"type":"module","dependencies":{"@modelcontextprotocol/server":"^2.3.1"}}`,
			"server/server.json": ordersDescriptor,
			"server/server.ts":   sdkServer,
		})
		if err := os.Symlink(nodeModules, filepath.Join(dir, "node_modules")); err != nil {
			t.Fatal(err)
		}
		run(t, false, "check", dir)
	})

	t.Run("empty and app-less manifests are rejected", func(t *testing.T) {
		emptyDir := t.TempDir()
		testfiles.Write(t, emptyDir, map[string]string{"holon.yaml": "{}\n"})
		if _, err := runCLI(t, true, "check", emptyDir); !strings.Contains(err.Error(), "origin or at least one app") {
			t.Fatalf("empty manifest err = %v", err)
		}
		originNoApps := t.TempDir()
		testfiles.Write(t, originNoApps, map[string]string{"holon.yaml": "origin: chakra.holon.tools\n"})
		if _, err := runCLI(t, true, "check", originNoApps); !strings.Contains(err.Error(), "no apps found") {
			t.Fatalf("origin-only without apps err = %v", err)
		}
	})

	t.Run("sibling standalone git repos are never merged as a workspace", func(t *testing.T) {
		parent, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		ordersRepo := filepath.Join(parent, "my-orders")
		helperRepo := filepath.Join(parent, "helper")
		testfiles.Write(t, ordersRepo, map[string]string{
			".git/HEAD":     "ref: refs/heads/main\n",
			"server.json":   `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"helper":{}}}}}}`,
			"server.py":     pythonServer,
			".gitignore":    "node_modules\n",
			"package.json":  `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
			"tsconfig.json": tsconfig,
		})
		testfiles.Write(t, helperRepo, map[string]string{
			".git/HEAD":   "ref: refs/heads/main\n",
			"server.json": `{"name":"io.github.acme/helper","version":"1.0.0","description":"Helper"}`,
			"server.py":   pythonServer,
		})
		if err := os.Symlink(nodeModules, filepath.Join(ordersRepo, "node_modules")); err != nil {
			t.Fatal(err)
		}
		if ws := EnclosingProject(ordersRepo); ws.Dir != "" || ws.App != "" || ws.Err != nil {
			t.Fatalf("EnclosingProject(standalone repo) = %+v, want empty", ws)
		}
		t.Chdir(ordersRepo)
		if _, err := runCLI(t, true, "types", "generate"); !strings.Contains(err.Error(), "dependency helper has no server") {
			t.Fatalf("standalone repo hijacked sibling helper: err = %v", err)
		}
	})

	t.Run("single subdirectory git repo resolves identically from root and child", func(t *testing.T) {
		repo, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		testfiles.Write(t, repo, map[string]string{
			".git/HEAD":            "ref: refs/heads/main\n",
			"orders/server.json":   `{"name":"io.github.acme/billing","version":"1.0.0","description":"Orders"}`,
			"orders/server.py":     pythonServer,
			"orders/.gitignore":    "node_modules\n",
			"orders/package.json":  `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
			"orders/tsconfig.json": tsconfig,
		})
		if err := os.Symlink(nodeModules, filepath.Join(repo, "orders", "node_modules")); err != nil {
			t.Fatal(err)
		}
		t.Chdir(filepath.Join(repo, "orders"))
		run(t, false, "types", "generate")
		if _, err := os.Stat(filepath.Join(repo, "orders", "generated", "holon-sh", "tools", "orders", "index.d.mts")); err != nil {
			t.Fatalf("child single-subdir own client not named orders: %v", err)
		}
		run(t, false, "check")
	})

	t.Run("nested workspace directory inside git repo resolves sibling dependencies", func(t *testing.T) {
		repo, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		testfiles.Write(t, repo, map[string]string{
			".git/HEAD":              "ref: refs/heads/main\n",
			"apps/web/server.json":   alphaDesc,
			"apps/web/server.py":     pythonServer,
			"apps/web/.gitignore":    "node_modules\n",
			"apps/web/package.json":  `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
			"apps/web/tsconfig.json": tsconfig,
			"apps/beta/server.py":    betaServer,
			"apps/beta/pyproject.toml": "[project]\ndependencies = [\"mcp>=2.4\"]\n",
		})
		if err := os.Symlink(nodeModules, filepath.Join(repo, "apps", "web", "node_modules")); err != nil {
			t.Fatal(err)
		}
		t.Chdir(filepath.Join(repo, "apps", "web"))
		run(t, false, "types", "generate")
		if _, err := os.Stat(filepath.Join(repo, "apps", "web", "generated", "holon-sh", "tools", "beta", "index.mjs")); err != nil {
			t.Fatalf("nested workspace child generate missing sibling beta client: %v", err)
		}
		run(t, false, "check")
	})

	t.Run("corrupt parent holon.yaml surfaces error instead of falling back", func(t *testing.T) {
		parent, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		testfiles.Write(t, parent, map[string]string{
			"holon.yaml":        "origin: [invalid\n",
			"alpha/server.py":   pythonServer,
		})
		t.Chdir(filepath.Join(parent, "alpha"))
		if _, err := runCLI(t, true, "check"); !strings.Contains(err.Error(), "holon.yaml") {
			t.Fatalf("corrupt parent manifest check err = %v, want holon.yaml error", err)
		}
	})

	t.Run("single app root ignores nested helper server.json", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		testfiles.Write(t, root, map[string]string{
			"server.json":        `{"name":"io.github.acme/web","version":"1.0.0","description":"Web","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"helper":{}}}}}}`,
			"server.py":          pythonServer,
			".gitignore":         "node_modules\n",
			"package.json":       `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
			"tsconfig.json":      tsconfig,
			"helper/server.json": `{"name":"io.github.acme/helper","version":"1.0.0","description":"Helper"}`,
			"helper/server.py":   pythonServer,
		})
		if err := os.Symlink(nodeModules, filepath.Join(root, "node_modules")); err != nil {
			t.Fatal(err)
		}
		t.Chdir(root)
		if _, err := runCLI(t, true, "types", "generate"); !strings.Contains(err.Error(), "dependency helper has no server") {
			t.Fatalf("root server.json unexpectedly resolved nested helper: %v", err)
		}
	})
}
