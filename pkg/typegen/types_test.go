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
	needNode(t)
	app := t.TempDir()
	put(t, app, "package.json", `{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`)
	put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":false,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","allowImportingTsExtensions":true}}`)
	modules, err := filepath.Abs("../../tooling/typescript/node_modules")
	if err == nil {
		err = os.Symlink(modules, filepath.Join(app, "node_modules"))
	}
	if err != nil {
		t.Fatal(err)
	}
	return app
}

// pythonApp checks generated clients against the installed SDK and mypy.
func pythonApp(t *testing.T) string {
	t.Helper()
	app := t.TempDir()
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
	if err := mcp.AddReceivingCustomMethod(server, "events/list", func(context.Context, *mcp.ServerSession, *listEventsParams) (*listEventsResult, error) {
		return &listEventsResult{Events: []Event{{Name: "order.paid", Input: id, Payload: caller}}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	handler, mux := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}), http.NewServeMux()
	mux.Handle("/{$}", handler)
	mux.Handle("/mcp/shop", handler)
	served := httptest.NewServer(mux)
	t.Cleanup(served.Close)
	return served.URL
}

func generateShop(t *testing.T, app, orders string, others ...string) {
	t.Helper()
	put(t, app, ".gitignore", "node_modules\n.venv\n")
	c, err := AppConsumer("shop", app)
	if err != nil {
		t.Fatal(err)
	}
	c.Sources = []Source{{Alias: "orders", Server: Endpoint(orders)}}
	for _, alias := range append(others, "legacy-crm") {
		c.Sources = append(c.Sources, Source{Alias: alias, Server: document(t, ordersMetadata())})
	}
	if err := Generate(t.Context(), []Consumer{*c}, Options{}); err != nil {
		t.Fatal(err)
	}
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
import { apps } from "#holon-sh";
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
export type Types = [InputTypes["orders"]["get_order"], OutputTypes["orders"]["get_order"], Inputs["shop"]["get_order"], Inputs["legacy-crm"]["lookup"]];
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
		`apps.orders.tools.get_orders({ id: "1" });`,
		`(await apps.orders.tools.get_order({ id: "1" })).total;`,
		`apps.orders.resources["orders://other"];`,
		`(await apps.orders.resources["orders://summary"].read()).total;`,
		`apps.orders.ext.events.subscribe("order.lost", { id: "1" });`,
		`apps.orders.ext.events.subscribe("order.paid", { order: "1" });`,
		`apps["legacy-crm"].tools.get_order({ id: "1" });`,
		`apps["legacy-crm"].resources["orders://summary"];`,
		`apps.billing;`,
		`apps.shop.tools.get_order({ id: "1" });`,
		`apps.shop.tools.get_order.prepare({ order: "1" });`,
		`createApps({ shop: { endpoint: "" } });`,
		`createApps({ billing: { endpoint: "" } });`,
		`export const input: Inputs["orders"]["get_order"] = { order: "1" };`,
		`export const read: Resources["orders"]["orders://summary"] = { total: 1 };`,
		`page.tools.get_order({ order: "1" });`,
		`page.tools.lookup({ id: "1" });`,
		`bind({ billing: { endpoint: "" } });`,
	)
}

func TestPythonClients(t *testing.T) {
	t.Parallel()
	app, orders := pythonApp(t), ordersServer(t)
	put(t, app, "server.py", `from mcp.server import MCPServer

from holon.apps import apps

CALL = apps.shop.prepare(apps.shop.Tools.get_order, id="1")
server = MCPServer("example.com/shop", version="1.2.0", description="Shop")


@server.tool()
async def get_order(id: str) -> str:
    return (await apps.orders.tools.get_order(id=id))["caller"]
`)
	put(t, app, "main.py", `import asyncio
import os

from holon.apps import Apps, Inputs, InputTypes, Outputs, OutputTypes, apps, create_apps

TYPES = (InputTypes.orders.get_order, OutputTypes.orders.get_order, Inputs.legacy_crm.lookup, apps.class_.Tools.lookup)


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
		generateShop(t, app, orders, "class")
	}
	accepts(t, app)
	runs(t, app, orders, "example.com/shop@1.2.0 example.com/shop@1.2.0 {'app': 'shop', 'name': 'get_order', 'arguments': {'id': '1'}}", pythonEnvironment(app), "main.py")
	rejectsEachLine(t, app, "wrong.py", `from holon.apps import Apps, Inputs, apps, create_apps
async def wrong() -> None:
`,
		`    await apps.orders.tools.get_order(order="1")`,
		`    await apps.orders.tools.get_orders(id="1")`,
		`    (await apps.orders.tools.get_order(id="1"))["total"]`,
		`    apps.orders.ext.events.subscribe(apps.orders.Events.order_lost)`,
		`    apps.orders.ext.events.subscribe(apps.orders.Events.order_paid)(order="1")`,
		`    await apps.legacy_crm.tools.get_order(id="1")`,
		`    apps.legacy_crm.ext.events.subscribe(apps.orders.Events.order_paid)`,
		`    apps.billing`,
		`    crm: Apps.legacy_crm = apps.orders`,
		`    apps.shop.tools`,
		`    apps.shop.prepare(apps.shop.Tools.get_order, order="1")`,
		`    apps.shop.prepare(apps.orders.Tools.get_order, id="1")`,
		`    create_apps({"orders": {"url": ""}})`,
		`    order: Inputs.orders.get_order = {"order": "1"}`,
	)
}

func TestGoClients(t *testing.T) {
	t.Parallel()
	app, orders := t.TempDir(), ordersServer(t)
	for _, name := range []string{"go.mod", "go.sum"} {
		put(t, app, name, strings.Replace(read(t, "../..", name), "module github.com/holon-sh/cli\n", "module example.com/shop\n", 1))
	}
	put(t, app, "main.go", `package main

import (
	"context"
	"encoding/json"
	"fmt"

	holon "github.com/holon-sh/sdk-go"

	legacycrm "example.com/shop/holon/legacycrm"
	"example.com/shop/holon/orders"
)

func main() {
	dependency := &holon.Dependency{Name: "orders", Tools: orders.Tools}
	order, err := orders.Client{Caller: dependency}.GetOrder(context.Background(), orders.GetOrderInput{Id: "1"})
	call, _ := json.Marshal(dependency.Prepare(orders.Client.GetOrder, orders.GetOrderInput{Id: "1"}))
	fmt.Println(order.Caller != "", err, string(call), len(legacycrm.Tools))
}
`)
	for range 2 {
		generateShop(t, app, orders)
	}
	runs(t, app, orders, `true <nil> {"app":"orders","name":"get_order","arguments":{"id":"1"}} 1`, "go", "run", ".")
}

// An OpenAPI document's response schemas type the results of the tools om serves for it.
func TestOpenAPIResponsesTypeResults(t *testing.T) {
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
	generate := func(t *testing.T, app, target string) {
		t.Helper()
		put(t, app, "pets.yaml", pets)
		source, err := ParseSource("pets=" + filepath.Join(app, "pets.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if err := Generate(t.Context(), []Consumer{{Name: "caller", Dir: app, Targets: []string{target}, Sources: []Source{source}}}, Options{}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("typescript", func(t *testing.T) {
		t.Parallel()
		app := typeScriptApp(t)
		generate(t, app, TargetTS)
		put(t, app, "main.ts", `import { apps } from "#holon-sh";
export const name: string = (await apps.pets.tools.getPet({ id: "1" })).name;
`)
		accepts(t, app)
		rejectsEachLine(t, app, "wrong.ts", "import { apps } from \"#holon-sh\";\n", `(await apps.pets.tools.getPet({ id: "1" })).nmae;`)
	})
	t.Run("python", func(t *testing.T) {
		t.Parallel()
		app := pythonApp(t)
		generate(t, app, TargetPy)
		put(t, app, "main.py", `from holon.apps import apps
async def use() -> None:
    name: str = (await apps.pets.tools.getPet(id="1"))["name"]
`)
		accepts(t, app)
		rejectsEachLine(t, app, "wrong.py", "from holon.apps import apps\nasync def use() -> None:\n", `    (await apps.pets.tools.getPet(id="1"))["nmae"]`)
	})
}
