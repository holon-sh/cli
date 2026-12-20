package typegen

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/clientutil"
	_ "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// check runs holon types check on app.
func check(t *testing.T, app string) (string, error) {
	var output bytes.Buffer
	c, _ := AppConsumer("app", app)
	err := Check(t.Context(), *c, Options{Stdout: &output, Stderr: &output})
	return output.String(), err
}

// typeScriptApp checks generated clients against the installed SDK and compiler.
func typeScriptApp(t *testing.T) string {
	t.Helper()
	need(t, "typescript")
	app := t.TempDir()
	put(t, app, "package.json", `{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`)
	put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":false,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","allowImportingTsExtensions":true}}`)
	put(t, app, ".gitignore", "node_modules\n")
	modules, err := filepath.Abs("../../tooling/typescript/node_modules")
	must(t, err)
	must(t, os.Symlink(modules, filepath.Join(app, "node_modules")))
	return app
}

// pythonApp checks generated clients against the installed SDK and mypy.
func pythonApp(t *testing.T) string {
	t.Helper()
	app := t.TempDir()
	put(t, app, ".gitignore", ".venv\n")
	venv, err := filepath.Abs("../../tooling/python/.venv")
	if err == nil {
		err = os.Symlink(venv, filepath.Join(app, ".venv"))
	}
	if err != nil || exec.CommandContext(t.Context(), pythonEnvironment(app), "-c", "import mypy").Run() != nil {
		t.Skip("mypy is not installed in tooling/python/.venv")
	}
	put(t, app, "pyproject.toml", "[project]\nname = \"caller\"\nversion = \"1\"\ndependencies = [\"holon-sh\"]\n")
	return app
}

func ordersServer(t *testing.T) string {
	t.Helper()
	capabilities := &mcp.ServerCapabilities{}
	capabilities.AddExtension(eventsExtension, nil)
	server := mcp.NewServer(&mcp.Implementation{Name: "example.com/orders", Version: "1.0.0"}, &mcp.ServerOptions{Capabilities: capabilities})
	id := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`)
	caller := json.RawMessage(`{"type":"object","properties":{"caller":{"type":"string"}},"required":["caller"]}`)
	server.AddTool(&mcp.Tool{Name: "get_order", InputSchema: id, OutputSchema: caller}, func(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{StructuredContent: map[string]string{"caller": request.ClientInfo().Name + "@" + request.ClientInfo().Version}}, nil
	})
	server.AddResource(&mcp.Resource{URI: "orders://summary", Name: "summary", Meta: mcp.Meta{"sh.holon/outputSchema": caller}}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "orders://summary", MIMEType: "application/json", Text: `{"caller":"anyone"}`}}}, nil
	})
	must(t, mcp.AddReceivingCustomMethod(server, "events/list", func(context.Context, *mcp.ServerSession, *listEventsParams) (*listEventsResult, error) {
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

func generateShop(t *testing.T, app, orders string, others ...Source) {
	t.Helper()
	put(t, app, "pets.yaml", pets)
	c, err := AppConsumer("shop", app)
	must(t, err)
	c.Sources = append(others, Source{Alias: "orders", Server: Endpoint(orders)}, Source{Alias: "pet-shop", Server: OpenAPI(filepath.Join(app, "pets.yaml"))})
	must(t, Generate(t.Context(), []Consumer{*c}, Options{}))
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
	program := exec.CommandContext(t.Context(), command[0], command[1:]...)
	program.Dir, program.Env = app, append(os.Environ(), "ORDERS_MCP_URL="+orders, "PYTHONDONTWRITEBYTECODE=1")
	var stderr bytes.Buffer
	program.Stderr = &stderr
	if output, err := program.Output(); err != nil || string(output) != want+"\n" {
		t.Fatalf("%q: %v\n%s%s", command, err, output, &stderr)
	}
}

func TestTypeScriptClients(t *testing.T) {
	t.Parallel()
	app, orders := typeScriptApp(t), ordersServer(t)
	put(t, app, "package.json", `{"name":"shop","version":"1.0.0","type":"module","dependencies":{"holon-sh":"^0.0.1","holon-ui":"^0.0.1"}}`)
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
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{}); err != nil || clientutil.IsFile(filepath.Join(app, "generated/holon-sh/index.mjs")) {
		t.Fatalf("listing the server before its clients exist: %v", err)
	}
	for range 2 {
		generateShop(t, app, orders)
	}
	accepts(t, app)
	runs(t, app, orders, "example.com/shop@1.2.0 anyone example.com/shop@1.2.0 shop function", "node", "main.ts")
	runs(t, app, orders, "example.com/shop@1.2.0 example.com/shop@1.2.0", "node", "page.ts")
	rejectsEachLine(t, app, "wrong.ts", `import { apps, createApps, type Inputs, type Resources } from "#holon-sh";
import { connect, createApps as bind } from "#holon-ui";
const page = await connect();
`,
		`apps.orders.tools.get_order({ order: "1" });`,
		`(await apps.orders.tools.get_order({ id: "1" })).total;`,
		`apps.orders.resources["orders://other"];`,
		`(await apps.orders.resources["orders://summary"].read()).total;`,
		`apps.orders.ext.events.subscribe("order.paid", { order: "1" });`,
		`(await apps["pet-shop"].tools.getPet({ id: "1" })).nmae;`,
		`apps["pet-shop"].resources["orders://summary"];`,
		`apps.shop.tools.get_order({ id: "1" });`,
		`apps.shop.tools.get_order.prepare({ order: "1" });`,
		`createApps({ shop: { endpoint: "" } });`,
		`export const input: Inputs["orders"]["get_order"] = { order: "1" };`,
		`export const read: Resources["orders"]["orders://summary"] = { total: 1 };`,
		`page.tools.get_order({ order: "1" });`,
		`bind({ billing: { endpoint: "" } });`,
	)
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
	put(t, app, "main.py", `import asyncio
import os

from holon.apps import Apps, Inputs, InputTypes, Outputs, OutputTypes, apps, create_apps

TYPES = (InputTypes.orders, OutputTypes.orders, Inputs.pet_shop.getPet, apps.class_.Tools.lookup)


async def paid() -> None:
    async for occurrence in apps.orders.ext.events.subscribe(apps.orders.Events.order_paid)(id="1"):
        print(occurrence.data["caller"])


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
		generateShop(t, app, orders, Source{Alias: "class", Server: document(t, ordersMetadata())})
	}
	accepts(t, app)
	runs(t, app, orders, "example.com/shop@1.2.0 example.com/shop@1.2.0 {'app': 'shop', 'name': 'get_order', 'arguments': {'id': '1'}}", pythonEnvironment(app), "main.py")
	rejectsEachLine(t, app, "wrong.py", `from holon.apps import Apps, Inputs, apps, create_apps
async def wrong() -> None:
`,
		`    await apps.orders.tools.get_order(order="1")`,
		`    (await apps.orders.tools.get_order(id="1"))["total"]`,
		`    apps.orders.ext.events.subscribe(apps.orders.Events.order_paid)(order="1")`,
		`    (await apps.pet_shop.tools.getPet(id="1"))["nmae"]`,
		`    apps.pet_shop.ext.events.subscribe(apps.orders.Events.order_paid)`,
		`    pets: Apps.pet_shop = apps.orders`,
		`    apps.shop.tools`,
		`    apps.shop.prepare(apps.shop.Tools.get_order, order="1")`,
		`    apps.shop.prepare(apps.orders.Tools.get_order, id="1")`,
		`    order: Inputs.orders.get_order = {"order": "1"}`,
	)
	prepared, err := Prepare(t.Context(), []Consumer{{Name: "shop", Dir: app, Targets: []string{TargetPy}, ServerUnread: true}}, Options{})
	if err == nil {
		err = prepared.WriteClients("shop", app)
	}
	if err == nil {
		_, err = ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{})
	}
	if err != nil {
		t.Fatalf("a server started before its contract is read: %v", err)
	}
}

func TestGoClients(t *testing.T) {
	t.Parallel()
	app, orders := t.TempDir(), ordersServer(t)
	for _, name := range []string{"go.mod", "go.sum"} {
		put(t, app, name, strings.Replace(read(t, "../..", name), "module github.com/holon-sh/cli\n", "module example.com/shop\n", 1))
	}
	put(t, app, "package.json", `{"dependencies":{"holon-ui":"^0.0.1"}}`)
	runtimePackage(t, app, "holon-ui")
	put(t, app, "server.json", `{"name":"example.com/shop","version":"1.2.0","description":"Shop"}`)
	put(t, app, "server.go", "package main\n\nconst protocol = \"mcp\"\n")
	put(t, app, "main.go", `package main

import (
	"context"
	"encoding/json"
	"fmt"

	holon "github.com/holon-sh/sdk-go"

	"example.com/shop/holon/orders"
	"example.com/shop/holon/petshop"
)

func main() {
	dependency := &holon.Dependency{Name: "orders", Tools: orders.Tools}
	order, err := orders.Client{Caller: dependency}.GetOrder(context.Background(), orders.GetOrderInput{Id: "1"})
	call, _ := json.Marshal(dependency.Prepare(orders.Client.GetOrder, orders.GetOrderInput{Id: "1"}))
	fmt.Println(order.Caller != "", err, string(call), len(petshop.Tools))
}
`)
	for range 2 {
		generateShop(t, app, orders)
	}
	runs(t, app, orders, `true <nil> {"app":"orders","name":"get_order","arguments":{"id":"1"}} 1`, "go", "run", ".")
	if page := read(t, app, "generated/holon-ui/index.mjs"); strings.Contains(page, "connect") {
		t.Fatalf("the page of a server without a contract connects to it: %s", page)
	}
}

func TestTypeScriptCheckDiscovery(t *testing.T) {
	t.Parallel()
	need(t, "typescript")
	tsc, err := filepath.Abs("../../tooling/typescript/node_modules/typescript/bin/tsc")
	must(t, err)
	app := t.TempDir()
	// A compiler package that exposes bin.tsc without a JavaScript API, as TypeScript 7 does.
	put(t, app, "node_modules/typescript/package.json", `{"bin":{"tsc":"compiler.cjs"}}`)
	put(t, app, "node_modules/typescript/compiler.cjs", fmt.Sprintf("require(%q);", tsc))
	put(t, app, "package.json", `{"type":"module"}`)
	put(t, app, "packages/api/package.json", `{"type":"module"}`)
	put(t, app, "packages/api/check.ts", "export const total = 1;")
	put(t, app, "packages/api/wrong.ts", `export const wrong: number = "wrong";`)
	project := filepath.Join(app, "packages", "api")
	runCheck := func(entry string) (string, error) {
		var out bytes.Buffer
		err := checkLanguage(t.Context(), project, entry, "typescript", Options{Stdout: &out, Stderr: &out})
		return out.String(), err
	}
	if _, err := runCheck(""); err == nil || !strings.Contains(err.Error(), "no tsconfig.json") {
		t.Fatalf("without tsconfig: %v", err)
	}
	if out, err := runCheck("wrong.ts"); err == nil || !strings.Contains(out, "wrong.ts") {
		t.Fatalf("entry without tsconfig: %v\n%s", err, out)
	}
	opts := `{"strict":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","types":[]}`
	put(t, app, "tsconfig.json", `{"compilerOptions":`+opts+`}`)
	if out, err := runCheck(""); err == nil || !strings.Contains(out, "wrong.ts") {
		t.Fatalf("ancestor tsconfig: %v\n%s", err, out)
	}
	// The application's file selection takes precedence over entry/discovery.
	put(t, app, "tsconfig.json", `{"compilerOptions":`+opts+`,"files":["packages/api/check.ts"]}`)
	if out, err := runCheck("wrong.ts"); err != nil {
		t.Fatalf("tsconfig files selection: %v\n%s", err, out)
	}
}
