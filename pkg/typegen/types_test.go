package typegen

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	_ "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func check(t *testing.T, app string) (string, error) {
	var output bytes.Buffer
	c, _ := AppConsumer("app", app)
	err := Check(t.Context(), *c, Options{Stdout: &output, Stderr: &output})
	return output.String(), err
}

func typeScriptApp(t *testing.T) string {
	t.Helper()
	need(t, "typescript")
	app := t.TempDir()
	put(t, app, "package.json", `{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`)
	put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":false,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","types":["node"],"allowImportingTsExtensions":true}}`)
	put(t, app, ".gitignore", "node_modules\n")
	modules, installed := must(filepath.Abs("../../tooling/typescript/node_modules"))(t), filepath.Join(app, "node_modules")
	ok(t, os.Mkdir(installed, 0o755))
	for _, entry := range must(os.ReadDir(modules))(t) {
		if name := entry.Name(); name != "typescript" {
			ok(t, os.Symlink(filepath.Join(modules, name), filepath.Join(installed, strings.TrimSuffix(name, "-7"))))
		}
	}
	return app
}

func pythonApp(t *testing.T) string {
	t.Helper()
	app := t.TempDir()
	put(t, app, ".gitignore", ".venv\n")
	venv, err := filepath.Abs("../../tooling/python/.venv")
	if err == nil {
		err = os.Symlink(venv, filepath.Join(app, ".venv"))
	}
	if err != nil || exec.CommandContext(t.Context(), filepath.Join(app, ".venv", "bin", "python"), "-c", "import mypy").Run() != nil {
		t.Skip("mypy is not installed in tooling/python/.venv")
	}
	put(t, app, "pyproject.toml", "[project]\nname = \"caller\"\nversion = \"1\"\ndependencies = [\"holon-sh\"]\n")
	return app
}

func ordersServer(t *testing.T) string {
	t.Helper()
	caps := &mcp.ServerCapabilities{}
	caps.AddExtension("io.modelcontextprotocol/events", nil)
	server := mcp.NewServer(&mcp.Implementation{Name: "example.com/orders", Version: "1.0.0"}, &mcp.ServerOptions{Capabilities: caps})
	id := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`)
	caller := json.RawMessage(`{"type":"object","properties":{"caller":{"type":"string"}},"required":["caller"]}`)
	server.AddTool(&mcp.Tool{Name: "get_order", InputSchema: id, OutputSchema: caller}, func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{StructuredContent: map[string]string{"caller": r.ClientInfo().Name + "@" + r.ClientInfo().Version}}, nil
	})
	server.AddResource(&mcp.Resource{URI: "orders://summary", Name: "summary", Meta: mcp.Meta{"sh.holon/outputSchema": caller}}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "orders://summary", MIMEType: "application/json", Text: `{"caller":"anyone"}`}}}, nil
	})
	ok(t, mcp.AddReceivingCustomMethod(server, "events/list", func(context.Context, *mcp.ServerSession, *listEventsParams) (*listEventsResult, error) {
		return &listEventsResult{Events: []Event{{Name: "order.paid", Input: id, Payload: caller}}}, nil
	}))
	handler, mux := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}), http.NewServeMux()
	mux.Handle("/{$}", handler)
	mux.Handle("/mcp/shop", handler)
	served := httptest.NewServer(mux)
	t.Cleanup(served.Close)
	return served.URL
}

const pets = `openapi: 3.1.1
info: {title: Pets, version: '1'}
servers: [{url: 'https://pets.example.test'}]
paths:
  /pets/{id}:
    get:
      operationId: getPet
      parameters: [{name: id, in: path, required: true, schema: {type: string}}]
      responses:
        '200': {description: ok, content: {application/json: {schema: {$ref: '#/components/schemas/Pet'}}}}
components:
  schemas:
    Pet: {type: object, required: [name], properties: {name: {type: string}}}
`

func generateShop(t *testing.T, app, name, alias, orders string, others ...Source) {
	t.Helper()
	put(t, app, "pets.yaml", pets)
	c := must(AppConsumer(name, app))(t)
	c.Alias = alias
	c.Sources = append(others, Source{Alias: "orders", Server: Endpoint(orders)}, Source{Alias: "pet-shop", Server: OpenAPI(filepath.Join(app, "pets.yaml"))})
	ok(t, Generate(t.Context(), []Consumer{*c}, Options{}))
}

func accepts(t *testing.T, app string) {
	t.Helper()
	if output, err := check(t, app); err != nil {
		t.Fatalf("check: %v\n%s", err, output)
	}
}

func rejectsEachLine(t *testing.T, app, file, imports string, uses ...string) {
	t.Helper()
	put(t, app, file, imports+strings.Join(uses, "\n")+"\n")
	output, err := check(t, app)
	if err == nil {
		t.Fatal("accepted wrong uses")
	}
	for i, use := range uses {
		line := strings.Count(imports, "\n") + 1 + i
		if !regexp.MustCompile(fmt.Sprintf(`(?m)^%s[(:]%d[,:]`, regexp.QuoteMeta(file), line)).MatchString(output) {
			t.Errorf("accepted %s\n%s", use, output)
		}
	}
}

func runs(t *testing.T, app, orders, want string, command ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), command[0], command[1:]...)
	cmd.Dir, cmd.Env = app, append(os.Environ(), "ORDERS_MCP_URL="+orders, "PYTHONDONTWRITEBYTECODE=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if output, err := cmd.Output(); err != nil || string(output) != want+"\n" {
		t.Fatalf("%q: %v\n%s%s", command, err, output, &stderr)
	}
}

func TestTypeScriptClients(t *testing.T) {
	t.Parallel()
	app, orders := typeScriptApp(t), ordersServer(t)
	put(t, app, "package.json", `{"name":"shop","version":"1.0.0","type":"module","dependencies":{"@modelcontextprotocol/server":"^2.3.1","holon-sh":"^0.0.1","holon-ui":"^0.0.1"}}`)
	put(t, app, "server.ts", `import { McpServer } from "@modelcontextprotocol/server";
import { z } from "zod";
import { apps, createApps, ToolCallError } from "./generated/holon-sh/index.mjs";
export const used = [createApps, ToolCallError];
const server = new McpServer({ name: "example.com/shop", version: "1.2.0", description: "Shop" });
server.registerTool("get_order", { inputSchema: z.object({ id: z.string() }), outputSchema: z.object({ caller: z.string() }) }, async input => ({ content: [], structuredContent: await apps.orders.tools.get_order(input) }));
export default server;
`)
	put(t, app, "main.ts", `import { apps, createApps, type Inputs, type InputTypes, type Outputs, type OutputTypes, type Resources } from "#holon-sh";
const input: Inputs["orders"]["get_order"] = { id: "1" };
const { caller }: Outputs["orders"]["get_order"] = await apps.orders.tools.get_order(input);
const read: Resources["orders"]["orders://summary"] = await apps.orders.resources["orders://summary"].read();
const bound = createApps({ orders: { endpoint: process.env.ORDERS_MCP_URL!, scoped: true } });
const paid = async () => { for await (const { data } of await apps.orders.ext.events.subscribe("order.paid", { id: "1" })) return data.caller; };
const called: { app: string; name: string } = apps.shop.tools.get_order.prepare(input);
export type Types = [InputTypes["orders"], OutputTypes["orders"], Inputs["shop"]["get_order"], Inputs["pet-shop"]["getPet"]];
console.log(caller, read.caller, (await bound.orders.tools.get_order(input)).caller, called.app, typeof paid);
await apps.orders.close();
`)
	put(t, app, "page.ts", `import { connect, createApps } from "#holon-ui";
Object.assign(globalThis, { location: { origin: process.env.ORDERS_MCP_URL } });
const page = await connect();
const { caller } = await page.tools.get_order({ id: "1" });
const bound = createApps({ shop: { endpoint: process.env.ORDERS_MCP_URL!, scoped: true } });
console.log(caller, (await bound.shop.tools.get_order({ id: "1" })).caller);
await page.close();
`)
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{}); err != nil || IsFile(filepath.Join(app, "generated/holon-sh/index.mjs")) {
		t.Fatalf("listing the server before its clients exist: %v", err)
	}
	for range 2 {
		generateShop(t, app, "shop", "", orders)
	}
	accepts(t, app)
	savedPkg, savedServer := read(t, app, "package.json"), read(t, app, "server.ts")
	noSdkPkg := strings.ReplaceAll(savedPkg, `"@modelcontextprotocol/server"`, `"other-pkg"`)
	put(t, app, "package.json", noSdkPkg)
	put(t, app, "handler.ts", savedServer)
	put(t, app, "server.ts", `export { default } from "./handler.ts";`+"\n")
	if _, err := check(t, app); err == nil {
		t.Fatal("Check accepted undeclared @modelcontextprotocol/server imported via local module")
	}
	ok(t, os.Remove(filepath.Join(app, "handler.ts")))
	put(t, app, "server.ts", "const sdk = \"@modelcontextprotocol/server\";\nexport const load = () => import(sdk);\n")
	if _, err := check(t, app); err == nil {
		t.Fatal("Check accepted undeclared @modelcontextprotocol/server imported via string constant")
	}
	put(t, app, "package.json", strings.Replace(noSdkPkg, `"#holon-sh":`, `"#backend": {"require": "./local.cjs", "import": "@modelcontextprotocol/server"}, "#holon-sh":`, 1))
	put(t, app, "local.cjs", "module.exports = { ok: true };\n")
	put(t, app, "adapter.cjs", "module.exports = require(\"#backend\");\n")
	put(t, app, "server.ts", "// @modelcontextprotocol/server\nimport type { McpServer } from \"@modelcontextprotocol/server\";\nimport adapter from \"./adapter.cjs\";\nexport type S = McpServer;\nexport default adapter;\n")
	accepts(t, app)
	ok(t, os.Remove(filepath.Join(app, "local.cjs")))
	ok(t, os.Remove(filepath.Join(app, "adapter.cjs")))
	put(t, app, "package.json", savedPkg)
	put(t, app, "server.ts", savedServer)
	put(t, app, "lib/tsconfig.json", `{"compilerOptions":{"composite":true,"declaration":true,"outDir":"dist","rootDir":".","strict":false,"module":"NodeNext","moduleResolution":"NodeNext"},"include":["index.ts"]}`)
	put(t, app, "lib/index.ts", `export function tag(v) { return String(v); }`)
	put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":false,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","types":["node"],"allowImportingTsExtensions":true,"rootDir":"."},"include":["server.ts","main.ts","page.ts"],"references":[{"path":"./lib"}]}`)
	put(t, app, "hooks/pre-deploy.ts", `import { apps } from "#holon-sh"; import { tag } from "../lib/index.js"; export async function run() { await apps.orders.tools.get_order({ id: tag(1) }); }`)
	accepts(t, app)
	rejectsEachLine(t, app, "hooks/pre-deploy.ts", "import { apps } from \"#holon-sh\";\n", `export const bad = () => apps.orders.tools.get_order({ order: "1" });`)
	ok(t, os.RemoveAll(filepath.Join(app, "hooks")))
	ok(t, os.RemoveAll(filepath.Join(app, "lib")))
	put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":false,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","types":["node"],"allowImportingTsExtensions":true}}`)
	runs(t, app, orders, "example.com/shop@1.2.0 anyone example.com/shop@1.2.0 shop function", "node", "main.ts")
	runs(t, app, orders, "example.com/shop@1.2.0 example.com/shop@1.2.0", "node", "page.ts")
	rejectsEachLine(t, app, "wrong.ts", "import { apps, createApps, type Inputs, type Resources } from \"#holon-sh\";\nimport { connect, createApps as bind } from \"#holon-ui\";\nconst page = await connect();\n",
		`apps.orders.tools.get_order({ order: "1" });`, `(await apps.orders.tools.get_order({ id: "1" })).total;`,
		`apps.orders.resources["orders://other"];`, `(await apps.orders.resources["orders://summary"].read()).total;`,
		`apps.orders.ext.events.subscribe("order.paid", { order: "1" });`, `(await apps["pet-shop"].tools.getPet({ id: "1" })).nmae;`,
		`apps["pet-shop"].resources["orders://summary"];`, `apps.shop.tools.get_order({ id: "1" });`,
		`apps.shop.tools.get_order.prepare({ order: "1" });`, `createApps({ shop: { endpoint: "" } });`,
		`export const input: Inputs["orders"]["get_order"] = { order: "1" };`, `export const read: Resources["orders"]["orders://summary"] = { total: 1 };`,
		`page.tools.get_order({ order: "1" });`, `bind({ billing: { endpoint: "" } });`,
	)
	t.Run("hooks outside the project", func(t *testing.T) {
		app := t.TempDir()
		ok(t, os.MkdirAll(filepath.Join(app, "node_modules"), 0o755))
		ok(t, os.Symlink(must(filepath.Abs("../../tooling/typescript/node_modules/typescript-7"))(t), filepath.Join(app, "node_modules", "typescript")))
		put(t, app, "package.json", `{"type":"module","imports":{"#util":"./dist/util.js"}}`)
		put(t, app, "src/util.ts", `export const local = (n: number): string => String(n);`)
		put(t, app, "src/deep/out.ts", `import { shared } from "../../hooks/shared.js"; export const out: number = shared;`)
		put(t, app, "lib/index.ts", `export function tag(v) { return String(v); }`)
		put(t, app, "lib/tsconfig.json", `{"compilerOptions":{"composite":true,"outDir":"dist","strict":false,"module":"NodeNext"}}`)
		put(t, app, "sub/tsconfig.json", `{"compilerOptions":{"module":"NodeNext","noEmit":true},"files":["index.ts"]}`)
		put(t, app, "sub/index.ts", `export const sub = 1;`)
		put(t, app, "bad/tsconfig.json", `{"compilerOptions":{"composite":true,"module":"NodeNext"}}`)
		put(t, app, "bad/index.ts", `export const count: number = "1";`)
		put(t, app, "globals/tsconfig.json", `{"compilerOptions":{"noLib":true,"types":[]},"files":["index.ts"]}`)
		put(t, app, "globals/index.ts", `export const count = 1;`)
		put(t, app, "hooks/shared.ts", `export const shared = 1;`)
		put(t, app, "hooks/pre-deploy.ts", `import { local } from "#util"; import { tag } from "../lib/index.js"; import { shared } from "./shared.js"; export const label: string = local(shared) + tag(1);`)
		put(t, app, "hooks/post-deploy.cts", `import { local } from "#util"; export const label: string = local(1);`)
		put(t, app, "hooks/wrong.ts", "import { tag } from \"../lib/index.js\";\nexport const é: string = \"é\", label: number = tag(1);")
		const wrong, outside = "hooks/wrong.ts(2,31): error TS2322: ", "error TS6059: "
		for _, tc := range []struct{ project, hook, want string }{
			{`"include":["src/*.ts"],"references":[{"path":"./lib"}]`, "hooks/pre-deploy.ts", ""},
			{`"include":["src/*.ts"],"references":[{"path":"./lib"}]`, "hooks/post-deploy.cts", ""},
			{`"include":["src/*.ts"],"references":[{"path":"./lib"}]`, "hooks/wrong.ts", wrong},
			{`"files":[],"references":[{"path":"./lib"},{"path":"./sub"}]`, "hooks/pre-deploy.ts", ""},
			{`"files":[],"references":[{"path":"./lib"},{"path":"./sub"}]`, "hooks/wrong.ts", wrong},
			{`"include":["src/*.ts"],"references":[{"path":"./lib"},{"path":"./bad"}]`, "hooks/pre-deploy.ts", "bad/index.ts(1,14): error TS2322: "},
			{`"include":["src/*.ts","hooks/shared.ts"],"references":[{"path":"./lib"}]`, "hooks/shared.ts", outside},
			{`"include":["src/*.ts","hooks/shared.ts"],"references":[{"path":"./lib"}]`, "hooks/pre-deploy.ts", outside},
			{`"files":["src/deep/out.ts"],"references":[{"path":"./lib"}]`, "hooks/pre-deploy.ts", "src/deep/out.ts(1,24): " + outside},
			{`"files":[],"references":[{"path":"./lib"},{"path":"./globals"}]`, "hooks/shared.ts", "error TS2318: "},
			{`"include":["src/*.ts"],"references":[{"path":"./lib"}],`, "hooks/pre-deploy.ts", ""},
			{`"include":["src/*.ts"],"references":[{"path":"./lib"}]]`, "hooks/pre-deploy.ts", "tsconfig.json(1,"},
		} {
			put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"incremental":true,"module":"NodeNext","rootDir":"src","outDir":"dist"},`+tc.project+`}`)
			cmd := exec.CommandContext(t.Context(), "node", CheckArgs(CheckSpec{Language: "typescript", Extra: []string{tc.hook}, HasConfig: true})...)
			cmd.Dir = app
			if out, err := cmd.CombinedOutput(); !strings.HasPrefix(string(out), tc.want) || (err == nil) != (tc.want == "") || tc.want == wrong && strings.Count(string(out), "error TS") != 1 {
				t.Errorf("%s under %s = %v\n%s", tc.hook, tc.project, err, out)
			}
		}
		for _, pattern := range []string{"dist", "*/dist", "*.tsbuildinfo"} {
			if left := must(filepath.Glob(filepath.Join(app, pattern)))(t); left != nil {
				t.Errorf("the check left %v", left)
			}
		}
	})
}

func TestPythonClients(t *testing.T) {
	t.Parallel()
	app, orders := pythonApp(t), ordersServer(t)
	put(t, app, "server.py", `from mcp.server import MCPServer
from holon.apps import Apps, Inputs, InputTypes, Outputs, OutputTypes, apps, create_apps
CALL = apps.shop.prepare(apps.shop.Tools.get_order, id="1")
server = MCPServer("example.com/shop", version="1.2.0", description="Shop")
@server.tool()
async def get_order(id: str) -> str:
    return (await apps.orders.tools.get_order(id=id))["caller"]
`)
	put(t, app, "main.py", `import asyncio, os
from holon.apps import Apps, Inputs, InputTypes, Outputs, OutputTypes, apps, create_apps
TYPES = (InputTypes.orders, OutputTypes.orders, Inputs.pet_shop.getPet, apps.class_.Tools.lookup)
async def ask(orders: Apps.orders) -> Outputs.orders.get_order:
    return await orders.tools.get_order(id="1")
async def main() -> None:
    order: Inputs.orders.get_order = {"id": "1"}
    answer = await apps.orders.tools.get_order(**order)
    bound = await ask(create_apps({"orders": {"endpoint": os.environ.pop("ORDERS_MCP_URL")}}).orders)
    print(answer["caller"], bound["caller"], apps.shop.prepare(apps.shop.Tools.get_order, id="1"))
asyncio.run(main())
`)
	for range 2 {
		generateShop(t, app, "till", "shop", orders, Source{Alias: "class", Server: must(NewDocument(ordersMetadata()))(t)})
	}
	if _, err := os.Stat(filepath.Join(app, "holon", "apps", "orders_events")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected Python events package: %v", err)
	}
	put(t, app, "mypy.py", "raise RuntimeError('local mypy executed')\n")
	accepts(t, app)
	ok(t, os.Remove(filepath.Join(app, "mypy.py")))
	runs(t, app, orders, "example.com/shop@1.2.0 example.com/shop@1.2.0 {'app': 'shop', 'name': 'get_order', 'arguments': {'id': '1'}}", filepath.Join(app, ".venv", "bin", "python"), "main.py")
	rejectsEachLine(t, app, "wrong.py", "from holon.apps import Apps, Inputs, apps, create_apps\nasync def wrong() -> None:\n",
		`    await apps.orders.tools.get_order(order="1")`, `    (await apps.orders.tools.get_order(id="1"))["total"]`,
		`    (await apps.pet_shop.tools.getPet(id="1"))["nmae"]`, `    pets: Apps.pet_shop = apps.orders`,
		`    apps.shop.tools`, `    apps.shop.prepare(apps.shop.Tools.get_order, order="1")`,
		`    apps.shop.prepare(apps.orders.Tools.get_order, id="1")`, `    order: Inputs.orders.get_order = {"order": "1"}`,
	)
	ok(t, must(Prepare(t.Context(), []Consumer{{Name: "till", Alias: "shop", Dir: app, Targets: []string{TargetPy}, ServerUnread: true}}, Options{}))(t).WriteClients("till", app))
	must(ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{}))(t)
}

func TestGoClients(t *testing.T) {
	t.Parallel()
	app, orders := t.TempDir(), ordersServer(t)
	for _, name := range []string{"go.mod", "go.sum"} {
		put(t, app, name, strings.Replace(read(t, "../..", name), "module github.com/holon-sh/cli\n", "module example.com/shop\n", 1))
	}
	put(t, app, "server.json", `{"name":"example.com/shop","version":"1.2.0","description":"Shop"}`)
	put(t, app, "server.go", "package main\n\nconst protocol = \"mcp\"\n")
	put(t, app, "main.go", `package main
import (
	"context"; "encoding/json"; "fmt"
	holon "github.com/holon-sh/sdk-go"
	"example.com/shop/holon/orders"; "example.com/shop/holon/petshop"
)
func main() {
	dep := &holon.Dependency{Name: "orders", Tools: orders.Tools}
	order, err := orders.Client{Caller: dep}.GetOrder(context.Background(), orders.GetOrderInput{Id: "1"})
	call, _ := json.Marshal(dep.Prepare(orders.Client.GetOrder, orders.GetOrderInput{Id: "1"}))
	fmt.Println(order.Caller != "", err, string(call), len(petshop.Tools))
}
`)
	for range 2 {
		generateShop(t, app, "shop", "", orders)
	}
	runs(t, app, orders, `true <nil> {"app":"orders","name":"get_order","arguments":{"id":"1"}} 1`, "go", "run", ".")
	t.Run("page without server contract", func(t *testing.T) {
		ui := typeScriptApp(t)
		put(t, ui, "package.json", `{"type":"module","dependencies":{"holon-ui":"^0.0.1"}}`)
		put(t, ui, "server.json", `{"name":"example.com/shop","version":"1.2.0","description":"Shop"}`)
		put(t, ui, "server.go", "package main\n\nconst protocol = \"mcp\"\n")
		generateShop(t, ui, "shop", "", orders)
		runs(t, ui, orders, "false true", "node", "--input-type=module", "-e", `import * as ui from "#holon-ui"; console.log("connect" in ui, "createApps" in ui);`)
		rejectsEachLine(t, ui, "wrong.ts", "", `import { connect } from "#holon-ui"; export const c = connect;`)
	})
}

func TestGoServerContractExtraction(t *testing.T) {
	t.Parallel()
	serverCode := `package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	if os.Getenv("HOLON_EXTRACT") != "1" {
		os.Exit(9)
	}
	if !strings.Contains(os.Getenv("HOLON_EXTRACT_EXTENSIONS"), "io.modelcontextprotocol/files") || os.Getenv("TZ") != "UTC" {
		fmt.Fprintf(os.Stderr, "unexpected env: ext=%q tz=%q\n", os.Getenv("HOLON_EXTRACT_EXTENSIONS"), os.Getenv("TZ"))
		os.Exit(2)
	}
	fmt.Print(` + "`" + `{"serverInfo":{"name":"example.com/go-orders","version":"1.2.0","description":"Go orders"},"capabilities":{"tools":{},"resources":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"greet","description":"Greet caller.","inputSchema":{"type":"object","properties":{"name":{"type":"string","description":"Who to greet."}},"required":["name"],"additionalProperties":false},"outputSchema":{"type":"object","properties":{"result":{"type":"string"}},"required":["result"],"additionalProperties":false}}]}]},"resources/list":{"pages":[{"resources":[{"uri":"orders://list","name":"list","_meta":{"sh.holon/outputSchema":{"type":"object","properties":{"count":{"type":"integer"}}}}}]}]}}}` + "`" + `)
}
`
	t.Run("extracts contract, findings, binding, and drift via HOLON_EXTRACT", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		put(t, dir, "go.mod", "module example.com/goorders\n\ngo 1.27\n")
		put(t, dir, "server.go", serverCode)

		doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: dir}}, Options{})
		if err != nil || doc.Identity != (Identity{"example.com/go-orders", "1.2.0"}) || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "greet" || len(doc.Schema.Resources) != 1 {
			t.Fatalf("ResolveDocument without server.json = %+v, %v", doc, err)
		}

		put(t, dir, "server.json", `{"name":"example.com/other","version":"1.2.0","description":"Other"}`)
		findings, err := Findings(t.Context(), Path{Dir: dir}, Options{})
		if err != nil || len(findings) == 0 || !strings.Contains(findings[0].Message, "example.com/other") || !strings.Contains(findings[0].Message, "example.com/go-orders") {
			t.Fatalf("Findings mismatch = %+v, %v", findings, err)
		}

		put(t, dir, "server.json", `{"name":"example.com/go-orders","version":"1.2.0","description":"Go orders","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"binding":true}}}}`)
		if _, err := Findings(t.Context(), Path{Dir: dir}, Options{}); err == nil || !strings.Contains(err.Error(), `tool "bind"`) {
			t.Fatalf("Findings binding = %v, want missing bind tool", err)
		}

		put(t, dir, "server.json", `{"name":"example.com/go-orders","version":"1.2.0","description":"Go orders"}`)
		stale := &Metadata{Identity: Identity{"example.com/go-orders", "1.2.0"}, Schema: &Contract{Tools: []Tool{statusTool}}}
		committedContract(t, dir, stale)
		consumer := Consumer{Name: "caller", Dir: t.TempDir(), Targets: []string{TargetGo}, Sources: []Source{{Alias: "orders", Server: Path{Dir: dir}}}}
		if _, err := Prepare(t.Context(), []Consumer{consumer}, Options{}); err == nil || !strings.Contains(err.Error(), "stale") {
			t.Fatalf("Prepare with stale contract = %v, want stale error", err)
		}
		ok(t, os.Remove(filepath.Join(dir, ContractFile)))
		prepared := must(Prepare(t.Context(), []Consumer{consumer}, Options{}))(t)
		if ref := prepared.Metadata()["caller"].Requires["orders"]; prepared.Documents()[ref] == nil || prepared.Documents()[ref].Schema.Tools[0].Name != "greet" {
			t.Fatalf("Prepare from Go server = %+v", prepared.Documents()[ref])
		}
	})

	t.Run("detects HOLON_EXTRACT in resolved sdk-go module", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		put(t, root, "fakesdk/go.mod", "module github.com/holon-sh/sdk-go\n\ngo 1.27\n")
		put(t, root, "fakesdk/extract.go", `package holon
import (
	"fmt"
	"os"
)
func Serve() error {
	if os.Getenv("HOLON_EXTRACT") == "1" {
		fmt.Print(`+"`"+`{"serverInfo":{"name":"example.com/via-sdk","version":"1.0.0","description":"Via SDK"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"ping","inputSchema":{"type":"object"}}]}]}}}`+"`"+`)
		return nil
	}
	return nil
}
`)
		app := filepath.Join(root, "app")
		put(t, app, "go.mod", "module example.com/app\n\ngo 1.27\n\nrequire github.com/holon-sh/sdk-go v0.0.0\n\nreplace github.com/holon-sh/sdk-go => ../fakesdk\n")
		put(t, app, "server.go", "package main\n\nimport holon \"github.com/holon-sh/sdk-go\"\n\nfunc main() { _ = holon.Serve() }\n")
		doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{})
		if err != nil || doc.Identity.Name != "example.com/via-sdk" || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "ping" {
			t.Fatalf("ResolveDocument via sdk-go = %+v, %v", doc, err)
		}
	})

	t.Run("does not execute legacy Go servers lacking HOLON_EXTRACT", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		put(t, dir, "go.mod", "module example.com/legacy\n\ngo 1.27\n")
		put(t, dir, "server.json", `{"name":"example.com/orders","version":"1.0.0","description":"Legacy"}`)
		put(t, dir, "server.go", "package main\n\nconst protocol = \"mcp\"\n\nfunc main() { panic(\"must not execute legacy server\") }\n")

		if findings, err := Findings(t.Context(), Path{Dir: dir}, Options{}); err != nil || len(findings) != 0 {
			t.Fatalf("Findings legacy Go = %+v, %v", findings, err)
		}
		if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: dir}}, Options{}); err == nil {
			t.Fatal("ResolveDocument succeeded on legacy Go server without committed contract")
		}
		committedContract(t, dir, ordersMetadata())
		doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: dir}}, Options{})
		if err != nil || doc.Schema == nil || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "lookup" {
			t.Fatalf("ResolveDocument legacy Go with committed contract = %+v, %v", doc, err)
		}
	})

	t.Run("scrubs non-toolchain environment and overlays missing go:embed assets", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		put(t, dir, "go.mod", "module example.com/embedded\n\ngo 1.27\n")
		put(t, dir, "server.go", `package main

import (
	"embed"
	"fmt"
	"os"
)

//go:embed dist/mcp/index.html
var pageHTML []byte

//go:embed all:dist
var pageFS embed.FS

func main() {
	_, _ = pageHTML, pageFS
	if os.Getenv("HOLON_EXTRACT") != "1" {
		os.Exit(9)
	}
	if secret := os.Getenv("SECRET_API_TOKEN"); secret != "" {
		fmt.Fprintf(os.Stderr, "leaked secret: %s\n", secret)
		os.Exit(2)
	}
	if p := os.Getenv("PATH"); p != "" {
		fmt.Fprintf(os.Stderr, "leaked PATH: %s\n", p)
		os.Exit(3)
	}
	if gp := os.Getenv("GOPATH"); gp != "" {
		fmt.Fprintf(os.Stderr, "leaked GOPATH: %s\n", gp)
		os.Exit(4)
	}
	if h := os.Getenv("HOME"); h == "" || h == `+"`"+os.Getenv("HOME")+"`"+` {
		fmt.Fprintf(os.Stderr, "expected isolated HOME, got: %s\n", h)
		os.Exit(5)
	}
	fmt.Print(`+"`"+`{"serverInfo":{"name":"example.com/embedded","version":"1.0.0","description":"Embedded"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"status","inputSchema":{"type":"object"}}]}]}}}`+"`"+`)
}
`)
		env := append(os.Environ(), "SECRET_API_TOKEN=super-secret")
		doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: dir}}, Options{Env: env})
		if err != nil || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "status" {
			t.Fatalf("ResolveDocument with missing dist/ = %+v, %v", doc, err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "dist")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("overlay dirtied working tree with dist/: %v", statErr)
		}
	})

	t.Run("extracts clean-checkout Go consumer importing generated dependency clients", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		invDir, ordDir := filepath.Join(root, "inventory"), filepath.Join(root, "orders")
		put(t, invDir, "go.mod", "module example.com/inventory\n\ngo 1.27\n")
		put(t, invDir, "server.go", serverCode)

		for _, name := range []string{"go.mod", "go.sum"} {
			put(t, ordDir, name, strings.Replace(read(t, "../..", name), "module github.com/holon-sh/cli\n", "module example.com/orders\n", 1))
		}
		put(t, ordDir, "server.json", `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`)
		put(t, ordDir, "server.go", `package main

import (
	"fmt"
	"os"

	"example.com/orders/holon/inventory"
)

func main() {
	if os.Getenv("HOLON_EXTRACT") != "1" {
		os.Exit(9)
	}
	if len(inventory.Tools) != 1 {
		fmt.Fprintf(os.Stderr, "expected 1 inventory tool, got %d\n", len(inventory.Tools))
		os.Exit(2)
	}
	fmt.Print(`+"`"+`{"serverInfo":{"name":"example.com/orders","version":"1.0.0","description":"Orders"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"place","inputSchema":{"type":"object"}}]}]}}}`+"`"+`)
}
`)
		invConsumer := Consumer{Name: "inventory", Dir: invDir, Server: Path{Dir: invDir}}
		ordConsumer := Consumer{
			Name: "orders", Dir: ordDir, Server: Path{Dir: ordDir},
			Targets: []string{TargetGo}, Sources: []Source{{Alias: "inventory", Server: Path{Dir: invDir}}},
		}
		ok(t, Generate(t.Context(), []Consumer{ordConsumer, invConsumer}, Options{}))
		if !IsFile(filepath.Join(ordDir, "holon", "inventory", "client.go")) {
			t.Fatal("expected generated Go inventory client")
		}
	})

	t.Run("downloads uncached sdk-go module from proxy and reports offline error", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		proxyDir := filepath.Join(root, "proxy")
		modVerDir := filepath.Join(proxyDir, "github.com", "holon-sh", "sdk-go", "@v")
		ok(t, os.MkdirAll(modVerDir, 0o755))
		modFile := "module github.com/holon-sh/sdk-go\n\ngo 1.27\n"
		sdkGoSrc := `package holon
import (
	"fmt"
	"os"
)
func Serve() error {
	if os.Getenv("HOLON_EXTRACT") == "1" {
		fmt.Print(` + "`" + `{"serverInfo":{"name":"example.com/from-proxy","version":"1.0.0","description":"Proxy SDK"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"pong","inputSchema":{"type":"object"}}]}]}}}` + "`" + `)
		return nil
	}
	return nil
}
`
		put(t, modVerDir, "v0.1.0.info", `{"Version":"v0.1.0","Time":"2026-01-01T00:00:00Z"}`)
		put(t, modVerDir, "v0.1.0.mod", modFile)
		var zipBuf bytes.Buffer
		zw := zip.NewWriter(&zipBuf)
		for name, content := range map[string]string{
			"github.com/holon-sh/sdk-go@v0.1.0/go.mod":     modFile,
			"github.com/holon-sh/sdk-go@v0.1.0/extract.go": sdkGoSrc,
		} {
			w, err := zw.Create(name)
			ok(t, err)
			_, err = w.Write([]byte(content))
			ok(t, err)
		}
		ok(t, zw.Close())
		ok(t, os.WriteFile(filepath.Join(modVerDir, "v0.1.0.zip"), zipBuf.Bytes(), 0o644))

		app := filepath.Join(root, "app")
		put(t, app, "go.mod", "module example.com/proxyapp\n\ngo 1.27\n\nrequire github.com/holon-sh/sdk-go v0.1.0\n")
		put(t, app, "server.go", "package main\n\nimport holon \"github.com/holon-sh/sdk-go\"\n\nfunc main() { _ = holon.Serve() }\n")

		// Offline with empty cache must report missing sdk-go instead of silently skipping Findings.
		offlineCache := filepath.Join(root, "empty-offline-cache")
		offlineEnv := append(os.Environ(), "GOMODCACHE="+offlineCache, "GOPROXY=off", "GOSUMDB=off")
		if _, err := Findings(t.Context(), Path{Dir: app}, Options{Env: offlineEnv}); err == nil || !strings.Contains(err.Error(), GoRuntimeModule) {
			t.Fatalf("offline Findings = %v, want error naming %s", err, GoRuntimeModule)
		}

		// With local module proxy and initially empty cache, goSupportsExtract downloads and extracts cleanly.
		onlineCache := filepath.Join(root, "empty-online-cache")
		t.Cleanup(func() {
			_ = filepath.WalkDir(onlineCache, func(p string, d os.DirEntry, err error) error {
				if err == nil {
					if d.IsDir() {
						_ = os.Chmod(p, 0o755)
					} else {
						_ = os.Chmod(p, 0o644)
					}
				}
				return nil
			})
		})
		proxyURL := "file://" + filepath.ToSlash(proxyDir)
		onlineEnv := append(os.Environ(), "GOMODCACHE="+onlineCache, "GOPROXY="+proxyURL, "GOSUMDB=off")
		doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{Env: onlineEnv})
		if err != nil || doc.Identity.Name != "example.com/from-proxy" || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "pong" {
			t.Fatalf("ResolveDocument from uncached proxy = %+v, %v", doc, err)
		}
	})

	t.Run("nested Go server overlays generated dependency clients at consumer root", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		invDir := filepath.Join(root, "inventory")
		put(t, invDir, "go.mod", "module example.com/inventory\n\ngo 1.27\n")
		put(t, invDir, "server.go", `package main
import (
	"fmt"
	"os"
)
func main() {
	if os.Getenv("HOLON_EXTRACT") == "1" {
		fmt.Print(`+"`"+`{"serverInfo":{"name":"example.com/inventory","version":"1.0.0","description":"Inventory"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"checkStock","inputSchema":{"type":"object","properties":{"sku":{"type":"string"}},"required":["sku"]}}]}]}}}`+"`"+`)
	}
}
`)
		ordDir := filepath.Join(root, "orders")
		for _, name := range []string{"go.mod", "go.sum"} {
			put(t, ordDir, name, strings.Replace(read(t, "../..", name), "module github.com/holon-sh/cli\n", "module example.com/orders\n", 1))
		}
		put(t, ordDir, "server/server.go", `package main
import (
	"fmt"
	"os"

	inventory "example.com/orders/holon/inventory"
)
func main() {
	if os.Getenv("HOLON_EXTRACT") == "1" {
		if len(inventory.Tools) != 1 {
			os.Exit(2)
		}
		fmt.Print(`+"`"+`{"serverInfo":{"name":"example.com/orders","version":"1.0.0","description":"Orders"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"place","inputSchema":{"type":"object"}}]}]}}}`+"`"+`)
	}
}
`)
		invConsumer := Consumer{Name: "inventory", Dir: invDir, Server: Path{Dir: invDir}}
		ordConsumer := Consumer{
			Name: "orders", Dir: ordDir, Server: Path{Dir: filepath.Join(ordDir, "server")},
			Targets: []string{TargetGo}, Sources: []Source{{Alias: "inventory", Server: Path{Dir: invDir}}},
		}
		ok(t, Generate(t.Context(), []Consumer{ordConsumer, invConsumer}, Options{}))
		if !IsFile(filepath.Join(ordDir, "holon", "inventory", "client.go")) {
			t.Fatal("expected generated Go inventory client at consumer root")
		}
		if IsFile(filepath.Join(ordDir, "server", "holon", "inventory", "client.go")) {
			t.Fatal("unexpected Go client under server subdirectory")
		}
	})

	t.Run("honors GOWORK=off, vendored sdk-go offline, and hidden files in embed dirs", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		// 1. GOWORK=off ignores parent go.work replacement.
		wsRoot := filepath.Join(root, "ws")
		sdkLocal := filepath.Join(wsRoot, "sdk-local")
		put(t, sdkLocal, "go.mod", "module github.com/holon-sh/sdk-go\n\ngo 1.27\n")
		put(t, sdkLocal, "sdk.go", `package holon
import ("fmt"; "os")
func Serve() error {
	if os.Getenv("HOLON_EXTRACT") == "1" {
		fmt.Print(`+"`"+`{"serverInfo":{"name":"example.com/from-mod","version":"1.0.0","description":"From mod"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"modTool","inputSchema":{"type":"object"}}]}]}}}`+"`"+`)
	}
	return nil
}
`)
		sdkWork := filepath.Join(wsRoot, "sdk-work")
		put(t, sdkWork, "go.mod", "module github.com/holon-sh/sdk-go\n\ngo 1.27\n")
		put(t, sdkWork, "sdk.go", `package holon
import ("fmt"; "os")
func Serve() error {
	if os.Getenv("HOLON_EXTRACT") == "1" {
		fmt.Print(`+"`"+`{"serverInfo":{"name":"example.com/from-work","version":"1.0.0","description":"From work"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"workTool","inputSchema":{"type":"object"}}]}]}}}`+"`"+`)
	}
	return nil
}
`)
		wsApp := filepath.Join(wsRoot, "app")
		put(t, wsApp, "go.mod", "module example.com/wsapp\n\ngo 1.27\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n\nreplace github.com/holon-sh/sdk-go => ../sdk-local\n")
		put(t, wsApp, "server.go", "package main\n\nimport holon \"github.com/holon-sh/sdk-go\"\n\nfunc main() { _ = holon.Serve() }\n")
		put(t, wsRoot, "go.work", "go 1.27\n\nuse ./app\n\nreplace github.com/holon-sh/sdk-go => ./sdk-work\n")

		docOff, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: wsApp}}, Options{Env: append(os.Environ(), "GOWORK=off")})
		if err != nil || docOff.Schema == nil || len(docOff.Schema.Tools) != 1 || docOff.Schema.Tools[0].Name != "modTool" {
			t.Fatalf("ResolveDocument with GOWORK=off = %+v, %v", docOff, err)
		}

		// 2. Vendored sdk-go extracts offline with empty GOMODCACHE.
		vendored := filepath.Join(root, "vendored")
		put(t, vendored, "go.mod", "module example.com/vendored\n\ngo 1.27\n\nrequire github.com/holon-sh/sdk-go v0.1.0\n")
		put(t, vendored, "vendor/modules.txt", "# github.com/holon-sh/sdk-go v0.1.0\n## explicit; go 1.27\ngithub.com/holon-sh/sdk-go\n")
		put(t, vendored, "vendor/github.com/holon-sh/sdk-go/sdk.go", `package holon
import ("fmt"; "os")
func Serve() error {
	if os.Getenv("HOLON_EXTRACT") == "1" {
		fmt.Print(`+"`"+`{"serverInfo":{"name":"example.com/vendored","version":"1.0.0","description":"Vendored"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"vendoredTool","inputSchema":{"type":"object"}}]}]}}}`+"`"+`)
	}
	return nil
}
`)
		put(t, vendored, "server.go", "package main\n\nimport holon \"github.com/holon-sh/sdk-go\"\n\nfunc main() { _ = holon.Serve() }\n")
		offlineEnv := append(os.Environ(), "GOMODCACHE="+filepath.Join(root, "empty-vendor-cache"), "GOPROXY=off", "GOSUMDB=off", "GOWORK=off")
		docVendor, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: vendored}}, Options{Env: offlineEnv})
		if err != nil || docVendor.Schema == nil || len(docVendor.Schema.Tools) != 1 || docVendor.Schema.Tools[0].Name != "vendoredTool" {
			t.Fatalf("ResolveDocument with vendored sdk-go offline = %+v, %v", docVendor, err)
		}

		// 3. Hidden marker dist/.gitkeep does not satisfy //go:embed dist (without all:), while all:dist does.
		embedHidden := filepath.Join(root, "embed-hidden")
		put(t, embedHidden, "go.mod", "module example.com/embedhidden\n\ngo 1.27\n")
		put(t, embedHidden, "dist/.gitkeep", "")
		put(t, embedHidden, "alldist/.gitkeep", "")
		put(t, embedHidden, "server.go", `package main
import (
	"embed"
	"fmt"
	"os"
)
//go:embed dist
var distFS embed.FS

//go:embed all:alldist
var allDistFS embed.FS

func main() {
	_, _ = distFS, allDistFS
	if os.Getenv("HOLON_EXTRACT") == "1" {
		fmt.Print(`+"`"+`{"serverInfo":{"name":"example.com/embedhidden","version":"1.0.0","description":"Embed hidden"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"ok","inputSchema":{"type":"object"}}]}]}}}`+"`"+`)
	}
}
`)
		docEmbed, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: embedHidden}}, Options{})
		if err != nil || docEmbed.Schema == nil || len(docEmbed.Schema.Tools) != 1 || docEmbed.Schema.Tools[0].Name != "ok" {
			t.Fatalf("ResolveDocument with dist/.gitkeep embed = %+v, %v", docEmbed, err)
		}
	})
}
func TestTypeScriptTopologicalSignatures(t *testing.T) {
	t.Parallel()
	need(t, "typescript")
	tsNodeModules := must(filepath.Abs("../../tooling/typescript/node_modules"))(t)
	root := t.TempDir()
	ordersDir := filepath.Join(root, "orders")
	checkoutDir := filepath.Join(root, "checkout")

	writeOrders := func(field string) {
		put(t, ordersDir, "package.json", `{"type":"module","dependencies":{"@modelcontextprotocol/server":"^2.6.0","zod":"^4.6.7"}}`)
		put(t, ordersDir, "server.json", `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`)
		put(t, ordersDir, "server.ts", fmt.Sprintf(`import { createMcpHandler, McpServer } from "@modelcontextprotocol/server";
import { z } from "zod";
export default createMcpHandler(() => {
  const server = new McpServer({ name: "example.com/orders", version: "1.0.0" });
  server.registerTool("get", {
    inputSchema: z.object({ id: z.string() }),
    outputSchema: z.object({ id: z.string(), %s: z.number() }),
  }, () => ({ content: [], structuredContent: { id: "1", %s: 100 } }));
  return server;
});
`, field, field))
	}
	writeOrders("total")
	ok(t, os.Symlink(tsNodeModules, filepath.Join(ordersDir, "node_modules")))
	put(t, ordersDir, ".gitignore", "node_modules\n")

	put(t, checkoutDir, ".gitignore", "node_modules\n")
	put(t, checkoutDir, "package.json", `{"type":"module","imports":{"#holon-sh":"./generated/holon-sh/index.mjs"},"dependencies":{"holon-sh":"^0.0.1","@modelcontextprotocol/server":"^2.6.0"}}`)
	put(t, checkoutDir, "tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","allowImportingTsExtensions":true}}`)
	put(t, checkoutDir, "server.json", `{"name":"example.com/checkout","version":"1.0.0","description":"Checkout"}`)
	// Fake holon-sh package using REAL typescript/sync (native tsgo subprocess) under restricted --permission
	// to derive checkout's outputSchema from `#holon-sh`'s generated `Outputs["orders"]["get"]`.
	outsideSecret := filepath.Join(t.TempDir(), "secret.txt")
	ok(t, os.WriteFile(outsideSecret, []byte("top-secret"), 0o600))
	put(t, checkoutDir, "node_modules/holon-sh/package.json", `{"name":"holon-sh","type":"module","exports":{"./app":"./app.mjs","./signatures":"./signatures.mjs","./runtime":"./runtime.mjs"}}`)
	put(t, checkoutDir, "node_modules/holon-sh/runtime.mjs", `export class ToolCallError extends Error {}
export const createApps = () => ({});
export const bindApps = () => ({});
`)
	put(t, checkoutDir, "node_modules/holon-sh/signatures.mjs", fmt.Sprintf(`import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { join } from "node:path";
export function deriveAll(dir, { clients } = {}) {
  if (process.env.SECRET_API_KEY) throw new Error("secret env leaked into deriveAll");
  let denied = false;
  try { readFileSync(%q, "utf8"); } catch (e) { denied = e?.code === "ERR_ACCESS_DENIED"; }
  if (!denied) throw new Error("deriveAll read outside allowed roots");
  const req = createRequire(join(dir, "package.json"));
  const { API } = req("typescript/sync");
  const api = new API({ cwd: dir });
  try {
    const snap = api.createSnapshot({ openProjects: [join(dir, "tsconfig.json")] });
    const proj = snap.getConfiguredProject(join(dir, "tsconfig.json"));
    const sf = proj.program.getSourceFile(join(dir, "server.ts"));
    if (!sf) throw new Error("server.ts not in project");
    const ordersTypes = readFileSync(join(dir, "generated/holon-sh/tools/orders/index.d.mts"), "utf8");
    const props = {};
    for (const m of ordersTypes.matchAll(/\b(total|totalCents)\??:\s*number/g)) props[m[1]] = { type: "number" };
    if (Object.keys(props).length === 0) throw new Error("missing orders output fields from #holon-sh");
    return {
      version: 1,
      files: {
        "server.ts": {
          inspect: {
            description: "Inspect order.",
            inputSchema: { type: "object", properties: { id: { type: "string" } }, required: ["id"] },
            outputSchema: { type: "object", properties: props, required: Object.keys(props) },
          },
        },
      },
    };
  } finally {
    api.close();
  }
}
`, outsideSecret))
	put(t, checkoutDir, "node_modules/holon-sh/app.mjs", `import { getCallSites } from "node:util";
import { fileURLToPath } from "node:url";
import { relative, sep } from "node:path";
import { createMcpHandler, McpServer, fromJsonSchema } from "@modelcontextprotocol/server";
import { CfWorkerJsonSchemaValidator } from "@modelcontextprotocol/server/validators/cf-worker";
const validator = new CfWorkerJsonSchemaValidator();
export function newApp() {
  const caller = getCallSites(10).find(s => s.scriptName.endsWith("/server.ts"));
  const rel = relative(process.cwd(), fileURLToPath(caller.scriptName)).split(sep).join("/");
  const sig = globalThis[Symbol.for("holon.signatures")]?.files?.[rel]?.inspect;
  if (!sig) throw new Error("missing signatures for " + rel);
  return createMcpHandler(() => {
    const server = new McpServer({ name: "example.com/checkout", version: "1.0.0" });
    server.registerTool("inspect", {
      description: sig.description,
      inputSchema: fromJsonSchema(sig.inputSchema, validator),
      outputSchema: fromJsonSchema(sig.outputSchema, validator),
    }, () => ({ content: [] }));
    return server;
  });
}
`)
	ok(t, os.MkdirAll(filepath.Join(checkoutDir, "node_modules", "@modelcontextprotocol"), 0o755))
	ok(t, os.Symlink(filepath.Join(tsNodeModules, "@modelcontextprotocol", "server"), filepath.Join(checkoutDir, "node_modules", "@modelcontextprotocol", "server")))
	ok(t, os.Symlink(filepath.Join(tsNodeModules, "@modelcontextprotocol", "core"), filepath.Join(checkoutDir, "node_modules", "@modelcontextprotocol", "core")))
	ok(t, os.Symlink(filepath.Join(tsNodeModules, "typescript-7"), filepath.Join(checkoutDir, "node_modules", "typescript")))
	ok(t, os.Symlink(filepath.Join(tsNodeModules, "@typescript"), filepath.Join(checkoutDir, "node_modules", "@typescript")))
	put(t, checkoutDir, "server.ts", `import type { Outputs } from "#holon-sh";
import { newApp } from "holon-sh/app";
export type OrderOut = Outputs["orders"]["get"];
export default newApp();
`)

	ordersConsumer := Consumer{Name: "orders", Dir: ordersDir, Server: Path{Dir: ordersDir}}
	checkoutConsumer := Consumer{
		Name: "checkout", Dir: checkoutDir, Server: Path{Dir: checkoutDir},
		Targets: []string{TargetTS}, Sources: []Source{{Alias: "orders", Server: Path{Dir: ordersDir}}},
	}

	// Pass 1 (clean checkout): checkout extracts cleanly with orders' `total` field in one pass.
	envWithSecret := append(os.Environ(), "SECRET_API_KEY=must-not-leak")
	ok(t, Generate(t.Context(), []Consumer{checkoutConsumer, ordersConsumer}, Options{Env: envWithSecret}))
	beforeCheckout := read(t, checkoutDir, "generated/holon-sh/tools/checkout/index.d.mts")
	if !strings.Contains(beforeCheckout, "inspect:") || !strings.Contains(beforeCheckout, "total: number") {
		t.Fatalf("clean checkout missing inspect tool: %s", beforeCheckout)
	}
	beforeOrders := read(t, checkoutDir, "generated/holon-sh/tools/orders/index.d.mts")
	if !strings.Contains(beforeOrders, "total") {
		t.Fatalf("orders client missing total: %s", beforeOrders)
	}

	// Pass 2 (failed regeneration): stale holon-contract.json must fail without overwriting live generated/holon-sh.
	writeOrders("totalCents")
	committedContract(t, checkoutDir, &Metadata{Identity: Identity{"example.com/checkout", "1.0.0"}, Schema: &Contract{Tools: []Tool{statusTool}}})
	if err := Generate(t.Context(), []Consumer{checkoutConsumer, ordersConsumer}, Options{Env: envWithSecret}); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("Generate with stale contract = %v, want stale error", err)
	}
	if afterCheckout := read(t, checkoutDir, "generated/holon-sh/tools/checkout/index.d.mts"); afterCheckout != beforeCheckout {
		t.Fatalf("failed Generate corrupted live checkout client:\ngot:\n%s\nwant:\n%s", afterCheckout, beforeCheckout)
	}
	if afterOrders := read(t, checkoutDir, "generated/holon-sh/tools/orders/index.d.mts"); afterOrders != beforeOrders {
		t.Fatalf("failed Generate corrupted live orders client:\ngot:\n%s\nwant:\n%s", afterOrders, beforeOrders)
	}
	ok(t, os.Remove(filepath.Join(checkoutDir, ContractFile)))

	// Pass 3 (incremental update): checkout must see `totalCents` in ONE pass.
	prepared := must(prepare(t.Context(), []Consumer{checkoutConsumer, ordersConsumer}, Options{Env: envWithSecret}, true))(t)
	checkoutMeta := prepared.Metadata()["checkout"]
	if checkoutMeta == nil || checkoutMeta.Schema == nil || len(checkoutMeta.Schema.Tools) != 1 || !strings.Contains(string(checkoutMeta.Schema.Tools[0].Output), "totalCents") {
		t.Fatalf("checkout contract drifted after orders change: %+v", checkoutMeta)
	}

	// Symlink safety: stageTempTSClients refuses symlinks escaping or inside the staging path.
	symApp := t.TempDir()
	outsideTarget := t.TempDir()
	ok(t, os.MkdirAll(filepath.Join(symApp, "generated"), 0o755))
	ok(t, os.Symlink(outsideTarget, filepath.Join(symApp, "generated", "holon-sh")))
	if _, err := stageTempTSClients(symApp, map[string]string{"generated/holon-sh/index.mjs": "export {};\n"}, false); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("stageTempTSClients allowed symlink staging: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outsideTarget, "index.mjs")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stageTempTSClients wrote through symlink outside app root: %v", err)
	}
}

func TestStandaloneCheck(t *testing.T) {
	t.Parallel()

	t.Run("standalone TypeScript app checks without generated clients", func(t *testing.T) {
		t.Parallel()
		app := typeScriptApp(t)
		put(t, app, "package.json", `{"type":"module","dependencies":{"@modelcontextprotocol/server":"^2.6.0","holon-sh":"^0.0.1"}}`)
		put(t, app, "server.ts", `// No "#holon-sh" import needed here; nor from "#holon-sh".
/* Nor block comment import "#holon-sh" or "./generated/holon-sh/index.mjs" */
import { createMcpHandler, McpServer } from "@modelcontextprotocol/server";
export const note = 'No "#holon-sh" import needed';
export function greet(name: string): string { return "Hello, " + name; }
export default createMcpHandler(() => new McpServer({ name: "example.com/standalone", version: "1.0.0" }));
`)
		accepts(t, app)

		put(t, app, "server.ts", `import { createMcpHandler, McpServer } from "@modelcontextprotocol/server";
export const bad: number = "not a number";
export default createMcpHandler(() => new McpServer({ name: "example.com/standalone", version: "1.0.0" }));
`)
		if _, err := check(t, app); err == nil {
			t.Fatal("standalone Check accepted TypeScript type error")
		}

		put(t, app, "server.ts", `import { apps } from "#holon-sh";
export const used = apps;
`)
		if _, err := check(t, app); err == nil || !strings.Contains(err.Error(), "has no generated clients") {
			t.Fatalf("Check with #holon-sh import = %v, want missing generated clients error", err)
		}

		put(t, app, "server.ts", `export const ok: number = 1;`)
		put(t, app, "server.json", `{"name":"example.com/standalone","version":"1.0.0","description":"Standalone","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"orders":{}}}}}}`)
		if _, err := check(t, app); err == nil || !strings.Contains(err.Error(), "has no generated clients") {
			t.Fatalf("Check with server.json requires = %v, want missing generated clients error", err)
		}
	})

	t.Run("standalone Python app checks without generated clients", func(t *testing.T) {
		t.Parallel()
		app := pythonApp(t)
		put(t, app, "server.py", "# from holon.apps import apps\n\"\"\"\nfrom holon.apps import apps\n\"\"\"\ndef greet(name: str) -> str:\n    return f'Hello, {name}'\n")
		accepts(t, app)

		put(t, app, "server.py", "bad: int = 'wrong'\n")
		if _, err := check(t, app); err == nil {
			t.Fatal("standalone Python Check accepted mypy error")
		}

		put(t, app, "server.py", "from holon.apps import apps\n_ = apps\n")
		if _, err := check(t, app); err == nil || !strings.Contains(err.Error(), "has no generated clients") {
			t.Fatalf("Python Check with holon.apps import = %v, want missing generated clients error", err)
		}
	})
}
