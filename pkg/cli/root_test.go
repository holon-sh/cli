package cli

import (
	"bytes"
	"context"
	"encoding/json"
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
	holon "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	ordersDescriptor = `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`
	bindingServer    = "from typing import TypedDict\nfrom mcp.server import MCPServer\nserver = MCPServer('example.com/db', version='1.0.0', description='App')\nEnv = TypedDict('Env', {'STORE_URL': str})\nBinding = TypedDict('Binding', {'env': Env | None})\n@server.tool()\ndef bind() -> Binding:\n    return {'env': {'STORE_URL': ''}}\n@server.tool()\ndef unbind() -> None:\n    pass\n"
	sdkServer        = "import { createMcpHandler, McpServer } from \"@modelcontextprotocol/server\";\nexport default createMcpHandler(() => new McpServer({ name: \"example.com/orders\", version: \"1.0.0\", description: \"Orders\" }));\n"
	tsconfig         = `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":true,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext"}}`
	pythonProject    = "[project]\ndependencies = [\"mcp>=2.4\"]\n"
	pythonServer     = "from mcp.server import MCPServer\nserver = MCPServer('example.com/orders', version='1.0.0', description='Orders')\n@server.tool()\ndef read(id: str) -> str:\n    return id\n"
)

// nodeModules holds the packages the TypeScript tooling installs, which tests link in place of an npm install.
var nodeModules, _ = filepath.Abs("../../tooling/typescript/node_modules")

var npmInstall = `#!/bin/sh
if [ "$1" = "install" ]; then
  mkdir -p node_modules/vite
  for entry in "` + nodeModules + `"/*; do
    name="$(basename "$entry")"
    if [ "$name" = "typescript-6" ]; then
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
	output, _, err := execute(t.Context(), strings.NewReader(""), args...)
	if (err != nil) != wantErr {
		t.Fatalf("%v = %v, want error=%t", args, err, wantErr)
	}
	return output, err
}

func execute(ctx context.Context, stdin io.Reader, args ...string) (stdout, stderr string, err error) {
	var out, errs bytes.Buffer
	command := NewCommand("test", func(context.Context, string) (string, error) { return "signed-in", nil }, func(string) (typegen.AppContract, func()) { return nil, func() {} })
	command.SetArgs(args)
	command.SetIn(stdin)
	command.SetOut(&out)
	command.SetErr(&errs)
	err = command.ExecuteContext(ctx)
	return out.String(), errs.String(), err
}

func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	testfiles.OK(t, err)
	return dir
}

// programs puts scripts first on PATH.
func programs(t *testing.T, scripts map[string]string) {
	t.Helper()
	bin := t.TempDir()
	for name, script := range scripts {
		testfiles.OK(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func link(t *testing.T, target, name string) {
	t.Helper()
	testfiles.OK(t, os.Symlink(target, name))
}

// clientFor reports whether holon types generate has written the app in dir a client for the server named name.
func clientFor(dir, name string) bool {
	return typegen.IsFile(filepath.Join(dir, "generated", "holon-sh", "tools", name, "index.d.mts"))
}

// writeCaller writes an app to dir whose TypeScript calls other servers.
func writeCaller(t *testing.T, dir, name, holon string) {
	t.Helper()
	testfiles.Write(t, dir, map[string]string{
		"server.py": serverOf(name, holon), "tsconfig.json": tsconfig, ".gitignore": "node_modules\n",
		"package.json": `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`, "pyproject.toml": strings.Replace(pythonProject, "\n", "\nname = \""+name+"\"\n", 1),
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

// serverOf returns the pythonServer of an app that declares the members holon of its extension.
func serverOf(name, holon string) string {
	return "from mcp.server.extension import Extension\nclass Declared(Extension):\n    identifier = 'sh.holon/app'\n    def settings(self):\n        return {" + holon + "}\n" +
		strings.Replace(pythonServer, "'example.com/orders', version='1.0.0', description='Orders'", "'example.com/"+name+"', version='1.0.0', description='App', extensions=[Declared()]", 1)
}

func TestProjectRunsForEachApp(t *testing.T) {
	root := tempDir(t)
	goMod, goSum := testfiles.Read(t, "../..", "go.mod"), testfiles.Read(t, "../..", "go.sum")
	t.Chdir(root)
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":     "apps:\n- {name: pricing, path: pricing}\n- {name: orders, path: orders}\n",
		"pricing/go.mod": strings.Replace(goMod, "module github.com/holon-sh/cli\n", "module example.com/pricing\n", 1),
		"pricing/go.sum": goSum,
		"pricing/server.go": `package main
import ("context"; "log"; holon "github.com/holon-sh/sdk-go")
func main() { log.Fatal(holon.NewApp(holon.AppConfig{Name: "example.com/pricing", Version: "1.0.0", Description: "Pricing"}).Serve(context.Background())) }
`,
		"orders/server.py":   strings.Replace(pythonServer, "'example.com/orders', version='1.0.0', description='Orders'", "'provider'", 1),
		"orders/server.json": ordersDescriptor,
	})
	orders := filepath.Join(root, "orders")
	release, err := typegen.AcquireLocks([]typegen.Consumer{{Dir: orders}})
	testfiles.OK(t, err)
	defer release()
	if output := run(t, false, "types", "check"); output != "pricing: typed contracts check passed.\n" {
		t.Errorf("types check printed %q", output)
	}
	if output := run(t, false, "check"); !strings.Contains(output, "example.com/orders") || !strings.Contains(output, "provider") {
		t.Errorf("check printed %q, want mismatch between example.com/orders and provider", output)
	}
	run(t, true, "types", "generate")
	release()
	run(t, false, "types", "generate")
	testfiles.OK(t, os.Rename("pricing/server.go", "pricing/main.go"))
	runFails(t, "pricing has no server entry", "check")
}

func TestCheckGeneratesFirst(t *testing.T) {
	root := tempDir(t)
	t.Chdir(root)
	writeCaller(t, filepath.Join(root, "shop"), "shop", `"requires":{"orders":{}}`)
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":        "apps:\n- {name: orders, path: orders}\n- {name: shop, path: shop}\n",
		"orders/server.py":  pythonServer,
		"shop/package.json": `{"type":"module","dependencies":{"holon-sh":"^0.0.1"},"imports":{"#holon-sh":"./generated/holon-sh/index.mjs"}}`,
		"shop/main.ts":      "import { apps } from \"#holon-sh\";\nexport const order = apps.orders.read({ id: \"1\" });\n",
	})
	run(t, false, "types", "check")
	// Beside a holon dev of orders alone, a check still generates shop's clients.
	release, err := typegen.AcquireLocks([]typegen.Consumer{{Dir: filepath.Join(root, "orders")}})
	testfiles.OK(t, err)
	defer release()
	testfiles.Write(t, root, map[string]string{"orders/server.py": strings.Replace(pythonServer, "def read(", "def find(", 1)})
	if output, _ := runCLI(t, true, "types", "check"); !strings.Contains(output, "Property 'read' does not exist") {
		t.Fatalf("check after the function was renamed printed %s", output)
	}
}

func TestSourceFlagWithProjectFile(t *testing.T) {
	root := tempDir(t)
	shop := filepath.Join(root, "shop")
	writeCaller(t, shop, "shop", `"requires":{"orders":{},"stock":{}}`)
	testfiles.Write(t, root, map[string]string{
		"orders/server.py":     pythonServer,
		"shop/stock/server.py": serverOf("stock", ""),
		"shop/holon.yaml":      "apps:\n- {name: shop, path: \".\"}\n- {name: stock, path: stock}\n",
	})
	t.Chdir(shop)
	for _, sources := range [][]string{{"-s", "../orders"}, {"-s", "orders=../orders"}, {"-s", "orders=../orders", "-s", "stock=./stock"}} {
		testfiles.OK(t, os.RemoveAll("generated"))
		run(t, false, append([]string{"types", "generate"}, sources...)...)
		for _, name := range []string{"orders", "stock", "shop"} {
			if !clientFor(shop, name) {
				t.Errorf("%v wrote no client for %s", sources, name)
			}
		}
	}
	testfiles.Write(t, shop, map[string]string{
		"holon.yaml": "apps:\n- {name: shop, path: \".\"}\n- {name: stock, path: stock}\n- {name: orders, path: ../orders}\n",
	})
	run(t, false, "types", "check", "-s", "../orders")
	if !clientFor(shop, "orders") {
		t.Fatal("check removed the client for orders")
	}

	testfiles.Write(t, root, map[string]string{"holon.yaml": "apps:\n- {name: shop, path: shop}\n"})
	runFails(t, "-s names one app's dependencies", "types", "generate", "-s", "../orders", root)
}

func TestContractOfAPathSource(t *testing.T) {
	dir := t.TempDir()
	testfiles.Write(t, dir, map[string]string{"server.py": pythonServer})
	output := run(t, false, "types", "generate", "--contract", filepath.Join(dir, "server.py"))
	var metadata typegen.Metadata
	testfiles.OK(t, json.Unmarshal([]byte(output), &metadata))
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
	writeCaller(t, shop, "shop", "")
	testfiles.Write(t, shop, map[string]string{"contracts/orders/" + typegen.ContractFile: output})
	t.Chdir(shop)
	run(t, false, "types", "generate", "-s", "orders=./contracts/orders")
	if !clientFor(shop, "orders") {
		t.Fatal("no client for orders")
	}
	if !clientFor(shop, "shop") {
		t.Fatal("no client for shop")
	}
}

func TestGoAppsInAFreshClone(t *testing.T) {
	root := tempDir(t)
	files := map[string]string{
		"loop/holon.yaml":        "apps:\n- {name: a, path: a}\n- {name: b, path: b}\n",
		"shop/holon.yaml":        "apps:\n- {name: orders, path: .}\n- {name: stock, path: stock}\n- {name: depot, path: depot}\n",
		"shop/stock/holon.yaml":  "apps: {", // does not load
		"shop/.gitignore":        "*.gen.go\n",
		"solo/holon.yaml":        "apps:\n- {name: solo, path: .}\n",
		"solo/server.json":       descriptor("solo", `"requires":{"stock":{}}`),
		"bound/holon.yaml":       "apps:\n- {name: bound, path: .}\n",
		"deep/holon.yaml":        "apps:\n- {name: deep, path: cmd/deep/server.go}\n",
		"pair/holon.yaml":        "apps:\n- {name: gate, path: cmd/gate/server.go}\n- {name: worker, path: cmd/worker/server.go}\n- {name: stock, path: ../solo/installed}\n",
		"caller/holon.yaml":      "apps:\n- {name: caller, path: .}\n- {name: stock, path: wrong}\n- {name: orders, path: ../shop}\n",
		"caller/staging.yaml":    "apps:\n- {name: caller, path: .}\n- {name: solo, path: ../solo}\n",
		"caller/wrong/server.go": "package main\n\nfunc main() {}\n", "sdk/holon.go": "package holon\n",
		"fork/holon.yaml":         "apps:\n- {name: fork, path: cmd/fork/server.go}\n- {name: depot, path: ../shop/depot}\n",
		"fork/cmd/fork/server.go": "package main\n\nimport _ \"example.com/fork/holon/depot\"\n\ntype AppConfig struct{ Requires map[string]struct{} }\n\nvar _ = AppConfig{Requires: map[string]struct{}{\"depot\": {}}}\n\nfunc main() {}\n",
		"sdk/go.mod":              "module github.com/holon-sh/sdk-go\n\ngo 1.27.0\n",
	}
	goMod := strings.Replace(testfiles.Read(t, "../..", "go.mod"), "modelcontextprotocol/go-sdk v1.9.1\n", "modelcontextprotocol/go-sdk v1.9.1 // indirect\n", 1)
	for _, module := range []string{"loop", "shop", "solo", "caller", "fork", "bound", "deep", "pair"} {
		files[module+"/go.mod"] = strings.Replace(goMod, "module github.com/holon-sh/cli\n", "module example.com/"+module+"\n", 1)
		files[module+"/go.sum"] = testfiles.Read(t, "../..", "go.sum")
	}
	files["fork/go.mod"] += "\nreplace github.com/holon-sh/sdk-go => ../sdk\n"
	for _, app := range []struct{ dir, name, imports, uses string }{
		{"loop/a", "a", "example.com/loop/holon/b", `Requires: Apps{"b": {}}`}, {"loop/b", "b", "example.com/loop/holon/a", `Requires: Apps{"a": {}}`},
		{"shop", "orders", "example.com/shop/holon/stock", `Requires: Apps{"stock": {}}`}, {"shop/stock", "stock", "example.com/shop/holon/depot", `Requires: Apps{"depot": {}}`}, {"shop/depot", "depot", "os", ""},
		{"caller", "caller", "os", ""}, {"solo", "solo", "example.com/solo/holon/stock", ""}, {"solo/unlisted", "unlisted", "example.com/solo/holon/stock", `Requires: Apps{"stock": {}}`}, {"solo/installed", "stock", "os", ""},
		{"bound", "bound", "example.com/bound/holon/db", `Bindings: []string{"db"}`}, {"deep/cmd/deep", "deep", "example.com/deep/holon/stock", `Requires: Apps{"stock": {}}`},
		{"pair/cmd/gate", "gate", "example.com/pair/holon/worker", `Requires: Apps{"worker": {}}`}, {"pair/cmd/worker", "worker", "example.com/pair/holon/stock", `Requires: Apps{"stock": {}}`},
	} {
		files[app.dir+"/server.go"] = strings.NewReplacer("NAME", app.name, "IMPORT", app.imports, "USES", app.uses).Replace(`package main
import ("context"; "log"; holon "github.com/holon-sh/sdk-go"; _ "IMPORT")
type Apps map[string]struct{}
type AppConfig struct { Requires Apps; Bindings []string }
var _ = AppConfig{USES}
var app = holon.NewApp(holon.AppConfig{Name: "example.com/NAME", Version: "1.0.0", Description: "App"})
var _ = app.Fn.Read("NAME_status", "Status.", func(context.Context, struct{}) (string, error) { return status, nil })
func main() { log.Fatal(app.Serve(context.Background())) }
`)
		files[app.dir+"/status.gen.go"] = "package main\n\nconst status = \"ok\"\n"
	}
	testfiles.Write(t, root, files)
	t.Chdir(root)
	t.Setenv("GOFLAGS", "-mod=mod")
	link(t, ".", "link")
	for dir, tool := range map[string]string{"link/shop": `"orders_status"`, "shop/stock": `"stock_status"`} {
		t.Chdir(filepath.Join(root, dir))
		if contract := run(t, false, "types", "generate", "--contract", "."); !strings.Contains(contract, tool) {
			t.Errorf("contract of %s = %s", dir, contract)
		}
	}
	t.Chdir(root)
	for _, tc := range []struct{ args, installation string }{
		{"generate --contract solo/server.go", "solo/holon.yaml"},
		{"generate --contract alias=solo", "solo/holon.yaml"},
		{"generate -s solo caller", "solo/holon.yaml"},
		{"generate -s solo/unlisted caller", "caller/holon.yaml"},
		{"generate --contract bound", "bound/holon.yaml"},
		{"generate --contract deep/cmd/deep/server.go", "deep/holon.yaml"},
		{"check -s solo -f caller/staging.yaml", "caller/staging.yaml"},
	} {
		var used string
		command := NewCommand("test", nil, func(manifestFile string) (typegen.AppContract, func()) {
			return func(ctx context.Context, app string) (*typegen.Document, error) {
				used = manifestFile
				if app == "db" {
					return typegen.NewDocument(&typegen.Metadata{Identity: typegen.Identity{Name: "db", Version: "1"}, Schema: &typegen.Contract{Tools: []typegen.Tool{
						{Name: "bind", Input: json.RawMessage(`{"type":"object"}`), Output: json.RawMessage(`{"type":"object","properties":{"env":{"properties":{"STORE_URL":{}}}}}`)}, {Name: "unbind", Input: json.RawMessage(`{"type":"object"}`)},
					}}})
				}
				return typegen.ResolveDocument(ctx, typegen.Source{Server: typegen.Path{Dir: filepath.Join(root, "solo/installed")}}, typegen.Options{})
			}, func() {}
		})
		command.SetArgs(append([]string{"types"}, strings.Fields(tc.args)...))
		command.SetOut(io.Discard)
		if err := command.ExecuteContext(t.Context()); err != nil || used != filepath.Join(root, tc.installation) {
			t.Errorf("%s used the installation of %q, %v; want %s", tc.args, used, err, tc.installation)
		}
	}
	run(t, false, "types", "generate", "-s", "stock=shop/stock", "solo")
	run(t, false, "types", "generate", "--contract", "pair/cmd/gate/server.go")
	t.Chdir("shop")
	runFails(t, "the app here requires (none)", "list", "docs")
	t.Chdir(root)
	runFails(t, "dependency cycle", "types", "generate", "--contract", "loop/a")
	runFails(t, "sdk-go => ../sdk escapes the application directory", "types", "generate", "--contract", "fork/cmd/fork/server.go")
	run(t, false, "types", "generate", "-s", "shop", "caller")
	if client := testfiles.Read(t, "caller", "holon/orders/client.go"); !strings.Contains(client, `"orders_status"`) {
		t.Errorf("client of orders = %s", client)
	}
	if _, err := os.Stat("shop/holon"); !os.IsNotExist(err) || testfiles.Read(t, "shop", "go.mod") != files["shop/go.mod"] {
		t.Errorf("reading shop changed it: %v", err)
	}
}

func TestListAndCall(t *testing.T) {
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
	testfiles.Write(t, dir, map[string]string{"server.py": serverOf("shop", `"requires":{"orders":{"url":"`+live.URL+`"}}`)})
	t.Chdir(dir)
	if got := run(t, false, "call", "orders", "read", "id=A-1", "count=9007199254740993"); got != "{\n  \"count\": 9007199254740993,\n  \"id\": \"A-1\"\n}\n" {
		t.Errorf("call printed %s", got)
	}
	if got := run(t, false, "call", live.URL, "read", `--args={"id":"9","count":9007199254740993}`, "id=12e4567"); got != "{\n  \"count\": 9007199254740993,\n  \"id\": \"12e4567\"\n}\n" {
		t.Errorf("--args with an overriding pair sent %s", got)
	}
	run(t, true, "call", live.URL, "read", `id="0"`)
}

func TestCallReachesAToolTheServerDoesNotList(t *testing.T) {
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
	live := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(live.Close)
	if got := run(t, false, "call", live.URL, "refund"); got != "{\n  \"refunded\": true\n}\n" {
		t.Errorf("call printed %s", got)
	}
	runFails(t, `unknown tool "write"; `+live.URL+` lists read`, "call", live.URL, "write")
}

type interruptedInput func()

func (interrupt interruptedInput) Read([]byte) (int, error) { interrupt(); select {} }

func TestCallAsksToConfirm(t *testing.T) {
	type item struct {
		ID string `json:"id"`
	}
	ran := false
	remove := holon.Void(func(context.Context, item) error { ran = true; return nil })
	app := holon.NewApp(holon.AppConfig{Name: "example.com/shop", Version: "1.0.0", Description: "Shop"})
	app.Fn.Write("remove", "Stop selling an item.", remove).Confirm(func(_ context.Context, in item) (holon.Question, error) {
		return holon.Ask("Stop selling \x1b[8m" + in.ID + "?"), nil
	})
	app.Fn.Write("erase", "Erase an item.", remove).Confirm(func(_ context.Context, in item) (holon.Question, error) {
		return holon.Ask("Erase " + in.ID + "?").Typed(in.ID), nil
	})
	live := httptest.NewServer(app.Handler(false))
	t.Cleanup(live.Close)
	for _, tc := range []struct {
		tool, stdin, prompt string
		runs                bool
	}{
		{"remove", "y\n", "Stop selling [8mtea? [y/N] ", true},
		{"remove", "", "Stop selling [8mtea? [y/N] ", false},
		{"remove", "^C", "Stop selling [8mtea? [y/N] ", false},
		{"erase", "tea\n", "Erase tea?\nType tea to confirm: ", true},
	} {
		ran = false
		ctx, interrupt := context.WithCancel(t.Context())
		defer interrupt()
		var stdin io.Reader = strings.NewReader(tc.stdin)
		if tc.stdin == "^C" {
			stdin = interruptedInput(interrupt)
		}
		_, prompt, err := execute(ctx, stdin, "call", live.URL+"/mcp", tc.tool, "id=tea")
		if ran != tc.runs || (err == nil) != tc.runs || !strings.HasPrefix(prompt, tc.prompt) {
			t.Errorf("%s answered %q: ran = %t, err = %v, prompt %q", tc.tool, tc.stdin, ran, err, prompt)
		}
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
	root := tempDir(t)
	t.Chdir(root)
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":       "apps:\n- {name: db, path: db, mount: /db}\n- {name: cache, path: cache}\n- {name: orders, path: orders}\n- {name: consumer, path: consumer}\n",
		"db/server.py":     bindingServer,
		"cache/server.py":  bindingServer,
		"orders/server.py": pythonServer,
	})
	consumer := filepath.Join(root, "consumer")
	writeCaller(t, consumer, "consumer", `"bindings":["orders"]`)
	for _, args := range [][]string{{"check"}, {"types", "check"}, {"types", "generate"}} {
		runFails(t, "orders has no bind tool; list it under requires to call it", args...)
	}
	testfiles.Write(t, consumer, map[string]string{"server.json": descriptor("consumer", `"requires":{"db":{},"orders":{}},"bindings":["cache","db"]`)})
	runFails(t, "/consumer/server.json and the app's own code", "check")
	testfiles.Write(t, consumer, map[string]string{"server.py": pythonServer})
	run(t, false, "types", "generate")
	if clientFor(consumer, "cache") || !clientFor(consumer, "db") || !clientFor(consumer, "orders") {
		t.Error("want clients of only the apps under requires")
	}
	if types := testfiles.Read(t, consumer, "generated/holon-sh/index.d.mts"); strings.Count(types, "readonly STORE_URL: string;") != 2 {
		t.Errorf("want the values of both bindings: %s", types)
	}
	run(t, false, "types", "check")
}

func TestCheckRejectsMissingMcpServerPackage(t *testing.T) {
	dir := t.TempDir()
	testfiles.Write(t, dir, map[string]string{
		".gitignore":   "node_modules\n",
		"package.json": `{"type":"module"}`,
		"server.ts":    sdkServer,
	})
	run(t, true, "check", dir)
	link(t, nodeModules, filepath.Join(dir, "node_modules"))
	run(t, true, "check", dir)
	installed := `{"type":"module","dependencies":{"@modelcontextprotocol/server":"^2.3.1"}}`
	testfiles.Write(t, dir, map[string]string{"package.json": installed})
	run(t, false, "check", dir)
	testfiles.OK(t, os.Remove(filepath.Join(dir, "server.ts")))
	testfiles.Write(t, dir, map[string]string{"holon.yaml": "origin: acme.holon.tools\n"})
	runFails(t, "no apps found", "check", dir)
	testfiles.Write(t, dir, map[string]string{"server/package.json": installed, "server/server.ts": sdkServer})
	run(t, false, "check", dir)

	ws := t.TempDir()
	testfiles.Write(t, ws, map[string]string{
		"package.json":                          `{"private":true,"workspaces":["packages/*"],"dependencies":{"@modelcontextprotocol/server":"^2.3.1"}}`,
		"packages/mcp-handler/package.json":     `{"type":"module","exports":{".":"./index.ts"}}`,
		"packages/mcp-handler/index.ts":         "export { default } from \"./sub/handler.ts\";\n",
		"packages/mcp-handler/sub/package.json": `{"type":"module"}`,
		"packages/mcp-handler/sub/handler.ts":   sdkServer,
		"packages/api/.gitignore":               "node_modules\n",
		"packages/api/holon.yaml":               "apps:\n- {name: handler, path: .}\n",
		"packages/api/package.json":             `{"type":"module","scripts":{"start":"node server.ts"}}`,
		"packages/api/server.ts":                sdkServer,
	})
	link(t, nodeModules, filepath.Join(ws, "node_modules"))
	testfiles.OK(t, os.MkdirAll(filepath.Join(ws, "packages", "api", "node_modules", "@acme"), 0o755))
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

func TestCheckOfAServerEntry(t *testing.T) {
	goMod, goSum := testfiles.Read(t, "../..", "go.mod"), testfiles.Read(t, "../..", "go.sum")
	listen := func(pattern string) string {
		return "package main\n\nimport (\n\t\"net/http\"\n\t\"os\"\n)\n\nfunc main() {\n\thttp.HandleFunc(\"" + pattern + "\", func(http.ResponseWriter, *http.Request) {})\n\t_ = http.ListenAndServe(\"127.0.0.1:\"+os.Getenv(\"PORT\"), nil)\n}\n"
	}
	for _, tc := range []struct {
		name, prints, wantErr string
		files                 map[string]string
	}{
		{name: "a Python web server that only calls apps", prints: "serves no MCP", files: map[string]string{"pyproject.toml": pythonProject, "server.py": "from mcp import Client\n\nclass Web:\n    @property\n    def server(self) -> object:\n        raise RuntimeError('no request')\n\nrequest = Web()\n"}},
		{name: "a Go web server with one page", prints: "serves no MCP", files: map[string]string{"go.mod": goMod, "go.sum": goSum, "server.go": listen("/{$}")}},
		{name: "a Go web server that answers a GET of any path", prints: "serves no MCP", files: map[string]string{"go.mod": goMod, "go.sum": goSum, "server.go": listen("GET /")}},
		{name: "a Go web server that answers everything", prints: "serves no MCP", files: map[string]string{"go.mod": goMod, "go.sum": goSum, "server.go": listen("/")}},
		{name: "a Go web server that redirects to a page", prints: "serves no MCP", files: map[string]string{"go.mod": goMod, "go.sum": goSum, "server.go": strings.Replace(listen("/{$}"), "\t_ =", "\thttp.Handle(\"/\", http.RedirectHandler(\"/\", http.StatusSeeOther))\n\t_ =", 1)}},
		{name: "a server under a name that nothing runs", wantErr: "found orders", files: map[string]string{"pyproject.toml": pythonProject, "server.py": "from mcp.server import MCPServer\norders = MCPServer('orders')\n"}},
		{name: "an app whose entry only imports it", files: map[string]string{"pyproject.toml": pythonProject, "server.py": "from shop.orders import server\n", "shop/orders.py": pythonServer}},
		{name: "a web server under another name", wantErr: "declares no runtime", files: map[string]string{"pyproject.toml": pythonProject, "web.py": "raise RuntimeError('started')\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := tempDir(t)
			testfiles.Write(t, dir, tc.files)
			if tc.wantErr != "" {
				runFails(t, tc.wantErr, "check", dir)
				return
			}
			if _, printed, err := execute(t.Context(), strings.NewReader(""), "check", dir); err != nil || strings.Contains(printed, "serves no MCP") != (tc.prints != "") {
				t.Fatalf("check = %v, printed %q", err, printed)
			}
		})
	}
}

func TestAnAppNamesOneOfTwoEntries(t *testing.T) {
	root := tempDir(t)
	orders, shop := filepath.Join(root, "orders"), filepath.Join(root, "shop")
	writeCaller(t, shop, "shop", `"requires":{"orders":{}}`)
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":            "apps:\n- {name: orders, path: orders}\n- {name: shop, path: shop}\n",
		"orders/pyproject.toml": pythonProject, "orders/app.py": "name = 'example.com/orders'\n",
		"orders/server.py": "from app import name\n" + strings.Replace(pythonServer, "'example.com/orders'", "name", 1),
	})
	for _, dir := range []string{root, orders, shop} {
		runFails(t, "(found app.py and server.py): rename the helper, or name the entry in the app's path in holon.yaml", "check", dir)
	}
	testfiles.Write(t, root, map[string]string{"holon.yaml": "apps:\n- {name: orders, path: orders/server.py}\n- {name: shop, path: shop}\n"})
	for _, dir := range []string{root, orders, shop} {
		run(t, false, "check", dir)
	}
	if !clientFor(shop, "orders") {
		t.Error("no client for orders")
	}
	t.Chdir(orders)
	runFails(t, "the app here requires (none)", "list", "stock")
}

func TestAppsOfOneFolder(t *testing.T) {
	root := tempDir(t)
	both, shop := filepath.Join(root, "both"), filepath.Join(root, "shop")
	writeCaller(t, shop, "shop", `"requires":{"worker":{}}`)
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":          "apps:\n- {name: gate, path: both/gate.py}\n- {name: worker, path: both/worker.py}\n- {name: shop, path: shop}\n",
		"both/pyproject.toml": pythonProject, "both/gate.py": serverOf("gate", ""), "both/worker.py": strings.Replace(serverOf("worker", ""), "read", "work", 1),
	})
	for _, dir := range []string{root, both} {
		if out := run(t, false, "check", dir); !strings.Contains(out, "gate: read: ") || !strings.Contains(out, "worker: work: ") {
			t.Errorf("check of %s printed %q", dir, out)
		}
	}
	if client := testfiles.Read(t, shop, "generated/holon-sh/tools/worker/index.d.mts"); !strings.Contains(client, "work:") {
		t.Errorf("client of worker = %s", client)
	}
	testfiles.Write(t, both, map[string]string{"again.yaml": "apps:\n- {name: east, path: ../shop}\n- {name: west, path: ../shop}\n- {name: worker, path: worker.py}\n"})
	run(t, false, "check", "-f", filepath.Join(both, "again.yaml"))
	for _, calls := range []string{`"requires":{"gate":{}}`, `"bindings":["gate"]`} {
		testfiles.Write(t, both, map[string]string{"worker.py": serverOf("worker", calls)})
		for _, dir := range []string{root, both} {
			runFails(t, "gate and worker are both in "+both+", which keeps the clients of one app: give each app its own folder", "check", dir)
		}
	}
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":   "apps:\n- {name: cache, path: store}\n- {name: db, path: store}\n- {name: gate, path: both/gate.py}\n- {name: worker, path: both/worker.py}\n",
		"both/gate.py": serverOf("gate", `"bindings":["cache","db"]`), "both/worker.py": serverOf("worker", `"bindings":["db","cache"]`), "store/server.py": bindingServer,
	})
	run(t, false, "check", root)
}

func TestAnAppWithAppsInItsFolder(t *testing.T) {
	for entry, path := range map[string]string{"main.py": "orders/main.py", "server.py": "orders"} {
		t.Run(entry, func(t *testing.T) {
			root := tempDir(t)
			testfiles.Write(t, root, map[string]string{
				"holon.yaml":            "apps:\n- {name: orders, path: " + path + "}\n",
				"orders/pyproject.toml": pythonProject, "orders/" + entry: pythonServer,
				"orders/child/pyproject.toml": pythonProject, "orders/child/server.py": pythonServer,
			})
			for _, dir := range []string{root, filepath.Join(root, "orders")} {
				if out := run(t, false, "check", dir); !strings.Contains(out, "orders: read: ") || strings.Contains(out, "child: ") {
					t.Errorf("check of %s printed %q", dir, out)
				}
			}
		})
	}
}

func TestCheckOfANamedEntry(t *testing.T) {
	python := map[string]string{"pyproject.toml": pythonProject}
	golang := map[string]string{"go.mod": testfiles.Read(t, "../..", "go.mod"), "go.sum": testfiles.Read(t, "../..", "go.sum")}
	const goServer = "package main\n\nimport (\n\t\"net/http\"\n\t\"os\"\n)\n\nfunc main() { _ = http.ListenAndServe(\"127.0.0.1:\"+os.Getenv(\"PORT\"), nil) }\n"
	for _, tc := range []struct {
		entry, source, prints string
		project               map[string]string
	}{
		{"tools/main.py", pythonServer, "orders: read: ", python},
		{"src/index.ts", `import { McpServer } from "@modelcontextprotocol/server";
const server = new McpServer({ name: "example.com/orders", version: "1.0.0", description: "Orders" });
server.registerTool("read", {}, () => ({ content: [] }));
export default server;
`, "orders: read: ", map[string]string{"package.json": `{"main":"dist/index.js","dependencies":{"@modelcontextprotocol/server":"*"}}`}},
		{"cmd/orders/main.go", goServer, "serves no MCP", golang},
	} {
		t.Run(tc.entry, func(t *testing.T) {
			dir := tempDir(t)
			testfiles.Write(t, dir, tc.project)
			testfiles.Write(t, dir, map[string]string{tc.entry: tc.source, "holon.yaml": "apps:\n- {name: orders, path: " + tc.entry + "}\n"})
			if tc.project["package.json"] != "" {
				link(t, nodeModules, filepath.Join(dir, "node_modules"))
			}
			if out, printed, err := execute(t.Context(), strings.NewReader(""), "check", dir); err != nil || !strings.Contains(out+printed, tc.prints) {
				t.Fatalf("check = %v, printed %q", err, out+printed)
			}
		})
	}
	dir := tempDir(t)
	testfiles.Write(t, dir, map[string]string{"notes.txt": "", "holon.yaml": "apps:\n- {name: orders, path: notes.txt}\n"})
	runFails(t, "notes.txt cannot be an app's entry: name a .py, .ts, .js or .go file", "check", dir)
}

func TestCheckRejectsInvalidHooks(t *testing.T) {
	dir := t.TempDir()
	testfiles.Write(t, dir, map[string]string{"pyproject.toml": pythonProject, "server.py": pythonServer, "hooks/pre-deploy.sh": "exit 0\n"})
	runFails(t, "unsupported hook file", "check", dir)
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
		{"egress to a setting that server.json does not have", "holon.yaml", "apps:\n- name: orders\n  path: egress\n", "egress hosts may name only declared, non-secret inputs", false},
		{"valid image-only manifest", "holon.yaml", "apps:\n- name: orders\n  image: " + validDigest + "\n  descriptor: orders/server.json\n", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			testfiles.Write(t, root, map[string]string{
				tc.file:              tc.manifest,
				"orders/server.py":   pythonServer,
				"orders/server.json": ordersDescriptor,
				"egress/server.py":   pythonServer,
				"egress/server.json": descriptor("orders", `"egress":[{"host":"{HOST}","ports":[443]}]`),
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
}

func TestCallersWithAServerJSON(t *testing.T) {
	root := tempDir(t)
	t.Chdir(root)
	caller := map[string]string{"package.json": `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`, "server.json": ordersDescriptor}
	testfiles.Write(t, root, caller)
	testfiles.Write(t, root, map[string]string{"orders/server.py": pythonServer, "orders/pyproject.toml": pythonProject})
	site := filepath.Join(root, "site")
	testfiles.Write(t, site, caller)
	testfiles.Write(t, site, map[string]string{"tsconfig.json": tsconfig})
	link(t, nodeModules, filepath.Join(root, "node_modules"))
	commands := [][]string{{"types", "generate", "site"}, {"types", "generate", "site", "-s", "orders=./orders"}, {"check", "site"}}
	for range 2 {
		for _, args := range commands {
			runFails(t, filepath.Join(site, "server.json")+" is no longer read: name the apps it requires with -s NAME=SOURCE and delete the file", args...)
		}
		testfiles.Write(t, site, map[string]string{"server.py": "from mcp import Client\n"}) // which serves no MCP
	}
	testfiles.OK(t, os.Remove(filepath.Join(site, "server.py")))
	// Without a tsconfig.json, the folder of a project's apps gets no clients.
	run(t, false, "types", "generate")

	image := "apps:\n- {name: orders, image: 'ghcr.io/example/orders@sha256:" + strings.Repeat("a", 64) + "', descriptor: "
	testfiles.Write(t, root, map[string]string{"holon.yaml": image + "site/server.json}\n", "root.yaml": image + "server.json}\n", "tsconfig.json": tsconfig})
	for _, args := range append(commands, []string{"check", "-f", "root.yaml", "-s", "orders=./orders"}) {
		run(t, false, args...)
	}
}

func TestInitGoScaffoldsSourceAppWithTypedPage(t *testing.T) {
	goTool, err := exec.LookPath("go")
	testfiles.OK(t, err)
	repository, err := filepath.Abs("../..")
	testfiles.OK(t, err)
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
			testfiles.OK(t, os.Mkdir(project, 0o755))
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
			if tc.dir == "my-app" {
				run(t, false, "check", tc.dir)
			}
		})
	}
	t.Chdir(t.TempDir())
	testfiles.Write(t, ".", map[string]string{"holon.yaml": apps + "---\nnotes: keep\n"})
	runFails(t, "could not add second", "init", "second", "--lang", "ts")
	testfiles.Write(t, ".", map[string]string{"holon.yaml": "apps:\n  - name: taken\n    path: elsewhere\n"})
	run(t, true, "init", "taken", "--lang", "ts")
}

func TestProjectWithoutAnAppsList(t *testing.T) {
	root := tempDir(t)
	alpha, site := filepath.Join(root, "alpha"), filepath.Join(root, "site")
	writeCaller(t, alpha, "alpha", `"requires":{"beta":{}}`)
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":          "origin: https://example.com\n",
		"beta/server.py":      serverOf("beta", ""),
		"beta/pyproject.toml": pythonProject,
		"site/server.js":      "import { apps } from \"#holon-sh\";\n",
		"site/package.json":   `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
		"site/tsconfig.json":  tsconfig,
	})
	link(t, nodeModules, filepath.Join(site, "node_modules"))
	t.Chdir(root)
	run(t, false, "types", "generate", "site", "-s", "beta=./beta")
	generatesBeta := func() {
		t.Helper()
		testfiles.OK(t, os.RemoveAll(filepath.Join(alpha, "generated")))
		run(t, false, "types", "generate")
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
	t.Chdir(alpha)
	generatesBeta()
	run(t, false, "check")
	run(t, false, "types", "generate", "-s", "../beta")

	helper := map[string]string{"pyproject.toml": pythonProject, "server.py": serverOf("helper", "")}
	repo := map[string]string{".git/HEAD": "ref: refs/heads/main\n"}
	for _, tc := range []struct {
		name, dir, app, requires string
		files                    map[string]map[string]string
		client, wantErr          string
	}{
		{name: "an app is named by its project", dir: "checkout-123", app: "orders", client: "orders"},
		{name: "an app in a checkout is named by its folder", dir: "orders", app: "billing", files: map[string]map[string]string{"": repo}, client: "orders"},
		{name: "an app finds a sibling deep in a checkout", dir: "apps/web", app: "web", requires: `"requires":{"helper":{}}`, files: map[string]map[string]string{"": repo, "apps/helper": helper}, client: "helper"},
		{name: "a sibling in another checkout is not found", dir: "mine", app: "orders", requires: `"requires":{"helper":{}}`, files: map[string]map[string]string{"mine": repo, "helper": helper, "helper/.": repo}, wantErr: "dependency helper has no server"},
		{name: "an app in a folder of an app", app: "web", files: map[string]map[string]string{"helper": helper}, wantErr: "list the ones to run"},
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
		})
	}
}
