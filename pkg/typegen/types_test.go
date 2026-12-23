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

func goCatalog(name string) string {
	return "if os.Getenv(\"HOLON_EXTRACT\") == \"1\" {\n\t\tfmt.Print(`" + `{"serverInfo":{"name":"` + name + `","version":"1.0.0","description":"Greets"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"greet","inputSchema":{"type":"object"}}]}]}}}` + "`)\n\t}"
}

func putGoServer(t *testing.T, dir, name string) {
	t.Helper()
	put(t, dir, "go.mod", "module example.com/server\n\ngo 1.27\n")
	put(t, dir, "server.go", "package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n)\n\nfunc main() {\n\t"+goCatalog(name)+"\n}\n")
}

func TestGoServerContracts(t *testing.T) {
	t.Parallel()
	greets := func(t *testing.T, dir, name string, env ...string) {
		t.Helper()
		doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: dir}}, Options{Env: append(os.Environ(), env...)})
		if err != nil || doc.Identity.Name != name || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "greet" {
			t.Fatalf("contract = %+v, %v; want %s with greet", doc, err, name)
		}
	}
	t.Run("server", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		putGoServer(t, dir, "example.com/go")
		greets(t, dir, "example.com/go")
		put(t, dir, "server.json", `{"name":"example.com/other","version":"1.0.0","description":"Other"}`)
		if findings, err := Findings(t.Context(), Path{Dir: dir}, Options{}); err != nil || len(findings) == 0 || !strings.Contains(findings[0].Message, "example.com/other") {
			t.Fatalf("findings = %+v, %v; want the name server.json gets wrong", findings, err)
		}
		put(t, dir, "server.json", `{"name":"example.com/go","version":"1.0.0","description":"Go"}`)
		committedContract(t, dir, &Metadata{Identity: Identity{"example.com/go", "1.0.0"}, Schema: &Contract{Tools: []Tool{statusTool}}})
		if _, err := Prepare(t.Context(), []Consumer{{Name: "go", Dir: dir, Server: Path{Dir: dir}}}, Options{}); err == nil || !strings.Contains(err.Error(), "stale") {
			t.Fatalf("stale committed contract = %v", err)
		}
	})
	t.Run("server without extraction never runs", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		put(t, dir, "go.mod", "module example.com/legacy\n\ngo 1.27\n")
		put(t, dir, "server.json", `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`)
		put(t, dir, "server.go", "package main\n\nconst protocol = \"mcp\"\n\nfunc main() { panic(\"ran\") }\n")
		if findings, err := Findings(t.Context(), Path{Dir: dir}, Options{}); err != nil || len(findings) != 0 {
			t.Fatalf("findings = %+v, %v", findings, err)
		}
		if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: dir}}, Options{}); err == nil || !strings.Contains(err.Error(), ContractFile) {
			t.Fatalf("no committed contract = %v, want an error naming the file", err)
		}
		committedContract(t, dir, ordersMetadata())
		if doc, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: dir}}, Options{}); err != nil || doc.Schema.Tools[0].Name != "lookup" {
			t.Fatalf("committed contract = %+v, %v", doc, err)
		}
	})
	t.Run("SDK that extracts", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sdk := func(name string) string {
			return "package holon\n\nimport (\n\t\"fmt\"\n\t\"os\"\n)\n\nfunc Serve() {\n\t" + goCatalog(name) + "\n}\n"
		}
		const sdkMod, version = "module " + GoRuntimeModule + "\n\ngo 1.27\n", "v0.1.0"
		app := func(name, mod string) string {
			dir := filepath.Join(root, name)
			put(t, dir, "go.mod", "module example.com/app\n\ngo 1.27\n\nrequire "+GoRuntimeModule+" "+version+"\n"+mod)
			put(t, dir, "server.go", "package main\n\nimport holon \""+GoRuntimeModule+"\"\n\nfunc main() { holon.Serve() }\n")
			return dir
		}
		put(t, root, "replaced/go.mod", sdkMod)
		put(t, root, "replaced/sdk.go", sdk("example.com/replaced"))
		put(t, root, "work/go.mod", sdkMod)
		put(t, root, "work/sdk.go", sdk("example.com/work"))
		put(t, root, "go.work", "go 1.27\n\nuse ./app\n\nreplace "+GoRuntimeModule+" => ./work\n")
		greets(t, app("app", "\nreplace "+GoRuntimeModule+" => ../replaced\n"), "example.com/replaced", "GOWORK=off")

		offline := []string{"GOWORK=off", "GOPROXY=off", "GOSUMDB=off", "GOMODCACHE=" + filepath.Join(root, "empty")}
		if _, err := Findings(t.Context(), Path{Dir: app("missing", "")}, Options{Env: append(os.Environ(), offline...)}); err == nil || !strings.Contains(err.Error(), GoRuntimeModule) {
			t.Fatalf("findings without the SDK = %v, want an error naming it", err)
		}
		vendored := app("vendored", "")
		put(t, vendored, "vendor/modules.txt", "# "+GoRuntimeModule+" "+version+"\n## explicit; go 1.27\n"+GoRuntimeModule+"\n")
		put(t, vendored, "vendor/"+GoRuntimeModule+"/sdk.go", sdk("example.com/vendored"))
		greets(t, vendored, "example.com/vendored", offline...)

		var archive bytes.Buffer
		zw := zip.NewWriter(&archive)
		for name, content := range map[string]string{"go.mod": sdkMod, "sdk.go": sdk("example.com/downloaded")} {
			_, err := must(zw.Create(GoRuntimeModule + "@" + version + "/" + name))(t).Write([]byte(content))
			ok(t, err)
		}
		ok(t, zw.Close())
		versions := "proxy/" + GoRuntimeModule + "/@v/" + version
		put(t, root, versions+".info", `{"Version":"`+version+`"}`)
		put(t, root, versions+".mod", sdkMod)
		put(t, root, versions+".zip", archive.String())
		greets(t, app("downloaded", ""), "example.com/downloaded", "GOWORK=off", "GOSUMDB=off", "GOFLAGS=-modcacherw",
			"GOPROXY=file://"+filepath.ToSlash(filepath.Join(root, "proxy")), "GOMODCACHE="+filepath.Join(root, "cache"))
	})
	t.Run("clean environment and unbuilt assets", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		putGoServer(t, dir, "example.com/embeds")
		put(t, dir, "hidden/.gitkeep", "")
		put(t, dir, "assets.go", `package main

import (
	"embed"
	"os"
)

//go:embed dist/mcp/index.html
var page []byte

//go:embed all:dist hidden
var files embed.FS

func init() {
	if os.Getenv("SECRET") != "" || os.Getenv("PATH") != "" || os.Getenv("HOME") == "`+os.Getenv("HOME")+`" {
		panic("ran with the caller's environment")
	}
}
`)
		greets(t, dir, "example.com/embeds", "SECRET=1")
		if IsFile(filepath.Join(dir, "dist/mcp/index.html")) {
			t.Fatal("extraction wrote into the app")
		}
	})
	t.Run("server that imports its generated clients", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		inventory, orders := filepath.Join(root, "inventory"), filepath.Join(root, "shop/orders")
		putGoServer(t, inventory, "example.com/inventory")
		for _, name := range []string{"go.mod", "go.sum"} {
			put(t, root, "shop/"+name, strings.Replace(read(t, "../..", name), "module github.com/holon-sh/cli\n", "module example.com/shop\n", 1))
		}
		put(t, orders, "server/server.go", "package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n\n\t\"example.com/shop/orders/holon/inventory\"\n)\n\nfunc main() {\n\t_ = inventory.Tools\n\t"+goCatalog("example.com/orders")+"\n}\n")
		ok(t, Generate(t.Context(), []Consumer{
			{Name: "orders", Dir: orders, Server: Path{Dir: filepath.Join(orders, "server")}, Targets: []string{TargetGo}, Sources: []Source{{Alias: "inventory", Server: Path{Dir: inventory}}}},
			{Name: "inventory", Dir: inventory, Server: Path{Dir: inventory}},
		}, Options{}))
		if !IsFile(filepath.Join(orders, "holon/inventory/client.go")) {
			t.Fatal("no inventory client in orders")
		}
	})
}

func TestTypeScriptSignaturesFollowDependencies(t *testing.T) {
	t.Parallel()
	app, orders := typeScriptApp(t), t.TempDir()
	secret := filepath.Join(t.TempDir(), "secret.txt")
	ok(t, os.WriteFile(secret, []byte("secret"), 0o600))
	ok(t, os.Remove(filepath.Join(app, "node_modules", "holon-sh")))
	put(t, app, "package.json", `{"type":"module","imports":{"#holon-sh":"./generated/holon-sh/index.mjs"},"dependencies":{"holon-sh":"^0.0.1","@modelcontextprotocol/server":"^2.6.0"}}`)
	put(t, app, "server.json", `{"name":"example.com/checkout","version":"1.0.0","description":"Checkout"}`)
	put(t, app, "server.ts", `import type { Outputs } from "#holon-sh";
import { newApp } from "holon-sh/app";
export type Order = Outputs["orders"]["get"];
export default newApp();
`)
	put(t, app, "node_modules/holon-sh/package.json", `{"name":"holon-sh","type":"module","exports":{"./app":"./app.mjs","./signatures":"./signatures.mjs"}}`)
	put(t, app, "node_modules/holon-sh/signatures.mjs", fmt.Sprintf(`import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { join } from "node:path";
export function deriveAll(dir) {
  let read = true;
  try { readFileSync(%q); } catch { read = false; }
  if (read) throw new Error("read a file outside the app");
  const { API } = createRequire(join(dir, "package.json"))("typescript/sync");
  const api = new API({ cwd: dir }), config = join(dir, "tsconfig.json");
  try {
    const { program } = api.createSnapshot({ openProjects: [config] }).getConfiguredProject(config);
    const { text } = program.getSourceFile(join(dir, "generated/holon-sh/tools/orders/index.d.mts"));
    const [field] = text.match(/total|cents/);
    return { version: 1, files: { "server.ts": { ["inspect_" + field]: { description: "Inspect." } } } };
  } finally {
    api.close();
  }
}
`, secret))
	put(t, app, "node_modules/holon-sh/app.mjs", `import { createMcpHandler, McpServer } from "@modelcontextprotocol/server";
export const newApp = () => createMcpHandler(() => {
  const server = new McpServer({ name: "example.com/checkout", version: "1.0.0" });
  for (const [name, signature] of Object.entries(globalThis[Symbol.for("holon.signatures")].files["server.ts"])) server.registerTool(name, signature, () => ({ content: [] }));
  return server;
});
`)
	generate := func(field string) error {
		committedContract(t, orders, &Metadata{Identity: Identity{"example.com/orders", "1.0.0"}, Schema: &Contract{Tools: []Tool{{
			Name: "get", Input: json.RawMessage(`{"type":"object"}`), Output: json.RawMessage(`{"type":"object","properties":{"` + field + `":{"type":"number"}}}`),
		}}}})
		return Generate(t.Context(), []Consumer{{
			Name: "checkout", Dir: app, Server: Path{Dir: app}, Targets: []string{TargetTS}, Sources: []Source{{Alias: "orders", Server: Path{Dir: orders}}},
		}}, Options{})
	}
	generated := func() string {
		return read(t, app, "generated/holon-sh/tools/checkout/index.d.mts") + read(t, app, "generated/holon-sh/tools/orders/index.d.mts")
	}

	ok(t, generate("total"))
	before := generated()
	if !strings.Contains(before, "inspect_total") {
		t.Fatalf("first generation = %s", before)
	}

	committedContract(t, app, &Metadata{Identity: Identity{"example.com/checkout", "1.0.0"}, Schema: &Contract{Tools: []Tool{statusTool}}})
	if err := generate("cents"); err == nil || generated() != before {
		t.Fatalf("generation with a stale contract = %v, clients = %s", err, generated())
	}
	ok(t, os.Remove(filepath.Join(app, ContractFile)))

	ok(t, generate("cents"))
	if after := generated(); !strings.Contains(after, "inspect_cents") {
		t.Fatalf("generation after the dependency changed = %s", after)
	}

	outside, clients := t.TempDir(), filepath.Join(app, "generated", "holon-sh")
	ok(t, os.RemoveAll(clients))
	ok(t, os.Symlink(outside, clients))
	if err, written := generate("total"), must(os.ReadDir(outside))(t); err == nil || len(written) > 0 {
		t.Fatalf("generation through a link = %v, wrote %v", err, written)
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
