package typegen

import (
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
		if name := entry.Name(); name != "typescript-5" {
			ok(t, os.Symlink(filepath.Join(modules, name), filepath.Join(installed, name)))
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
	caller := json.RawMessage(`{"type":"object","properties":{"caller":{"type":"string"},"payment":{"$ref":"#/$defs/Payment"}},"required":["caller"],"additionalProperties":false,"$defs":{
		"Payment":{"id":"Payment","oneOf":[{"$ref":"#/$defs/Declined"},{"type":"object","properties":{"paid":{"type":"boolean"}},"additionalProperties":false}]},
		"Declined":{"id":"Declined","type":"object","properties":{"reason":{"type":"string"}},"required":["reason"],"additionalProperties":false}}}`)
	server.AddTool(&mcp.Tool{Name: "get_order", InputSchema: id, OutputSchema: caller, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		caller := r.ClientInfo().Name + "@" + r.ClientInfo().Version
		if subject := r.Extra.Header.Get("X-Holon-Subject"); subject != "" {
			caller += " as " + subject + " via " + r.Extra.Header.Get("X-Holon-Actor")
		}
		if r.Extra.Header.Get("X-Holon-Context") != "" {
			caller += " for its caller"
		}
		return &mcp.CallToolResult{StructuredContent: map[string]string{"caller": caller, "added": "later"}}, nil
	})
	for name, returned := range map[string]struct {
		output string
		schema any
		result mcp.CallToolResult
	}{
		"count":  {"text", nil, mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "2 orders"}}}},
		"export": {"file", nil, mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "orders.csv (text/csv, 2 bytes)"}}}},
		"sync":   {"void", nil, mcp.CallToolResult{Content: []mcp.Content{}}},
		"ids":    {"value", json.RawMessage(`{"type":"object","properties":{"result":{"type":"array","items":{"type":"string"}}},"required":["result"]}`), mcp.CallToolResult{StructuredContent: map[string][]string{"result": {"1"}}}},
	} {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`), OutputSchema: returned.schema, Meta: mcp.Meta{"sh.holon/fn": map[string]string{"output": returned.output}}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &returned.result, nil
		})
	}
	server.AddResource(&mcp.Resource{URI: "orders://summary", Name: "summary", Meta: mcp.Meta{"sh.holon/outputSchema": caller}}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "orders://summary", MIMEType: "application/json", Text: `{"caller":"anyone","payment":{"added":"later"}}`}}}, nil
	})
	ok(t, mcp.AddReceivingCustomMethod(server, "events/list", func(context.Context, *mcp.ServerSession, *listEventsParams) (*listEventsResult, error) {
		return &listEventsResult{Events: []Event{{Name: "order.paid", Input: id, Payload: caller}}}, nil
	}))
	todo := mcp.NewServer(&mcp.Implementation{Name: "example.com/todo", Version: "1.0.0"}, nil)
	for _, name := range []string{"tasks", "tools", "events", "get-order", "get_order"} {
		todo.AddTool(&mcp.Tool{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`), OutputSchema: json.RawMessage(`{"type":"object","properties":{"tool":{"type":"string"}},"required":["tool"]}`)}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{StructuredContent: map[string]string{"tool": name}}, nil
		})
	}
	serve := func(server *mcp.Server) http.Handler {
		return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true})
	}
	mux := http.NewServeMux()
	mux.Handle("/{$}", serve(server))
	mux.Handle("/mcp/shop", serve(server))
	mux.Handle("/todo", serve(todo))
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
	cmd.Dir, cmd.Env = app, append(os.Environ(), "ORDERS_MCP_URL="+orders, "TODO_MCP_URL="+orders+"/todo", "TODO2_MCP_URL="+orders+"/todo", "TODO_2_MCP_URL="+orders+"/todo", "PYTHONDONTWRITEBYTECODE=1")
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
server.registerTool("get_order", { inputSchema: z.object({ id: z.string() }), outputSchema: z.object({ caller: z.string() }) }, async input => ({ content: [], structuredContent: await apps.orders.get_order(input) }));
export default server;
`)
	put(t, app, "main.ts", `import type { Tools } from "holon-sh/runtime";
import { apps, createApps, type Apps, type Contracts, type Inputs, type InputTypes, type Outputs, type OutputTypes, type Resources } from "#holon-sh";
const input: Inputs["orders"]["get_order"] = { id: "1" };
const { caller }: Outputs["orders"]["get_order"] = await apps.orders.get_order(input);
const read: Resources["orders"]["orders://summary"] = await apps.orders.resources["orders://summary"].read();
const bound = createApps({ orders: { endpoint: process.env.ORDERS_MCP_URL! } });
const paid = async () => { for await (const { data } of await apps.orders.events.subscribe("order.paid", { id: "1" })) return data.caller; };
const called: { app: string; name: string } = apps.shop.get_order.prepare(input);
export type Types = [InputTypes["orders"], OutputTypes["orders"], Inputs["shop"]["get_order"], Inputs["pet-shop"]["getPet"]];
const clients: Apps["orders"][] = [bound.orders, apps.asApp().orders, apps.actAs("user", { actor: "scheduler" }).orders];
const ask = async (orders: Tools<Contracts["orders"]>) => (await orders.get_order(input)).caller;
const callers = await Promise.all(clients.map(ask));
if (read.payment && "reason" in read.payment) console.log(read.payment.reason.trim());
console.log(caller, JSON.stringify(read), ...callers, called.app, typeof paid);
const count: string = await apps.orders.count();
const ids: Outputs["orders"]["ids"] = await apps.orders.ids();
const { content, downloads } = await apps.orders.export();
console.log(count, ids.map(id => id.length), await apps.orders.sync(), content.length, downloads);
const named = await Promise.all((["tasks", "tools", "events"] as const).map(name => apps.todo2.tools.call({ name, arguments: {} })));
console.log((await apps["todo-2"]["get-order"]()).tool, (await apps.todo2.get_order()).tool, ...named.map(result => result.resultType === "complete" && !result.isError && result.structuredContent.tool));
`)
	put(t, app, "page.ts", `import type { SessionClient } from "holon-ui/runtime";
import { connect, createApps, type Contracts } from "#holon-ui";
Object.assign(globalThis, { location: { origin: process.env.ORDERS_MCP_URL } });
const { app, close } = await connect();
const ask = async (shop: SessionClient<Contracts["shop"]>) => (await shop.get_order({ id: "1" })).caller;
const endpoint = process.env.ORDERS_MCP_URL!;
const bound = createApps({ shop: { endpoint }, orders: { endpoint } });
const count: string = await bound.orders.count();
console.log(await ask(app), await ask(bound.shop), count);
await close();
`)
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{}); err != nil || IsFile(filepath.Join(app, "generated/holon-sh/index.mjs")) {
		t.Fatalf("listing the server before its clients exist: %v", err)
	}
	for range 2 {
		generateShop(t, app, "shop", "", orders, Source{Alias: "todo-2", Server: Endpoint(orders + "/todo")}, Source{Alias: "todo2", Server: Endpoint(orders + "/todo")})
	}
	accepts(t, app)
	runs(t, app, orders, "example.com/shop 1.2.0 Shop", "node", "--input-type=module", "-e", `import server from "./generated/holon-ui/server.mjs"; console.log(server.name, server.version, server.description);`)
	if index := read(t, app, "generated/holon-sh/index.mjs"); !strings.Contains(index, `annotations: {"get_order":{"idempotentHint":false,"readOnlyHint":true}}`) {
		t.Fatalf("the client does not carry the tool's annotations:\n%s", index)
	}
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
	put(t, app, "hooks/pre-deploy.ts", `import { apps } from "#holon-sh"; import { tag } from "../lib/index.js"; export async function run() { await apps.orders.get_order({ id: tag(1) }); }`)
	accepts(t, app)
	rejectsEachLine(t, app, "hooks/pre-deploy.ts", "import { apps } from \"#holon-sh\";\n", `export const bad = () => apps.orders.get_order({ order: "1" });`)
	ok(t, os.RemoveAll(filepath.Join(app, "hooks")))
	ok(t, os.RemoveAll(filepath.Join(app, "lib")))
	put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":false,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","types":["node"],"allowImportingTsExtensions":true}}`)
	runs(t, app, orders, `example.com/shop@1.2.0 {"caller":"anyone","payment":{"added":"later"}}`+strings.Repeat(" example.com/shop@1.2.0", 3)+" as user via scheduler shop function\n2 orders [ 1 ] undefined 1 undefined\nget-order get_order tasks tools events", "node", "main.ts")
	runs(t, app, orders, "example.com/shop@1.2.0 example.com/shop@1.2.0 2 orders", "node", "page.ts")
	rejectsEachLine(t, app, "wrong.ts", "import { apps, createApps, type Inputs, type Resources } from \"#holon-sh\";\nimport { connect, createApps as bind } from \"#holon-ui\";\nconst { app } = await connect();\n",
		`apps.orders.get_order({ order: "1" });`, `(await apps.orders.get_order({ id: "1" })).total;`,
		`(await apps.orders.count()).content;`, `(await apps.orders.ids()).result;`,
		`apps.orders.resources["orders://other"];`, `(await apps.orders.resources["orders://summary"].read()).total;`,
		`apps.orders.events.subscribe("order.paid", { order: "1" });`, `(await apps["pet-shop"].getPet({ id: "1" })).nmae;`,
		`apps["pet-shop"].resources["orders://summary"];`, `apps.shop.get_order({ id: "1" });`,
		`apps.shop.get_order.prepare({ order: "1" });`, `createApps({ shop: { endpoint: "" } });`,
		`apps.asApp().asApp();`, `createApps({ orders: { endpoint: "" } }).asApp();`, `apps["todo-2"].tasks();`,
		`export const input: Inputs["orders"]["get_order"] = { order: "1" };`, `export const read: Resources["orders"]["orders://summary"] = { total: 1 };`,
		`app.get_order({ order: "1" });`, `bind({ billing: { endpoint: "" } });`,
	)
	t.Run("hooks outside the project", func(t *testing.T) {
		app := t.TempDir()
		ok(t, os.MkdirAll(filepath.Join(app, "node_modules"), 0o755))
		ok(t, os.Symlink(must(filepath.Abs("../../tooling/typescript/node_modules/typescript"))(t), filepath.Join(app, "node_modules", "typescript")))
		put(t, app, "package.json", `{"type":"module","imports":{"#util":"./dist/util.js"}}`)
		put(t, app, "src/util.ts", `export const local = (n: number): string => String(n);`)
		put(t, app, "src/deep/out.ts", `import { shared } from "../../hooks/shared.js"; export const out: number = shared;`)
		put(t, app, "lib/index.ts", `export function tag(v) { return String(v); }`)
		put(t, app, "lib/tsconfig.json", `{"compilerOptions":{"composite":true,"outDir":"dist","strict":false,"module":"NodeNext"}}`)
		put(t, app, "bad/tsconfig.json", `{"compilerOptions":{"composite":true,"module":"NodeNext"}}`)
		put(t, app, "bad/index.ts", `export const count: number = "1";`)
		put(t, app, "globals/tsconfig.json", `{"compilerOptions":{"noLib":true,"types":[]},"files":["index.ts"]}`)
		put(t, app, "globals/index.ts", `export const count = 1;`)
		put(t, app, "hooks/shared.ts", `export const shared = 1;`)
		put(t, app, "hooks/pre-deploy.ts", `import { local } from "#util"; import { tag } from "../lib/index.js"; import { shared } from "./shared.js"; export const label: string = local(shared) + tag(1);`)
		put(t, app, "hooks/wrong.ts", "import { tag } from \"../lib/index.js\";\nexport const é: string = \"é\", label: number = tag(1);")
		for _, tc := range []struct{ project, hook, want string }{
			{`"files":[],"references":[{"path":"./lib"}]`, "hooks/wrong.ts", "hooks/wrong.ts(2,31): error TS2322: "},
			{`"include":["src/*.ts"],"references":[{"path":"./lib"},{"path":"./bad"}]`, "hooks/pre-deploy.ts", "bad/index.ts(1,14): error TS2322: "},
			{`"include":["src/*.ts","hooks/shared.ts"],"references":[{"path":"./lib"}]`, "hooks/pre-deploy.ts", "error TS6059: "},
			{`"files":["src/deep/out.ts"],"references":[{"path":"./lib"}]`, "hooks/pre-deploy.ts", "src/deep/out.ts(1,24): error TS6059: "},
			{`"files":[],"references":[{"path":"./lib"},{"path":"./globals"}]`, "hooks/shared.ts", "error TS2318: "},
			{`"include":["src/*.ts"],"references":[{"path":"./lib"}],`, "hooks/pre-deploy.ts", ""},
			{`"include":["src/*.ts"],"references":[{"path":"./lib"}]]`, "hooks/pre-deploy.ts", "tsconfig.json(1,"},
		} {
			put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"module":"NodeNext","rootDir":"src","outDir":"dist"},`+tc.project+`}`)
			cmd := exec.CommandContext(t.Context(), "node", CheckArgs(CheckSpec{Language: "typescript", Extra: []string{tc.hook}, HasConfig: true})...)
			cmd.Dir = app
			if out, err := cmd.CombinedOutput(); !strings.HasPrefix(string(out), tc.want) || (err == nil) != (tc.want == "") {
				t.Errorf("%s under %s = %v\n%s", tc.hook, tc.project, err, out)
			}
		}
	})
}

func TestPythonClients(t *testing.T) {
	t.Parallel()
	app, orders := pythonApp(t), ordersServer(t)
	put(t, app, "server.py", `from mcp.server import MCPServer
from holon.apps import Apps, Inputs, InputTypes, Outputs, OutputTypes, apps, create_apps
from holon.client import prepare
CALL = prepare(apps.shop.get_order, id="1")
server = MCPServer("example.com/shop", version="1.2.0", description="Shop")
@server.tool()
async def get_order(id: str) -> str:
    return (await apps.orders.get_order(id=id))["caller"]
`)
	put(t, app, "main.py", `import asyncio, os
from holon.app import App
from holon.apps import Apps, Inputs, InputTypes, Outputs, OutputTypes, apps, create_apps
from holon.client import prepare
from holon.testing import connect
from mcp.types import CallToolResult
TYPES = (InputTypes.orders, OutputTypes.orders, Inputs.pet_shop.getPet, apps.class_.lookup)
PET: Outputs.pet_shop.getPet = {"name": "Rex"}
shop = App("example.com/shop", version="1.2.0", description="Shop")
async def ask(orders: Apps.orders) -> Outputs.orders.get_order:
    return await orders.get_order(id="1")
@shop.fn.read
async def callers() -> list[str]:
    """Names each caller."""
    clients = [apps.using(timeout=30).orders, apps.as_app().orders, apps.act_as("user", actor="scheduler").orders]
    return [(await ask(client))["caller"] for client in clients]
async def main() -> None:
    order: Inputs.orders.get_order = {"id": "1"}
    print(await apps.orders.get_order(**order), prepare(apps.shop.get_order, id="1"))
    async with connect(shop, principal={"subject": "ada"}) as ada:
        print(*await ada.call(callers), sep="\n")
    for name in ("tasks", "tools", "events", "get-order", "get_order"):
        for result in (await apps.todo_2.tools.call(name), await apps.todo2.tools.call(name)):
            assert isinstance(result, CallToolResult)
            print(result.structured_content)
    bound = create_apps({"orders": {"endpoint": os.environ.pop("ORDERS_MCP_URL")}})
    print((await ask(bound.orders))["caller"])
asyncio.run(main())
`)
	class := ordersMetadata()
	class.Schema.Tools = []Tool{lookupTool, statusTool}
	class.Schema.Tools[0].Annotations, class.Schema.Tools[1].Annotations = json.RawMessage(`{"list":[true,null,42.5]}`), json.RawMessage(" null ")
	for range 2 {
		generateShop(t, app, "till", "shop", orders, Source{Alias: "class", Server: must(NewDocument(class))(t)}, Source{Alias: "todo-2", Server: Endpoint(orders + "/todo")}, Source{Alias: "todo2", Server: Endpoint(orders + "/todo")})
	}
	if _, err := os.Stat(filepath.Join(app, "holon", "apps", "orders_events")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected Python events package: %v", err)
	}
	put(t, app, "mypy.py", "raise RuntimeError('local mypy executed')\n")
	accepts(t, app)
	ok(t, os.Remove(filepath.Join(app, "mypy.py")))
	want := "{'added': 'later', 'caller': 'example.com/shop@1.2.0'} {'app': 'shop', 'name': 'get_order', 'arguments': {'id': '1'}}\n" +
		"example.com/shop@1.2.0 for its caller\nexample.com/shop@1.2.0\nexample.com/shop@1.2.0 as user via scheduler\n"
	for _, name := range []string{"tasks", "tools", "events", "get-order", "get_order"} {
		want += strings.Repeat("{'tool': '"+name+"'}\n", 2)
	}
	runs(t, app, orders, want+"example.com/shop@1.2.0", filepath.Join(app, ".venv", "bin", "python"), "main.py")
	rejectsEachLine(t, app, "wrong.py", "from holon.apps import Apps, Inputs, apps, create_apps\nfrom holon.client import prepare\nasync def wrong() -> None:\n",
		`    await apps.orders.get_order(order="1")`, `    (await apps.orders.get_order(id="1"))["total"]`,
		`    (await apps.pet_shop.getPet(id="1"))["nmae"]`, `    pets: Apps.pet_shop = apps.orders`,
		`    apps.shop.tools`, `    prepare(apps.shop.get_order, order="1")`,
		`    await apps.todo_2.tasks()`, `    apps.as_app().as_app()`, `    create_apps({}).as_app()`,
		`    order: Inputs.orders.get_order = {"order": "1"}`,
	)
	ok(t, must(Prepare(t.Context(), []Consumer{{Name: "till", Alias: "shop", Dir: app, Targets: []string{TargetPy}, ServerUnread: true}}, Options{}))(t).WriteClients("till", app))
	must(ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{}))(t)
}

func TestPythonClientAnnotations(t *testing.T) {
	t.Parallel()
	app := pythonApp(t)
	var calledDelete bool
	schema := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`)
	item := json.RawMessage(`{"type":"object","properties":{"id":{"$ref":"#/properties/id/$defs/ID","$defs":{"ID":{"type":"string"}}}},"required":["id"]}`)
	deleted := json.RawMessage(`{"type":"object","properties":{"id":{"$ref":"#/$defs/ID","type":"integer"}},"required":["id"],"$defs":{"ID":{"type":["integer","string"]}}}`)
	server := mcp.NewServer(&mcp.Implementation{Name: "example.com/items", Version: "1.0.0"}, nil)
	server.AddTool(&mcp.Tool{Name: "get_item", InputSchema: schema, OutputSchema: item, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{StructuredContent: map[string]string{"id": "1"}}, nil
	})
	server.AddTool(&mcp.Tool{Name: "delete_item", InputSchema: schema, OutputSchema: deleted, Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), Title: "Delete \"item\" & <log>\n🔥"}}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		calledDelete = true
		return &mcp.CallToolResult{StructuredContent: map[string]int{"id": 1}}, nil
	})
	served := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(served.Close)

	put(t, app, "main.py", `import asyncio
from holon.app import App
from holon.apps import apps

app = App("example.com/reader", version="1.0.0", description="Reads items.")

@app.fn.read
async def read_ok(id: str) -> str:
    """Read an item."""
    return (await apps.orders.get_item(id=id))["id"]

@app.fn.read
async def read_bad(id: str) -> int:
    """Try to delete an item."""
    return (await apps.orders.delete_item(id=id))["id"]

async def main() -> None:
    got = await read_ok(id="1")
    try:
        await read_bad(id="1")
    except RuntimeError as exc:
        print(got, "orders.delete_item, which may be destructive" in str(exc))
        return
    raise AssertionError("read_bad succeeded")

asyncio.run(main())
`)
	c := must(AppConsumer("reader", app))(t)
	c.Sources = []Source{{Alias: "orders", Server: Endpoint(served.URL)}}
	ok(t, Generate(t.Context(), []Consumer{*c}, Options{}))
	accepts(t, app)
	runs(t, app, served.URL, "1 True", filepath.Join(app, ".venv", "bin", "python"), "main.py")
	if calledDelete {
		t.Fatal("destructive tool was called from a read function")
	}
}

func TestGoClients(t *testing.T) {
	t.Parallel()
	app, orders := t.TempDir(), ordersServer(t)
	for _, name := range []string{"go.mod", "go.sum"} {
		put(t, app, name, strings.Replace(read(t, "../..", name), "module github.com/holon-sh/cli\n", "module example.com/shop\n", 1))
	}
	put(t, app, "server/server.json", `{"name":"example.com/shop","version":"1.2.0","description":"Shop"}`)
	put(t, app, "server/server.go", `package main
import (
	"context"; "fmt"; "log"; "os"
	holon "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"example.com/shop/holon/orders"; "example.com/shop/holon/petshop"; "example.com/shop/holon/todo"
)
func main() {
	if len(os.Args) == 1 {
		server := mcp.NewServer(&mcp.Implementation{Name: "example.com/shop", Version: "1.2.0"}, nil)
		mcp.AddTool(server, &mcp.Tool{Name: "sell" + os.Getenv("SECRET")}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) { return nil, nil, nil })
		log.Fatal(holon.Serve(context.Background(), server))
	}
	session, err := holon.Connect(context.Background(), "orders")
	if err != nil { log.Fatal(err) }
	order, err := orders.Client{Caller: session}.GetOrder(context.Background(), orders.GetOrderInput{Id: "1"})
	fmt.Println(order.Caller != "", err, len(petshop.Tools))
	if session, err = holon.Connect(context.Background(), "todo"); err != nil { log.Fatal(err) }
	if _, err := (todo.Client{Caller: session}).Events(context.Background(), todo.EventsInput{}); err != nil { log.Fatal(err) }
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "get-order"})
	if err != nil { log.Fatal(err) }
	fmt.Println(result.StructuredContent)
}
`)
	for range 2 {
		generateShop(t, app, "shop", "", orders, Source{Alias: "todo", Server: Endpoint(orders + "/todo")})
	}
	runs(t, app, orders, "true <nil> 1\nmap[tool:get-order]", "go", "run", "./server", "call")
	if client := read(t, app, "holon/orders/client.go"); !strings.Contains(client, "oneOf") {
		t.Fatalf("the client does not list the server's schemas:\n%s", client)
	}
	server := Path{Dir: filepath.Join(app, "server")}
	doc := must(ResolveDocument(t.Context(), Source{Server: server}, Options{Env: []string{"SECRET=1"}}))(t)
	if len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "sell" {
		t.Fatalf("contract = %+v, want the tool sell", doc.Schema)
	}
	committedContract(t, server.Dir, &Metadata{Identity: doc.Identity, Schema: &Contract{Tools: []Tool{statusTool}}})
	if _, err := Prepare(t.Context(), []Consumer{{Name: "shop", Dir: app, Server: server}}, Options{}); err == nil {
		t.Fatal("Prepare accepted a stale committed contract")
	}
	put(t, app, "server/server.go", "package main\nfunc main() { panic(\"no database\") }\n")
	if _, err := ResolveDocument(t.Context(), Source{Server: server}, Options{}); err == nil || !strings.Contains(err.Error(), "no database") {
		t.Fatalf("a server that does not start = %v, want its output", err)
	}
	t.Run("page without server contract", func(t *testing.T) {
		ui := typeScriptApp(t)
		put(t, ui, "package.json", `{"type":"module","dependencies":{"holon-ui":"^0.0.1"}}`)
		put(t, ui, "server.json", `{"name":"example.com/shop","version":"1.2.0","description":"Shop"}`)
		generateShop(t, ui, "shop", "", orders)
		runs(t, ui, orders, "false true", "node", "--input-type=module", "-e", `import * as ui from "#holon-ui"; console.log("connect" in ui, "createApps" in ui);`)
		rejectsEachLine(t, ui, "wrong.ts", "", `import { connect } from "#holon-ui"; export const c = connect;`)
	})
}

func TestTypeScriptSignaturesFollowDependencies(t *testing.T) {
	t.Parallel()
	app, orders := typeScriptApp(t), t.TempDir()
	ok(t, os.Remove(filepath.Join(app, "node_modules", "holon-sh")))
	put(t, app, "package.json", `{"type":"module","imports":{"#holon-sh":"./generated/holon-sh/index.mjs"},"dependencies":{"holon-sh":"^0.0.1","@modelcontextprotocol/server":"^2.6.0"}}`)
	put(t, app, "server.json", `{"name":"example.com/checkout","version":"1.0.0","description":"Checkout"}`)
	put(t, app, "server.ts", `import type { Outputs } from "#holon-sh";
import { newApp } from "holon-sh/app";
export type Order = Outputs["orders"]["get"];
export default newApp();
`)
	put(t, app, "node_modules/holon-sh/package.json", `{"name":"holon-sh","type":"module","exports":{"./app":"./app.mjs","./signatures":"./signatures.mjs"}}`)
	put(t, app, "node_modules/holon-sh/signatures.mjs", `import { createRequire } from "node:module";
import { join } from "node:path";
export function deriveAll(dir) {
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
`)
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

	stale := func(field string) error {
		committedContract(t, app, &Metadata{Identity: Identity{"example.com/checkout", "1.0.0"}, Schema: &Contract{Tools: []Tool{statusTool}}})
		defer os.Remove(filepath.Join(app, ContractFile))
		return generate(field)
	}

	if err := stale("total"); err == nil {
		t.Fatal("generated with a stale contract")
	}
	if _, err := os.Stat(filepath.Join(app, "generated")); !os.IsNotExist(err) {
		t.Fatalf("failed first generation left clients: %v", err)
	}
	ok(t, generate("total"))
	before := generated()
	if !strings.Contains(before, "inspect_total") {
		t.Fatalf("first generation = %s", before)
	}

	if err := stale("cents"); err == nil || generated() != before {
		t.Fatalf("generation with a stale contract = %v, clients = %s", err, generated())
	}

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

func TestPythonServerFollowsDependencies(t *testing.T) {
	t.Parallel()
	app, orders := pythonApp(t), t.TempDir()
	put(t, app, "server.json", `{"name":"example.com/checkout","version":"1.0.0","description":"Checkout"}`)
	put(t, app, "server.py", `from mcp.server import MCPServer
from holon.apps.orders import Outputs
server = MCPServer("checkout")
@server.tool()
def inspect() -> Outputs.get:
    return {}
`)
	for _, field := range []string{"total", "cents"} {
		committedContract(t, orders, &Metadata{Identity: Identity{"example.com/orders", "1.0.0"}, Schema: &Contract{Tools: []Tool{{
			Name: "get", Input: json.RawMessage(`{"type":"object"}`), Output: json.RawMessage(`{"type":"object","properties":{"` + field + `":{"type":"number"}}}`),
		}}}})
		ok(t, Generate(t.Context(), []Consumer{{
			Name: "checkout", Dir: app, Server: Path{Dir: app}, Targets: []string{TargetPy}, Sources: []Source{{Alias: "orders", Server: Path{Dir: orders}}},
		}}, Options{}))
		if own := read(t, app, "holon/apps/checkout/__init__.py"); !strings.Contains(own, field) {
			t.Fatalf("generation with %s in the dependency = %s", field, own)
		}
	}
}

func TestCheckWithoutGeneratedClients(t *testing.T) {
	t.Parallel()
	const (
		plain    = `{"name":"example.com/db","version":"1.0.0","description":"DB"}`
		requires = `{"name":"example.com/db","version":"1.0.0","description":"DB","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"orders":{}}}}}}`
	)
	for language, tc := range map[string]struct {
		app                                     func(*testing.T) string
		config, settings, file, directory       string
		unrelated, imports, undeclared, missing string
	}{
		"python": {
			pythonApp, "pyproject.toml", "[project]\nname = \"db\"\nversion = \"1\"\ndependencies = [\"holon-sh\"]\n[tool.mypy]\nignore_missing_imports = true\n",
			"server.py", "holon/apps",
			"from holon.apps import apps, create_apps\nfrom holon.context import IdentityClaims\nclaims: IdentityClaims = {'name': 'db'}\nclients = [apps.as_app(), create_apps({})]\n",
			"from holon.apps import apps\n", "_ = apps.orders", `has no attribute "orders"`,
		},
		"typescript": {
			typeScriptApp, "package.json", `{"type":"module","dependencies":{"holon-sh":"^0.0.1"},"imports":{"#holon-sh":"./generated/holon-sh/index.mjs"}}`,
			"main.ts", "generated/holon-sh",
			"import type { IdentityClaims } from \"holon-sh/context\";\nimport { apps, createApps } from \"#holon-sh\";\nexport const claims: IdentityClaims = { name: \"db\" };\nexport const clients = [apps.asApp(), createApps({})];\n",
			"import { apps } from \"#holon-sh\";\n", "export const orders = apps.orders;", "Property 'orders' does not exist",
		},
	} {
		t.Run(language, func(t *testing.T) {
			t.Parallel()
			app := tc.app(t)
			put(t, app, tc.config, tc.settings)
			put(t, app, "server.json", plain)
			put(t, app, tc.file, tc.unrelated)
			accepts(t, app)
			put(t, app, tc.file, tc.imports+tc.undeclared+"\n")
			if output, err := check(t, app); err == nil || !strings.Contains(output, tc.missing) {
				t.Errorf("undeclared app = %v, want %q\n%s", err, tc.missing, output)
			}
			if _, err := os.Stat(filepath.Join(app, tc.directory)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("clients left behind: %v", err)
			}
			put(t, app, tc.file, tc.unrelated)
			put(t, app, "server.json", requires)
			if _, err := check(t, app); err == nil || !strings.Contains(err.Error(), "has no generated clients; run holon types generate") {
				t.Errorf("declared app = %v, want missing-clients error", err)
			}
		})
	}
}
