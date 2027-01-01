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
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/appcheck"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/protocol"
	_ "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func check(t *testing.T, app string) (string, error) {
	var output bytes.Buffer
	c, _ := AppConsumer("app", app, RunsFromSource(app))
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
		if name := entry.Name(); name != "typescript-6" {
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

// goApp returns a directory with this module's dependencies under the module path.
func goApp(t *testing.T, module string) string {
	t.Helper()
	app := t.TempDir()
	for _, name := range []string{"go.mod", "go.sum"} {
		put(t, app, name, strings.Replace(read(t, "../..", name), "module github.com/holon-sh/cli\n", "module "+module+"\n", 1))
	}
	return app
}

// The events/poll request and its answer, as the SDKs send and read them.
type (
	pollParams struct {
		mcp.ParamsBase
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Cursor    *string         `json:"cursor"`
	}
	pollOccurrence struct {
		EventID   string          `json:"eventId"`
		Name      string          `json:"name"`
		Timestamp string          `json:"timestamp"`
		Data      json.RawMessage `json:"data"`
	}
	pollResult struct {
		mcp.ResultBase
		ResultType string           `json:"resultType"`
		Events     []pollOccurrence `json:"events"`
		Cursor     string           `json:"cursor"`
		HasMore    bool             `json:"hasMore"`
		NextPollMs int              `json:"nextPollMs"`
	}
)

func ordersServer(t *testing.T) string {
	t.Helper()
	caps := &mcp.ServerCapabilities{}
	caps.AddExtension("io.modelcontextprotocol/events", nil)
	caps.AddExtension("io.modelcontextprotocol/files", map[string]any{"maxInlineBytes": 8})
	server := mcp.NewServer(&mcp.Implementation{Name: "example.com/orders", Version: "1.0.0"}, &mcp.ServerOptions{Capabilities: caps})
	id := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`)
	caller := json.RawMessage(`{"type":"object","properties":{"caller":{"type":"string"},"status":{"enum":["paid","refunded"]},"payment":{"$ref":"#/$defs/Payment"}},"required":["caller"],"additionalProperties":false,"$defs":{
		"Payment":{"id":"Payment","oneOf":[{"$ref":"#/$defs/Declined"},{"type":"object","properties":{"paid":{"type":"boolean"}},"additionalProperties":false}]},
		"Declined":{"id":"Declined","type":"object","properties":{"reason":{"type":"string"}},"required":["reason"],"additionalProperties":false}}}`)
	server.AddTool(&mcp.Tool{Name: "get_order", InputSchema: id, OutputSchema: caller, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		caller := r.ClientInfo().Name + "@" + r.ClientInfo().Version
		if subject := r.Extra.Header.Get("X-Holon-Subject"); subject != "" {
			caller += " as " + subject + " via " + r.Extra.Header.Get("X-Holon-Actor")
		}
		return &mcp.CallToolResult{StructuredContent: map[string]string{"caller": caller, "added": "later"}}, nil
	})
	server.AddTool(&mcp.Tool{Name: "delete_order", InputSchema: id, OutputSchema: id, Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), Title: "Delete \"order\" & <log>\n🔥"}}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{StructuredContent: map[string]string{"id": "1"}}, nil
	})
	server.AddTool(&mcp.Tool{Name: "refuse", InputSchema: id, OutputSchema: id}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			IsError:           true,
			Content:           []mcp.Content{&mcp.TextContent{Text: "Out of stock."}},
			StructuredContent: map[string]any{"sku": "tea"},
		}, nil
	})
	for name, returned := range map[string]struct {
		schema json.RawMessage
		result mcp.CallToolResult
	}{
		"sync": {json.RawMessage(`{"type":"object","properties":{"result":{"type":"null"}},"required":["result"]}`), mcp.CallToolResult{StructuredContent: map[string]any{"result": nil}}},
		"ids":  {json.RawMessage(`{"type":"object","properties":{"result":{"type":"array","items":{"type":"string"}}},"required":["result"]}`), mcp.CallToolResult{StructuredContent: map[string][]string{"result": {"1"}}}},
	} {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`), OutputSchema: returned.schema}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &returned.result, nil
		})
	}
	server.AddTool(&mcp.Tool{Name: "attach", OutputSchema: id, InputSchema: json.RawMessage(`{"type":"object","properties":{"receipt":{"type":"object","x-mcp-file":{"maxSize":8},"properties":{
		"id":{"type":"string"},"name":{"type":"string"},"mimeType":{"type":"string"},"size":{"type":"integer"},"data":{"type":"string"}},"required":["id","mimeType","size"]}},"required":["receipt"]}`)}, func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var sent struct{ Receipt struct{ Data []byte } }
		err := json.Unmarshal(r.Params.Arguments, &sent)
		return &mcp.CallToolResult{StructuredContent: map[string]string{"id": string(sent.Receipt.Data)}}, err
	})
	server.AddResource(&mcp.Resource{URI: "orders://summary", Name: "summary", Meta: mcp.Meta{"sh.holon/outputSchema": caller}}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "orders://summary", MIMEType: "application/json", Text: `{"caller":"anyone","payment":{"added":"later"}}`}}}, nil
	})
	sinceFilter := json.RawMessage(`{"oneOf":[{"type":"object","properties":{"since":{"type":"string"}},"required":["since"]},{"type":"object","properties":{"order_id":{"type":"string"}},"required":["order_id"]}]}`)
	sincePayload := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"},"since":{"type":"string"},"order_id":{"type":"string"}},"required":["id"]}`)
	openSinceFilter := json.RawMessage(`{"type":"object","properties":{"since":{"type":"string"}},"required":["since"],"additionalProperties":true}`)
	openSincePayload := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"},"since":{"type":"string"},"extra":{"type":"integer"}},"required":["id"]}`)
	ok(t, mcp.AddReceivingCustomMethod(server, "events/list", func(context.Context, *mcp.ServerSession, *listEventsParams) (*listEventsResult, error) {
		return &listEventsResult{Events: []Event{
			{Name: "order.paid", Input: id, Payload: caller},
			{Name: "audit", Input: sinceFilter, Payload: sincePayload},
			{Name: "open_audit", Input: openSinceFilter, Payload: openSincePayload},
		}}, nil
	}))
	ok(t, mcp.AddReceivingCustomMethod(server, "events/poll", func(_ context.Context, _ *mcp.ServerSession, p *pollParams) (*pollResult, error) {
		var args struct {
			Since   string `json:"since"`
			OrderID string `json:"order_id"`
			Extra   int    `json:"extra"`
		}
		_ = json.Unmarshal(p.Arguments, &args)
		if p.Cursor == nil {
			return &pollResult{ResultType: "complete", Events: []pollOccurrence{}, Cursor: "c0", NextPollMs: 1000}, nil
		}
		payload := map[string]any{"id": "e1", "since": args.Since, "order_id": args.OrderID}
		if p.Name == "open_audit" {
			payload = map[string]any{"id": "e1", "since": args.Since, "extra": args.Extra}
		}
		data, _ := json.Marshal(payload)
		return &pollResult{ResultType: "complete", Events: []pollOccurrence{{EventID: "e1", Name: p.Name, Timestamp: "2026-01-01T00:00:00Z", Data: data}}, Cursor: "e1", NextPollMs: 1000}, nil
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
  /adoptions:
    get:
      operationId: watchAdoptions
      parameters: [{name: shelter, in: query, required: true, schema: {type: string}}]
      responses:
        '200': {description: ok, content: {text/event-stream: {schema: {type: object, properties: {data: {type: string}}}}}}
components:
  schemas:
    Pet: {type: object, required: [name], properties: {name: {type: string}, friends: {type: array, items: {$ref: '#/components/schemas/Pet'}}}}
`

func generateShop(t *testing.T, app, name, alias, orders string, others ...Source) {
	t.Helper()
	put(t, app, "pets.yaml", pets)
	c := must(AppConsumer(name, app, RunsFromSource(app)))(t)
	c.Alias = alias
	if len(others) > 0 {
		c.Descriptor = must(declares(bindsStores))(t)
	}
	c.Sources = append(others, Source{Alias: "orders", Server: Endpoint(orders)}, Source{Alias: "pet-shop", Server: OpenAPI(filepath.Join(app, "pets.yaml"))})
	ok(t, Generate(t.Context(), []Consumer{*c}, Options{}))
}

func accepts(t *testing.T, app string) {
	t.Helper()
	if output, err := check(t, app); err != nil {
		t.Fatalf("check: %v\n%s", err, output)
	}
}

func rejectsEachLine(t *testing.T, app, file, imports string, uses ...string) (output string) {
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
	return output
}

func says(t *testing.T, output string, messages ...string) {
	t.Helper()
	for _, message := range messages {
		if !strings.Contains(output, message) {
			t.Errorf("no error says %s\n%s", message, output)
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
import { apps, createApps, CallError } from "./generated/holon-sh/index.mjs";
export const used = [createApps, CallError];
const server = new McpServer({ name: "example.com/shop", version: "1.2.0", description: "Shop" });
server.registerTool("get_order", { inputSchema: z.object({ id: z.string() }), outputSchema: z.object({ caller: z.string() }) }, async input => ({ content: [], structuredContent: await apps.orders.get_order(input) }));
export default server;
`)
	put(t, app, "main.ts", `import type { Tools } from "holon-sh/runtime";
import { apps, CallError, createApps, "data-store" as store, global, type Apps, type Contracts, type Inputs, type InputTypes, type Outputs, type OutputTypes, type Resources } from "#holon-sh";
const input: Inputs["orders"]["get_order"] = { id: "1" };
const { caller }: Outputs["orders"]["get_order"] = await apps.orders.get_order(input);
const read: Resources["orders"]["orders://summary"] = await apps.orders.resources["orders://summary"].read();
const bound = createApps({ orders: { endpoint: process.env.ORDERS_MCP_URL! } });
const paid = async () => { const since = await apps.orders["order.paid"].now({ id: "1" }); for await (const { data } of apps.orders["order.paid"].subscribe({ id: "1" }, { since })) return data.caller; };
export const adopted = async () => { const since = await apps["pet-shop"].watchAdoptions.now({ shelter: "1" }); for await (const { data } of apps["pet-shop"].watchAdoptions.subscribe({ shelter: "1" }, { since })) return data.data.trim(); };
const called: { app: string; name: string } = apps.shop.get_order.prepare(input);
export const filed = apps.orders.attach.prepare({ receipt: { id: "1", mimeType: "text/plain", size: 4, data: "cGFpZA==" } });
export type Types = [InputTypes["orders"], OutputTypes["orders"], Inputs["shop"]["get_order"], Inputs["pet-shop"]["getPet"]];
const clients: Apps["orders"][] = [bound.orders, apps.withSubject().orders, apps.withSubject("user", { actor: "scheduler" }).orders];
const ask = async (orders: Tools<Contracts["orders"]>) => (await orders.get_order(input)).caller;
const callers = await Promise.all(clients.map(ask));
if (read.payment && "reason" in read.payment) console.log(read.payment.reason.trim());
console.log(caller, JSON.stringify(read), ...callers, called.app, typeof paid);
const ids: Outputs["orders"]["ids"] = await apps.orders.ids();
const attached: Inputs["orders"]["attach"] = { receipt: new File(["paid"], "receipt.txt", { type: "text/plain" }) };
console.log(ids.map(id => id.length), await apps.orders.sync(), (await apps.orders.attach(attached)).id);
const refused = await apps.orders.refuse({ id: "1" }).catch(e => e instanceof CallError ? [e.app + "." + e.tool, e.message, JSON.stringify(e.data)].join(":") : "");
process.env.STORE_URL = process.env.GLOBAL_URL = "postgres://shop";
console.log(store.STORE_URL, global.GLOBAL_URL, typeof apps.global.bind, refused);
`)
	put(t, app, "page.ts", `import type { Tools } from "holon-ui/runtime";
import { CallError, connect, createApps, type Contracts } from "#holon-ui";
Object.assign(globalThis, { location: { origin: process.env.ORDERS_MCP_URL } });
const { app, close } = await connect();
const ask = async (shop: Tools<Contracts["shop"]>) => (await shop.get_order({ id: "1" })).caller;
const endpoint = process.env.ORDERS_MCP_URL!;
const bound = createApps({ shop: { endpoint }, orders: { endpoint } });
const refused = await bound.orders.refuse({ id: "1" }).catch(e => e instanceof CallError ? [e.app + "." + e.tool, e.message, JSON.stringify(e.data)].join(":") : "");
console.log(await ask(app), await ask(bound.shop), refused);
await close();
`)
	served := read(t, app, "server.ts")
	bound := strings.Replace(served, `description: "Shop" }`, `description: "Shop" }, { capabilities: { extensions: { "sh.holon/app": `+bindsStores+` } } }`, 1)
	refusesEarlyRead := func() {
		t.Helper()
		put(t, app, "server.ts", "import { \"data-store\" as store } from \"./generated/holon-sh/index.mjs\";\nexport const url = store.STORE_URL;\n"+bound)
		if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{}); err == nil || !strings.Contains(err.Error(), "STORE_URL is not set") {
			t.Fatalf("a server that reads a missing variable = %v, want its name", err)
		}
	}
	refusesEarlyRead()
	put(t, app, "server.ts", "import { \"data-store\" as store } from \"./generated/holon-sh/index.mjs\";\nexport const url = () => store.STORE_URL;\n"+bound)
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{}); err != nil || IsFile(filepath.Join(app, "generated/holon-sh/index.mjs")) {
		t.Fatalf("listing the server before its clients exist: %v", err)
	}
	put(t, app, "server.ts", served)
	generateShop(t, app, "shop", "", orders)
	runs(t, app, orders, "example.com/shop 1.2.0 Shop", "node", "--input-type=module", "-e", `import server from "./generated/holon-ui/server.mjs"; console.log(server.name, server.version, server.description);`)
	generateShop(t, app, "shop", "", orders, stores(t)...)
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
	put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":false,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","types":["node"],"allowImportingTsExtensions":true,"rootDir":"."},"include":["server.ts","main.ts","page.ts"]}`)
	put(t, app, "hooks/pre-deploy.ts", `import { apps } from "#holon-sh"; export async function run() { await apps.orders.get_order({ id: "1" }); }`)
	accepts(t, app)
	rejectsEachLine(t, app, "hooks/pre-deploy.ts", "import { apps } from \"#holon-sh\";\n", `export const bad = () => apps.orders.get_order({ order: "1" });`)
	ok(t, os.RemoveAll(filepath.Join(app, "hooks")))
	put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":false,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","types":["node"],"allowImportingTsExtensions":true}}`)
	runs(t, app, orders, `example.com/shop@1.2.0 {"caller":"anyone","payment":{"added":"later"}}`+strings.Repeat(" example.com/shop@1.2.0", 3)+" as user via scheduler shop function\n[ 1 ] undefined paid\npostgres://shop postgres://shop function orders.refuse:Out of stock.:{\"sku\":\"tea\"}", "node", "main.ts")
	runs(t, app, orders, "example.com/shop@1.2.0 example.com/shop@1.2.0 orders.refuse:Out of stock.:{\"sku\":\"tea\"}", "node", "page.ts")
	rejectsEachLine(t, app, "wrong.ts", "import { apps, createApps, \"data-store\" as store, type Inputs, type Resources } from \"#holon-sh\";\nimport { connect, createApps as bind } from \"#holon-ui\";\nconst { app } = await connect();\n",
		`apps.orders.get_order({ order: "1" });`, `(await apps.orders.get_order({ id: "1" })).total;`,
		`(await apps.orders.ids()).result;`,
		`apps.orders.attach({ receipt: { id: "1", mimeType: "text/plain", size: 4 } });`, `apps.orders.attach({ receipt: { type: "text/plain", size: 4, stream: "paid" } });`,
		`apps.orders.attach.prepare({ receipt: new File(["paid"], "r.txt") });`,
		`apps.orders.resources["orders://other"];`, `(await apps.orders.resources["orders://summary"].read()).total;`,
		`apps.orders["order.paid"].subscribe({ order: "1" }, { since: "1" });`, `(await apps["pet-shop"].getPet({ id: "1" })).nmae;`, `apps["pet-shop"].watchAdoptions.subscribe({}, { since: "1" });`,
		`apps["pet-shop"].resources["orders://summary"];`, `apps.shop.get_order({ id: "1" });`,
		`apps.shop.get_order.prepare({ order: "1" });`, `createApps({ shop: { endpoint: "" } });`,
		`apps.orders.get_order.start({ id: "1" });`, `apps.withSubject().withSubject();`, `createApps({ orders: { endpoint: "" } }).withSubject();`,
		`export const input: Inputs["orders"]["get_order"] = { order: "1" };`, `export const read: Resources["orders"]["orders://summary"] = { total: 1 };`,
		`app.get_order({ order: "1" });`, `bind({ billing: { endpoint: "" } });`,
		`store.GLOBAL_URL;`, `(await import("#holon-sh")).unnamed.STORE_URL;`, `(await import("#holon-ui")).global;`,
		`(await import("#holon-sh")).ToolCallError;`, `(await import("#holon-ui")).ToolCallError;`,
		`(await import("./generated/holon-sh/tools/orders/index.mjs")).ToolError;`,
		`(await import("./generated/holon-sh/tools/orders/index.mjs")).client;`,
	)
	refusesEarlyRead()
	t.Run("hooks outside the project", func(t *testing.T) {
		app := t.TempDir()
		ok(t, os.MkdirAll(filepath.Join(app, "node_modules"), 0o755))
		ok(t, os.Symlink(must(filepath.Abs("../../tooling/typescript/node_modules/typescript"))(t), filepath.Join(app, "node_modules", "typescript")))
		put(t, app, "package.json", `{"type":"module","imports":{"#util":"./dist/util.js"}}`)
		put(t, app, "src/util.ts", `export const local = (n: number): string => String(n);`)
		put(t, app, "src/deep/out.ts", `import { shared } from "../../shared/index.js"; export const out: number = shared;`)
		put(t, app, "lib/index.ts", `export function tag(v) { return String(v); }`)
		put(t, app, "lib/tsconfig.json", `{"compilerOptions":{"composite":true,"outDir":"dist","strict":false,"module":"NodeNext"}}`)
		put(t, app, "bad/tsconfig.json", `{"compilerOptions":{"composite":true,"module":"NodeNext"}}`)
		put(t, app, "bad/index.ts", `export const count: number = "1";`)
		put(t, app, "globals/tsconfig.json", `{"compilerOptions":{"noLib":true,"types":[]},"files":["index.ts"]}`)
		put(t, app, "globals/index.ts", `export const count = 1;`)
		put(t, app, "shared/index.ts", `export const shared = 1;`)
		const hook = `import { local } from "#util"; import { tag } from "../lib/index.js"; import { shared } from "../shared/index.js"; export const label: string = local(shared) + tag(1);`
		const wrong = "import { tag } from \"../lib/index.js\";\nexport const é: string = \"é\", label: number = tag(1);"
		for _, tc := range []struct{ project, hook, want string }{
			{`"files":[],"references":[{"path":"./lib"}]`, wrong, "hooks/pre-deploy.ts(2,31): error TS2322: "},
			{`"include":["src/*.ts"],"references":[{"path":"./lib"},{"path":"./bad"}]`, hook, "bad/index.ts(1,14): error TS2322: "},
			{`"include":["src/*.ts","shared/index.ts"],"references":[{"path":"./lib"}]`, hook, "error TS6059: "},
			{`"files":["src/deep/out.ts"],"references":[{"path":"./lib"}]`, hook, "src/deep/out.ts(1,24): error TS6059: "},
			{`"files":[],"references":[{"path":"./lib"},{"path":"./globals"}]`, `export const shared = 1;`, "error TS2318: "},
			{`"include":["src/*.ts"],"references":[{"path":"./lib"}],`, hook, ""},
			{`"include":["src/*.ts"],"references":[{"path":"./lib"}]]`, hook, "tsconfig.json(1,"},
		} {
			put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"module":"NodeNext","rootDir":"src","outDir":"dist"},`+tc.project+`}`)
			put(t, app, "hooks/pre-deploy.ts", tc.hook)
			var out bytes.Buffer
			if err := appcheck.Run(t.Context(), app, appcheck.Spec{Checker: appcheck.TSC, Program: "node"}, nil, &out, &out); !strings.HasPrefix(out.String(), tc.want) || (err == nil) != (tc.want == "") {
				t.Errorf("%s under %s = %v\n%s", tc.hook, tc.project, err, &out)
			}
		}
	})
}

func TestPythonClients(t *testing.T) {
	t.Parallel()
	app, orders := pythonApp(t), ordersServer(t)
	const declared = "from mcp.server.extension import Extension\nclass Declared(Extension):\n    identifier = \"sh.holon/app\"\n    def settings(self) -> dict[str, object]:\n        return " + bindsStores + "\n"
	put(t, app, "server.py", declared+"from mcp.server import MCPServer\nfrom holon.apps import data_store\nurl = data_store.STORE_URL\nserver = MCPServer(\"example.com/shop\", version=\"1.2.0\", description=\"Shop\", extensions=[Declared()])\n")
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{}); err == nil || !strings.Contains(err.Error(), "data_store.STORE_URL") {
		t.Fatalf("a server that reads a variable before its clients exist = %v, want an error", err)
	}
	put(t, app, "server.py", declared+`from mcp.server import MCPServer
from holon.apps import Apps, CallError, Inputs, InputTypes, Outputs, OutputTypes, apps, create_apps, data_store, global_
class Refused(CallError): ...
CALL = apps.shop.get_order.prepare(id="1")
server = MCPServer("example.com/shop", version="1.2.0", description="Shop", extensions=[Declared()])
@server.tool()
async def get_order(id: str) -> str:
    return (await apps.orders.get_order(id=id))["caller"]
`)
	if _, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{}); err != nil || IsFile(filepath.Join(app, "holon/apps/__init__.py")) {
		t.Fatalf("listing the Python server before its clients exist: %v", err)
	}
	put(t, app, "main.py", `import asyncio, functools, os
import holon.apps.orders as orders_mod
import holon.apps.orders.events as orders_events
from holon.app import CallError as AppCallError, File, ToolCall
from holon.apps import Apps, CallError, Inputs, InputTypes, Outputs, OutputTypes, apps, create_apps, data_store, global_
TYPES = (InputTypes.orders, OutputTypes.orders, Inputs.pet_shop.getPet, apps.class_.lookup, apps.global_.bind)
FIND: ToolCall[object] = apps.class_.find.prepare(order=1)
FIND_CALL = functools.partial(apps.class_.find, email="a@b.c")
WHATEVER: ToolCall[object | None] = apps.class_.whatever.prepare()
async def cents() -> list[int]:
    return [price["net"]["cents"] + price["tax"]["cents"] for price in await apps.class_.prices() or []]
async def ask(orders: Apps.orders) -> Outputs.orders.get_order:
    return await orders.get_order(id="1")
async def main() -> None:
    assert CallError is AppCallError
    assert not hasattr(orders_mod, "ToolError")
    assert not hasattr(orders_events, "ToolError")
    order: Inputs.orders.get_order = {"id": "1"}
    answer = await apps.orders.get_order(**order)
    receipt = File(b"paid", mime_type="text/plain")
    bound = create_apps({"orders": {"endpoint": os.environ["ORDERS_MCP_URL"]}})
    clients = [bound.orders, apps.using(timeout=30).orders, apps.with_subject().orders, apps.with_subject("user", actor="scheduler").orders]
    refused = ""
    try:
        await apps.orders.refuse(id="1")
    except CallError as exc:
        refused = f"{exc.app}.{exc.tool}:{exc}:{exc.data}"
    ids: list[str] = await apps.orders.ids()
    await apps.orders.sync()
    structured = await apps.orders.tools.call(apps.orders.get_order.prepare(id="1"))
    wrapped = await apps.orders.tools.call(apps.orders.ids.prepare())
    assert structured.result_type == "complete" and not structured.is_error and structured.structured_content["caller"]
    assert wrapped.result_type == "complete" and not wrapped.is_error and wrapped.structured_content is not None
    audit_cursor = await apps.orders.audit.now(since="2026-12-01")
    audit_since = ""
    async for ev in apps.orders.audit.subscribe(audit_cursor, since="2026-12-01"):
        audit_since = ev.data.get("since", "")
        break
    audit_order = ""
    async for ev in apps.orders.audit.subscribe(since=audit_cursor, order_id="123"):
        audit_order = ev.data.get("order_id", "")
        break
    open_cursor = await apps.orders.open_audit.now(since="2026-12-01", extra=1)
    open_got: tuple[object, object] = ("", 0)
    async for open_ev in apps.orders.open_audit.subscribe(open_cursor, since="2026-12-01", extra=1):
        open_got = (open_ev.data.get("since", ""), open_ev.data.get("extra", 0))
        break
    print(answer, *[(await ask(client))["caller"] for client in clients], apps.shop.get_order.prepare(id="1"), (await apps.orders.attach(receipt=receipt))["id"], refused, ids, audit_since, audit_order, open_got)
    os.environ.pop("STORE_URL", None)
    try:
        print(data_store.STORE_URL)
    except KeyError as missing:
        os.environ["STORE_URL"] = os.environ["GLOBAL_URL"] = "postgres://shop"
        print(missing, data_store.STORE_URL, global_.GLOBAL_URL)
asyncio.run(main())
`)
	class := ordersMetadata()
	class.Schema.Tools = []Tool{lookupTool, statusTool, {Name: "find", Input: json.RawMessage(`{"oneOf":[{"type":"object","properties":{"email":{"type":"string"}},"required":["email"]},{"type":"object","properties":{"order":{"type":"integer"}},"required":["order"]}]}`)}}
	class.Schema.Tools = append(class.Schema.Tools, Tool{Name: "prices", Input: json.RawMessage(`{"type":"object"}`), Returns: "value",
		Output: json.RawMessage(`{"type":"object","properties":{"result":{"type":"array","items":{"type":"object","properties":{"net":{"type":"object","properties":{"cents":{"type":"integer"}},"required":["cents"]},"tax":{"$ref":"#/properties/result/items/properties/net"}},"required":["net","tax"]}}}}`)})
	class.Schema.Tools = append(class.Schema.Tools, Tool{Name: "whatever", Input: json.RawMessage(`{"type":"object"}`), Returns: "value", Output: json.RawMessage(`{"type":"object","properties":{"result":true}}`)})
	class.Schema.Tools[1].Name = "tasks"
	class.Schema.Tools[0].Annotations, class.Schema.Tools[1].Annotations = json.RawMessage(`{"list":[true,null,42.5]}`), json.RawMessage(" null ")
	for range 2 {
		generateShop(t, app, "till", "shop", orders, append(stores(t), Source{Alias: "class", Server: must(NewDocument(class))(t)}, Source{Alias: "environ", Server: must(NewDocument(class))(t)})...)
	}
	put(t, app, "mypy.py", "raise RuntimeError('local mypy executed')\n")
	accepts(t, app)
	ok(t, os.Remove(filepath.Join(app, "mypy.py")))
	runs(t, app, orders, "{'added': 'later', 'caller': 'example.com/shop@1.2.0'}"+strings.Repeat(" example.com/shop@1.2.0", 4)+" as user via scheduler {'app': 'shop', 'name': 'get_order', 'arguments': {'id': '1'}} paid orders.refuse:Out of stock.:{'sku': 'tea'} ['1'] 2026-12-01 123 ('2026-12-01', 1)\n'STORE_URL' postgres://shop postgres://shop", filepath.Join(app, ".venv", "bin", "python"), "main.py")
	output := rejectsEachLine(t, app, "wrong.py", "from holon.apps import Apps, Inputs, apps, create_apps, data_store\nasync def wrong() -> None:\n",
		`    await apps.orders.get_order(order="1")`, `    (await apps.orders.get_order(id="1"))["total"]`, `    (await apps.orders.get_order(id="1")).get("status") == "sold"`,
		`    (await apps.orders.ids())["result"]`, `    synced = await apps.orders.sync()`,
		`    apps.orders.audit.subscribe(since="2026-12-01")`, `    apps.orders.audit.subscribe(order_id="123")`,
		`    apps.orders.open_audit.subscribe(since="2026-12-01")`,
		`    (await apps.pet_shop.getPet(id="1"))["nmae"]`, `    pets: Apps.pet_shop = apps.orders`,
		`    apps.shop.tools`, `    await apps.shop.get_order(id="1")`, `    apps.shop.get_order.prepare(order="1")`,
		`    await apps.class_.tasks()`, `    (await apps.class_.prices() or [])[0]["tax"]["total"]`, `    (await apps.class_.prices())[0]`, `    await apps.orders.get_order.start(id="1")`, `    apps.with_subject().with_subject()`, `    create_apps({}).with_subject()`,
		`    order: Inputs.orders.get_order = {"order": "1"}`, `    await apps.orders.attach(receipt={"id": "1", "mimeType": "text/plain", "size": 4})`,
		`    data_store.GLOBAL_URL`, `    from holon.apps import unnamed`,
		`    from holon.apps.orders import ToolError`, `    from holon.apps.orders.events import ToolError`,
	)
	says(t, output, `left operand type: "Literal['paid', 'refunded']`)
	ok(t, must(Prepare(t.Context(), []Consumer{{Name: "till", Alias: "shop", Dir: app, Targets: []string{TargetPy}, ServerUnread: true}}, Options{}))(t).WriteClients("till", app))
	must(ResolveDocument(t.Context(), Source{Server: Path{Dir: app}}, Options{}))(t)
}

func TestGoClients(t *testing.T) {
	t.Parallel()
	app, orders := goApp(t, "example.com/shop"), ordersServer(t)
	put(t, app, "server/server.go", `package main
import (
	"context"; "encoding/json"; "errors"; "fmt"; "log"; "os"; "strings"
	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/files"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"example.com/shop/holon/datastore"; "example.com/shop/holon/global"; "example.com/shop/holon/orders"; "example.com/shop/holon/petshop"
)
type answer map[string]any
func (a answer) CallTool(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error) { return &mcp.CallToolResult{StructuredContent: a}, nil }
func main() {
	if len(os.Args) == 1 {
		server := mcp.NewServer(&mcp.Implementation{Name: "example.com/shop", Version: "1.2.0", Description: "Shop"}, nil)
		mcp.AddTool(server, &mcp.Tool{Name: "sell" + os.Getenv("SECRET")}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) { return nil, nil, nil })
		log.Fatal(holon.Serve(context.Background(), server))
	}
	client, err := orders.Connect(context.Background())
	if err != nil { log.Fatal(err) }
	order, err := client.GetOrder(context.Background(), orders.GetOrderInput{ID: "1"})
	attach := orders.AttachInput{Receipt: files.Reader("", "text/plain", 4, strings.NewReader("paid"))}
	var _ files.File = attach.Receipt
	paid, failed := orders.Client{}.Attach(context.Background(), attach)
	ids, idsErr := orders.Client{}.IDs(context.Background(), orders.IDsInput{})
	syncErr := client.Sync(context.Background(), orders.SyncInput{})
	fmt.Println(order.Caller != "", err, len(petshop.Tools), paid.ID, failed, ids, idsErr, syncErr)
	_, refuseErr := client.Refuse(context.Background(), orders.RefuseInput{ID: "1"})
	ce, isCall := errors.AsType[*holon.CallError](refuseErr)
	_, isFn := errors.AsType[*holon.FnError](refuseErr)
	fmt.Println(isCall, isFn, ce.App, ce.Tool, ce.Message, ce.Data, ce.Result != nil)
	petRefusal, petOK := errors.AsType[*holon.CallError](error(&petshop.Error{Tool: "getPet", Result: &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "Missing."}}}}))
	fmt.Println(petRefusal.App, petRefusal.Tool, petRefusal.Message, petOK)
	inputRequired := new(mcp.CallToolResult)
	if err := json.Unmarshal([]byte(`+"`"+`{"resultType":"input_required","inputRequests":{"connect":{"method":"elicitation/create","params":{"mode":"url","message":"Connect your account.","url":"https://orders.example/connect","elicitationId":"1"}}}}`+"`"+`), inputRequired); err != nil { log.Fatal(err) }
	asked, askedOK := errors.AsType[*holon.CallError](error(&orders.Error{Tool: "sync", Result: inputRequired}))
	fmt.Println(asked.App, asked.Tool, asked.Message, askedOK)
	_, renamed := orders.Client{Caller: answer{"actor": "me"}}.GetOrder(context.Background(), orders.GetOrderInput{ID: "1"})
	_, extraNum := orders.Client{Caller: answer{"caller": "me", "added": json.Number("1e400")}}.GetOrder(context.Background(), orders.GetOrderInput{ID: "1"})
	_, unlisted := orders.Client{Caller: answer{"caller": "me", "status": "sold"}}.GetOrder(context.Background(), orders.GetOrderInput{ID: "1"})
	_, null := orders.Client{Caller: answer{"caller": nil}}.GetOrder(context.Background(), orders.GetOrderInput{ID: "1"})
	_, missingList := orders.Client{Caller: answer{"ids": nil}}.IDs(context.Background(), orders.IDsInput{})
	_, nullItem := orders.Client{Caller: answer{"result": []any{nil}}}.IDs(context.Background(), orders.IDsInput{})
	_, nullList := orders.Client{Caller: answer{"result": nil}}.IDs(context.Background(), orders.IDsInput{})
	_, nested := petshop.Client{Caller: answer{"name": "Rex", "friends": []answer{{}}}}.GetPet(context.Background(), petshop.GetPetInput{ID: "1"})
	fmt.Println(renamed != nil, unlisted != nil, extraNum == nil, null != nil, strings.Contains(fmt.Sprint(missingList), "ids.result"), strings.Contains(fmt.Sprint(nullItem), "ids.result"), nullList == nil, nested != nil)
	if err := errors.Join(os.Setenv("STORE_URL", "postgres://shop"), os.Setenv("GLOBAL_URL", "postgres://global")); err != nil { log.Fatal(err) }
	_, bound := global.Client{Caller: answer{"env": answer{}}}.Bind(context.Background(), global.BindInput{})
	fmt.Println(datastore.STORE_URL(), global.GLOBAL_URL(), bound)
}
`)
	for range 2 {
		generateShop(t, app, "shop", "", orders, stores(t)...)
	}
	if IsFile(filepath.Join(app, "holon/datastore/client.go")) {
		t.Fatal("an app that is only bound has a client")
	}
	runs(t, app, orders, "true <nil> 1 paid <nil> [1] <nil> <nil>\ntrue false orders refuse Out of stock. map[sku:tea] true\npet-shop getPet Missing. true\norders sync orders.sync: additional input required: Connect your account. (https://orders.example/connect) true\ntrue true true true true true true true\npostgres://shop postgres://global <nil>", "go", "run", "./server", "call")
	server := Path{Dir: filepath.Join(app, "server")}
	doc := must(ResolveDocument(t.Context(), Source{Server: server}, Options{}))(t)
	if len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "sell" {
		t.Fatalf("contract = %+v, want the tool sell", doc.Schema)
	}
	put(t, app, "server/server.go", "package main\nimport \"example.com/shop/holon/datastore\"\nfunc main() { println(datastore.STORE_URL()) }\n")
	if _, err := ResolveDocument(t.Context(), Source{Server: server}, Options{}); err == nil || !strings.Contains(err.Error(), "STORE_URL is not set") {
		t.Fatalf("a server that does not start = %v, want its output", err)
	}
	t.Run("page without server contract", func(t *testing.T) {
		ui := typeScriptApp(t)
		put(t, ui, "package.json", `{"type":"module","dependencies":{"holon-ui":"^0.0.1"}}`)
		generateShop(t, ui, "shop", "", orders)
		runs(t, ui, orders, "false true", "node", "--input-type=module", "-e", `import * as ui from "#holon-ui"; console.log("connect" in ui, "createApps" in ui);`)
		ok(t, os.Remove(filepath.Join(ui, "node_modules", "holon-sh")))
		put(t, ui, "page.ts", `import { createApps } from "#holon-ui";
export const paid = createApps({ orders: { endpoint: "" } }).orders.attach({ receipt: new File(["paid"], "receipt.txt") });`)
		accepts(t, ui)
		rejectsEachLine(t, ui, "wrong.ts", "", `import { connect } from "#holon-ui"; export const c = connect;`)
	})
}

// generateReports gives app the clients of an app whose functions are tasks, reads and an event source, as reports and as
// its own server.
func generateReports(t *testing.T, app string, target string) {
	t.Helper()
	contract := contractOf(t, functionsPage, functionsEvents)
	c := &preparedConsumer{Name: "shop", server: &preparedSource{}}
	doc := must(NewDocument(&Metadata{Identity: Identity{"example.com/reports", "1.0.0"}, Schema: contract}))(t)
	metadata := &Metadata{Identity: Identity{"example.com/shop", "1.0.0"}, Requires: map[string]string{"reports": doc.Digest}, Schema: contract}
	ok(t, writeSlot(app, target, must(c.clients(target, metadata, map[string]*Document{doc.Digest: doc}))(t)))
}

func TestGoArguments(t *testing.T) {
	t.Parallel()
	app := goApp(t, "example.com/shop")
	line := `"$defs":{"Line":{"type":"object","properties":{"count":{"type":"integer"},"sku":{"type":"string"}},"required":["count","sku"]},"Tree":{"type":"array","items":{"$ref":"#/$defs/Tree"}}}`
	orders := must(NewDocument(&Metadata{Identity: Identity{"example.com/orders", "1.0.0"}, Schema: &Contract{
		Tools: []Tool{{
			Name:   "place",
			Input:  json.RawMessage(`{"type":"object","properties":{"customer":{"type":"string"},"gifts":{"type":"array","items":{"anyOf":[{"$ref":"#/$defs/Line"},{"type":"null"}]}},"lines":{"type":"array","items":{"$ref":"#/$defs/Line"}},"note":{"type":"string"},"tree":{"$ref":"#/$defs/Tree"}},"required":["customer","lines"],` + line + `}`),
			Output: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`),
		}},
		Events: []Event{{Name: "shipped", Input: json.RawMessage(`{"type":"object","properties":{"store":{"type":"string"}},"required":["store"]}`), Payload: json.RawMessage(`{}`)}},
	}}))(t)
	metadata := &Metadata{Identity: Identity{"example.com/shop", "1.0.0"}, Requires: map[string]string{"orders": orders.Digest}}
	ok(t, writeSlot(app, TargetGo, must((&preparedConsumer{Name: "shop"}).clients(TargetGo, metadata, map[string]*Document{orders.Digest: orders}))(t)))
	put(t, app, "shop.go", `package shop
import (
	"context"
	holon "github.com/holon-sh/sdk-go"
	"example.com/shop/holon/orders"
)
type settings struct { Region string `+"`json:\"region\"`"+` }
var _ = settings{}
func Declare(app *holon.App) {
	app.Fn.Write("buy", "Buy a mug.", func(ctx context.Context, _ struct{}) (orders.PlaceOutput, error) {
		placed, err := orders.Client{}.Place(ctx, orders.PlaceInput{Customer: "", Lines: []orders.InputLine{{0, "mug"}, {Count: 1, Sku: "lid"}}})
		if err != nil { return orders.PlaceOutput{}, err }
		return placed, nil
	})
}
`)
	accepts(t, app)
	for _, tc := range []struct {
		file, imports string
		uses, missing []string
	}{
		{"cmd/buy/main.go", `package main
import ("context"; holon "github.com/holon-sh/sdk-go"; "example.com/shop/holon/orders")
var ctx, client = context.Background(), orders.Client{}
func main() { holon.NewApp(holon.AppConfig{}).Fn.Write("buy", "Buy a mug.", func(context.Context, struct{}) (string, error) {
`, []string{
			`client.Place(ctx, orders.PlaceInput{Lines: nil})`,
			`_ = &orders.PlaceInput{Customer: "a", Lines: []orders.InputLine{{Sku: "mug"}}}`,
			`_ = orders.PlaceInput{Customer: "a", Lines: nil, Gifts: &[]*orders.InputLine{{Count: 1}}}`,
			`client.ShippedNow(ctx, orders.ShippedInput{})`,
			`return "", nil }) }`,
		}, []string{"Customer", "Count", "Sku", "Store"}},
		{"shop_test.go", "package shop_test\nimport \"example.com/shop/holon/orders\"\n", []string{`var _ = orders.PlaceInput{Customer: "a"}`}, []string{"Lines"}},
	} {
		put(t, app, tc.file, tc.imports+strings.Join(tc.uses, "\n")+"\n")
		output, err := check(t, app)
		if err == nil {
			t.Fatalf("accepted %s", tc.file)
		}
		first := strings.Count(tc.imports, "\n") + 1
		for i, name := range tc.missing {
			if !regexp.MustCompile(fmt.Sprintf(`(?m)^%s:%d:\d+: missing argument %s, which orders requires$`, regexp.QuoteMeta(tc.file), first+i, name)).MatchString(output) {
				t.Errorf("accepted %s\n%s", tc.uses[i], output)
			}
		}
		if got := strings.Count(output, "missing argument"); got != len(tc.missing) {
			t.Errorf("%s has %d missing arguments, want %d\n%s", tc.file, got, len(tc.missing), output)
		}
		ok(t, os.Remove(filepath.Join(app, tc.file)))
	}
}

func TestTypeScriptFunctions(t *testing.T) {
	t.Parallel()
	app := typeScriptApp(t)
	put(t, app, "package.json", `{"type":"module","dependencies":{"holon-sh":"^0.0.1","holon-ui":"^0.0.1"},"imports":{"#holon-sh":"./generated/holon-sh/index.mjs","#holon-ui":"./generated/holon-ui/index.mjs"}}`)
	generateReports(t, app, TargetTS)
	generateReports(t, app, TargetUI)
	put(t, app, "main.ts", `import { apps } from "#holon-sh";
import { connect } from "#holon-ui";
import type { Task } from "holon-sh/runtime";
const { signal } = new AbortController();
const run: Task<{ url: string }> = await apps.reports.export_orders.start({ store: "sf" });
const { url }: { url: string } = await run.result({ signal });
const state = await apps.withSubject().reports.export_orders.task(run.id).status();
console.log(url, state.status === "completed" ? state.value.url : state.status === "working" ? state.message?.trim() : state.status);
const summary: string = await (await apps.reports.summary.start()).result();
for await (const ids of apps.reports.orders.watch({ store: "sf" }, { signal })) console.log(ids.map(id => id.trim()), summary);
const since = await apps.reports.order_placed.now({ store: "sf" });
for await (const { data, cursor } of apps.reports.order_placed.subscribe({ store: "sf" }, { since, signal })) console.log(data.sku.trim(), cursor);
await apps.reports.pack({ id: "1" });
const packSince = await apps.reports.pack.now();
for await (const ev of apps.reports.pack.subscribe({ since: packSince, signal })) console.log(ev.cursor);
await run.cancel();
const { app, view } = await connect();
if (!view) console.log((await (await app.export_orders.start({ store: "sf" })).result()).url);
`)
	accepts(t, app)
	output := rejectsEachLine(t, app, "wrong.ts", "import { apps } from \"#holon-sh\";\nimport { connect } from \"#holon-ui\";\n",
		`apps.reports.export_orders.start({ shop: "sf" });`,
		`apps.reports.pack.watch({ id: "1" });`, `apps.reports.export_orders.watch({ store: "sf" });`,
		`(await apps.reports.export_orders.task("1").status()).value.url;`, `(await (await apps.reports.export_orders.start({ store: "sf" })).result()).total;`,
		`apps.reports.orders.now({ store: "sf" });`, `apps.reports.order_placed.subscribe({ store: "sf" }, {});`,
		`apps.shop.export_orders.start({ store: "sf" });`,
		`apps.reports.export_order({ store: "sf" });`, `apps.shop.export_order;`,
		`(await connect()).app.export_order;`,
	)
	says(t, output,
		`Property 'export_order' does not exist on type 'Reports'. Did you mean 'export_orders'?`,
		`Property 'export_order' does not exist on type 'Shop'. Did you mean 'export_orders'?`,
		`Property 'export_order' does not exist on type 'AppClient<Shop> | HostClient<Shop>'.`,
	)
}

func TestCallerHasNoClientOfItsOwn(t *testing.T) {
	t.Parallel()
	app := pythonApp(t)
	put(t, app, "server.py", "from holon.apps import apps\napp = object()\nasync def total() -> str:\n    return (await apps.orders.lookup(id='1'))['name']\n")
	// It may even be named like an app that it calls.
	c := must(AppConsumer("orders", app, true))(t)
	c.Sources = []Source{{Alias: "orders", Server: must(NewDocument(ordersMetadata()))(t)}}
	ok(t, Generate(t.Context(), []Consumer{*c}, Options{}))
	if index := read(t, app, "holon/apps/__init__.py"); !strings.Contains(index, "self.orders = Apps.orders(link, ") {
		t.Fatalf("the clients of a project that serves nothing: %s", index)
	}
}

func TestTypeScriptPageOfAnAppNamedWithADigit(t *testing.T) {
	t.Parallel()
	app := typeScriptApp(t)
	put(t, app, "package.json", `{"type":"module","dependencies":{"holon-ui":"^0.0.1"},"imports":{"#holon-ui":"./generated/holon-ui/index.mjs"}}`)
	metadata := &Metadata{Identity: Identity{"example.com/3d-viewer", "1.0.0"}, Schema: contractOf(t, functionsPage, functionsEvents)}
	ok(t, writeSlot(app, TargetUI, must((&preparedConsumer{}).clients(TargetUI, metadata, nil))(t)))
	put(t, app, "main.ts", "import { connect } from \"#holon-ui\";\nconsole.log((await connect()).app.export_orders);\n")
	accepts(t, app)
}

func TestPythonFunctions(t *testing.T) {
	t.Parallel()
	app := pythonApp(t)
	put(t, app, "pyproject.toml", read(t, app, "pyproject.toml")+"\n[tool.mypy]\nstrict = true\n")
	generateReports(t, app, TargetPy)
	put(t, app, "main.py", `import functools
from collections.abc import Awaitable, Callable
import anyio
from holon.app import Completed, Task, Working
from holon.apps import CallError, Outputs, apps
ERROR_TYPE: type[Exception] = CallError
def bridged() -> tuple[str, str]:
    summary: str = anyio.from_thread.run(apps.with_subject().reports.summary)
    export = anyio.from_thread.run(functools.partial(apps.with_subject().reports.export_orders, store="sf"))
    return summary, export["url"]
async def main() -> None:
    held: str = (await apps.reports.export_orders(store="sf"))["url"]
    call: Callable[..., Awaitable[Outputs.reports.export_orders]] = apps.reports.export_orders
    export_sf = functools.partial(apps.reports.export_orders, store="sf")
    print((await export_sf())["url"].strip(), call, bridged)
    run: Task[Outputs.reports.export_orders] = await apps.reports.export_orders.start(store="sf")
    match await apps.with_subject().reports.export_orders.task(run.id).status():
        case Completed(value=export):
            print(export["url"].strip(), held)
        case Working(message=message):
            print(message)
    print((await run.result())["url"].strip(), await (await apps.reports.summary.start()).result())
    await run.cancel()
    async for orders in apps.reports.orders.watch(store="sf"):
        print([order.strip() for order in orders])
    since: str = await apps.reports.order_placed.now(store="sf")
    async for event in apps.reports.order_placed.subscribe(store="sf", since=since):
        print(event.data["sku"].strip(), event.cursor)
    async for event in apps.reports.order_placed.subscribe(since, store="sf"):
        print(event.data["sku"].strip(), event.cursor)
    await apps.reports.pack(id="1")
    pack_since: str = await apps.reports.pack.now()
    async for pack_event in apps.reports.pack.subscribe(pack_since):
        print(pack_event.cursor)
    print(apps.reports.export_orders.prepare(store="sf"), apps.shop.export_orders.prepare(store="sf"))
`)
	accepts(t, app)
	output := rejectsEachLine(t, app, "wrong.py", "import functools\nfrom holon.apps import apps\nasync def wrong() -> None:\n",
		`    apps.reports.export_orders(store="sf")`, `    apps.reports.orders(store="sf")`,
		`    await apps.reports.export_orders.start(shop="sf")`,
		`    apps.reports.pack.watch(id="1")`, `    apps.reports.export_orders.watch(store="sf")`,
		`    (await (await apps.reports.export_orders.start(store="sf")).result())["total"]`,
		`    await apps.reports.orders.now(store="sf")`, `    apps.reports.order_placed.subscribe(store="sf")`,
		`    await apps.shop.export_orders.start(store="sf")`,
		`    await apps.reports.export_orders(store=1)`, `    await apps.reports.orders()`,
		`    functools.partial(apps.reports.export_orders, store=1)`, `    functools.partial(apps.shop.export_orders, store="sf")`,
	)
	says(t, output,
		`Argument "store" to "export_orders" of "Reports" has incompatible type "int"; expected "str"`,
		`Missing named argument "store" for "orders" of "Reports"`,
		`Unexpected keyword argument "shop" for "start" of "Reports_export_orders"`,
		`"Reports_export_orders" has no attribute "watch"`, `"Reports_pack" has no attribute "watch"`,
		`"Reports_orders" has no attribute "now"`, `"Shop_export_orders" has no attribute "start"`,
		`"Shop_export_orders" not callable`,
	)
}

func TestGoFunctions(t *testing.T) {
	t.Parallel()
	app := goApp(t, "example.com/shop")
	generateReports(t, app, TargetGo)
	eventOnly := must(NewDocument(&Metadata{Identity: Identity{"example.com/events", "1.0.0"}, Schema: eventsContract}))(t)
	namedLikePackages := must(NewDocument(&Metadata{Identity: Identity{"example.com/sizes", "1.0.0"}, Schema: &Contract{Tools: []Tool{{
		Name: "sizes", Input: json.RawMessage(`{"type":"object"}`), Returns: "value",
		Output: json.RawMessage(`{"type":"object","properties":{"result":{"type":"object","properties":{"files.total":{"type":"integer"},"json.total":{"type":"integer"}}}},"required":["result"]}`),
	}, {
		Name: "now", Input: json.RawMessage(`{"type":"object"}`), Returns: "value",
		Output: json.RawMessage(`{"type":"object","properties":{"result":{"type":"string","format":"date-time"}},"required":["result"]}`),
	}}}}))(t)
	extra := &preparedConsumer{Name: "shop"}
	extraMeta := &Metadata{Identity: Identity{"example.com/shop", "1.0.0"}, Requires: map[string]string{"eventsonly": eventOnly.Digest, "sizes": namedLikePackages.Digest}}
	for name, content := range must(extra.clients(TargetGo, extraMeta, map[string]*Document{eventOnly.Digest: eventOnly, namedLikePackages.Digest: namedLikePackages}))(t) {
		put(t, app, filepath.Join("holon", name), string(content))
	}
	put(t, app, "main.go", `package main
import (
	"context"; "fmt"; "log"
	holon "github.com/holon-sh/sdk-go"
	"example.com/shop/holon/eventsonly"
	"example.com/shop/holon/reports"
)
func run(ctx context.Context) error {
	rep, err := reports.Connect(ctx)
	if err != nil { return err }
	started, err := rep.StartExportOrders(ctx, reports.ExportOrdersInput{Store: "sf"})
	if err != nil { return err }
	export, err := started.Result(ctx)
	state, err := rep.ExportOrdersTask(started.ID()).Status(ctx)
	fmt.Println(export.URL, state.Status == holon.TaskWorking, err, started.Cancel(ctx))
	for orders, err := range rep.WatchOrders(ctx, reports.OrdersInput{Store: "sf"}) {
		var ids []string = orders
		fmt.Println(ids, err)
	}
	if err := rep.Pack(ctx, reports.PackInput{ID: "1"}); err != nil { return err }
	packSince, err := rep.PackNow(ctx, reports.PackEventInput{})
	if err != nil { return err }
	for ev, err := range rep.SubscribePack(ctx, reports.PackEventInput{}, packSince) {
		var row reports.PackEventOutput = ev.Data
		fmt.Println(row.ID, ev.Cursor, err)
	}
	summary, err := rep.Summary(ctx, reports.SummaryInput{})
	var _ string = summary
	fmt.Println(summary, err)
	since, err := rep.OrderPlacedNow(ctx, reports.OrderPlacedInput{Store: "sf"})
	if err != nil { return err }
	for event, err := range rep.SubscribeOrderPlaced(ctx, reports.OrderPlacedInput{Store: "sf"}, since) {
		var row reports.OrderPlacedOutput = event.Data
		fmt.Println(row.Sku, event.Cursor, err)
	}
	ec, err := eventsonly.Connect(ctx)
	if err != nil { return err }
	cur, err := ec.OrderPlacedNow(ctx, eventsonly.OrderPlacedInput{Store: "sf"})
	fmt.Println(cur, err)
	return nil
}
func main() { log.Fatal(run(context.Background())) }
`)
	vet := exec.CommandContext(t.Context(), "go", "vet", "./...")
	vet.Dir = app
	if output, err := vet.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	t.Run("normalizes empty collections on tasks and events", func(t *testing.T) {
		tagsInput := json.RawMessage(`{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string"}},"next":{"$ref":"#"}},"required":["tags"]}`)
		countOutput := json.RawMessage(`{"type":"object","properties":{"count":{"type":"integer"}},"required":["count"]}`)
		rowPayload := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"},"tags":{"type":"array","items":{"type":"string"}}},"required":["id","tags"]}`)
		caps := &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}
		caps.AddExtension("io.modelcontextprotocol/tasks", map[string]any{})
		caps.AddExtension("io.modelcontextprotocol/events", nil)
		server := mcp.NewServer(&mcp.Implementation{Name: "example.com/norm", Version: "1.0.0"}, &mcp.ServerOptions{Capabilities: caps})
		type taskResult struct {
			mcp.ResultBase
			ResultType    string              `json:"resultType"`
			TaskID        string              `json:"taskId"`
			Status        string              `json:"status"`
			CreatedAt     string              `json:"createdAt"`
			LastUpdatedAt string              `json:"lastUpdatedAt"`
			TTLMs         *int64              `json:"ttlMs"`
			Result        *mcp.CallToolResult `json:"result,omitempty"`
		}
		var seen []string
		server.AddTool(&mcp.Tool{Name: "export", InputSchema: tagsInput, OutputSchema: countOutput}, func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			seen = append(seen, "task:"+string(r.Params.Arguments))
			return &mcp.CallToolResult{}, nil
		})
		server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				res, err := next(ctx, method, req)
				if asked, ok := req.(*mcp.ListToolsRequest); ok && (asked.ClientCapabilities().Extensions["io.modelcontextprotocol/tasks"] == nil || asked.ClientCapabilities().Elicitation == nil) {
					return &mcp.ListToolsResult{Tools: []*mcp.Tool{{Name: "export", InputSchema: tagsInput, OutputSchema: tagsInput}}}, nil
				}
				if err == nil && method == "tools/call" {
					return &taskResult{ResultType: "task", TaskID: "export:1:raw", Status: "working", CreatedAt: "2026-01-01T00:00:00Z", LastUpdatedAt: "2026-01-01T00:00:00Z"}, nil
				}
				return res, err
			}
		})
		type getTaskParams struct {
			mcp.ParamsBase
			TaskID string `json:"taskId"`
		}
		ok(t, mcp.AddReceivingCustomMethod(server, "tasks/get", func(_ context.Context, _ *mcp.ServerSession, p *getTaskParams) (*taskResult, error) {
			return &taskResult{ResultType: "complete", TaskID: p.TaskID, Status: "completed", CreatedAt: "2026-01-01T00:00:00Z", LastUpdatedAt: "2026-01-01T00:00:00Z", Result: &mcp.CallToolResult{StructuredContent: map[string]int{"count": 0}}}, nil
		}))
		ok(t, mcp.AddReceivingCustomMethod(server, "events/list", func(context.Context, *mcp.ServerSession, *listEventsParams) (*listEventsResult, error) {
			return &listEventsResult{Events: []Event{{Name: "order_placed", Input: tagsInput, Payload: rowPayload}}}, nil
		}))
		ok(t, mcp.AddReceivingCustomMethod(server, "events/poll", func(_ context.Context, _ *mcp.ServerSession, p *pollParams) (*pollResult, error) {
			if p.Cursor == nil {
				seen = append(seen, "now:"+string(p.Arguments))
				return &pollResult{ResultType: "complete", Events: []pollOccurrence{}, Cursor: "c0", NextPollMs: 1000}, nil
			}
			seen = append(seen, "sub:"+string(p.Arguments))
			return &pollResult{ResultType: "complete", Events: []pollOccurrence{{EventID: "e1", Name: p.Name, Timestamp: "2026-01-01T00:00:00Z", Data: json.RawMessage(`{"id":"e1","tags":[]}`)}}, Cursor: "e1", NextPollMs: 1000}, nil
		}))
		served := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
		t.Cleanup(served.Close)

		normApp := goApp(t, "example.com/norm")
		ok(t, Generate(t.Context(), []Consumer{{Name: "norm", Dir: normApp, Targets: []string{TargetGo}, Sources: []Source{{Alias: "orders", Server: Endpoint(served.URL)}}}}, Options{}))
		put(t, normApp, "main.go", `package main
import (
	"context"; "fmt"; "log"
	"example.com/norm/holon/orders"
)
func main() {
	ctx := context.Background()
	var c orders.Client
	started, err := c.StartExport(ctx, orders.ExportInput{})
	if err != nil { log.Fatal(err) }
	res, err := started.Result(ctx)
	if err != nil { log.Fatal(err) }
	since, err := c.OrderPlacedNow(ctx, orders.OrderPlacedInput{})
	if err != nil { log.Fatal(err) }
	for ev, err := range c.SubscribeOrderPlaced(ctx, orders.OrderPlacedInput{}, since) {
		if err != nil { log.Fatal(err) }
		fmt.Println(res.Count, ev.ID, len(ev.Data.Tags))
		break
	}
	var cyclicTask orders.ExportInput
	cyclicTask.Next = &cyclicTask
	if _, err := c.StartExport(ctx, cyclicTask); err == nil { log.Fatal("expected cycle error on task start") }
	var cyclicEvent orders.OrderPlacedInput
	cyclicEvent.Next = &cyclicEvent
	if _, err := c.OrderPlacedNow(ctx, cyclicEvent); err == nil { log.Fatal("expected cycle error on event now") }
	var subErr error
	for _, err := range c.SubscribeOrderPlaced(ctx, cyclicEvent, since) {
		subErr = err
		break
	}
	if subErr == nil { log.Fatal("expected cycle error on event subscribe") }
}
`)
		runs(t, normApp, served.URL, "0 e1 0", "go", "run", ".")
		want := `task:{"tags":[]}|now:{"tags":[]}|sub:{"tags":[]}`
		if got := strings.Join(seen, "|"); got != want {
			t.Fatalf("wire arguments = %s, want %s", got, want)
		}
	})
}

func TestTypeScriptSignaturesFollowDependencies(t *testing.T) {
	t.Parallel()
	app, orders := typeScriptApp(t), t.TempDir()
	ok(t, os.Remove(filepath.Join(app, "node_modules", "holon-sh")))
	put(t, app, "package.json", `{"type":"module","imports":{"#holon-sh":"./generated/holon-sh/index.mjs"},"dependencies":{"holon-sh":"^0.0.1","@modelcontextprotocol/server":"^2.6.0"}}`)
	put(t, app, "server.ts", `import type { Outputs } from "#holon-sh";
import { App } from "holon-sh";
export type Order = Outputs["orders"]["get"];
export default new App();
`)
	put(t, app, "node_modules/holon-sh/package.json", `{"name":"holon-sh","type":"module","exports":{".":"./index.mjs","./signatures":"./signatures.mjs"}}`)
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
	put(t, app, "node_modules/holon-sh/index.mjs", `import { createMcpHandler, McpServer } from "@modelcontextprotocol/server";
export class App {
  constructor() {
    return createMcpHandler(() => {
      const server = new McpServer({ name: "example.com/checkout", version: "1.0.0", description: "Checkout" });
      for (const [name, signature] of Object.entries(globalThis[Symbol.for("holon.signatures")].files["server.ts"])) server.registerTool(name, signature, () => ({ content: [] }));
      return server;
    });
  }
}
`)
	generate := func(field string) error {
		committedContract(t, orders, &Metadata{Identity: Identity{"example.com/orders", "1.0.0"}, Schema: &Contract{Tools: []Tool{{
			Name: "get", Input: json.RawMessage(`{"type":"object"}`), Output: json.RawMessage(`{"type":"object","properties":{"` + field + `":{"type":"number"}}}`),
		}}}})
		return Generate(t.Context(), []Consumer{{
			Name: "checkout", Dir: app, Server: Path{Dir: app}, Targets: []string{TargetTS}, Descriptor: must(declares(""))(t), Sources: []Source{{Alias: "orders", Server: Path{Dir: orders}}},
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

	// An app that cannot be read still gets the clients it calls, which its own code may need to be read at all.
	if err := stale("total"); err == nil || !strings.Contains(generated(), "total") || strings.Contains(generated(), "inspect_total") {
		t.Fatalf("generation with a stale contract = %v, clients = %s", err, generated())
	}
	ok(t, generate("total"))
	if first := generated(); !strings.Contains(first, "inspect_total") {
		t.Fatalf("first generation = %s", first)
	}

	ok(t, generate("cents"))
	if after := generated(); !strings.Contains(after, "inspect_cents") {
		t.Fatalf("generation after the dependency changed = %s", after)
	}
}

func TestPythonServerFollowsDependencies(t *testing.T) {
	t.Parallel()
	app, orders := pythonApp(t), t.TempDir()
	put(t, app, "server.py", `from mcp.server import MCPServer
from holon.apps.orders import Outputs
server = MCPServer("example.com/checkout", version="1.0.0", description="Checkout")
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
	sdk := must(filepath.Glob(filepath.Join(app, ".venv/lib/*/site-packages/holon/_client.py")))(t)
	put(t, app, "holon/_client.py", strings.Replace(read(t, "", sdk[0]), "def with_subject", "def act_as", 1))
	accepts(t, app)
}

// An app says what it requires before it has clients for that, or while it has only those of what it required before.
func TestDeclarationsDoNotNeedClients(t *testing.T) {
	t.Parallel()
	const declared = `{"requires":{"orders":{}},"bindings":["data-store"]}`
	contracts := t.TempDir()
	committedContract(t, filepath.Join(contracts, "orders"), ordersMetadata())
	committedContract(t, filepath.Join(contracts, "data-store"), store(t, "data-store", `{"$ref":"#/$defs/Env"}`).Server.(*Document).Metadata)
	siblings := map[string]Path{"orders": {Dir: filepath.Join(contracts, "orders")}, "data-store": {Dir: filepath.Join(contracts, "data-store")}}
	options := Options{Workspace: func(string) (map[string]Path, AppContract, func()) { return siblings, nil, func() {} }}
	for _, tc := range []struct {
		name, app, entry, client, stale string
		source                          string
	}{
		{name: "Python", app: pythonApp(t), entry: "server.py", client: "holon/apps/__init__.py", stale: "# " + header + "\napps = None\n", source: `from holon.app import App
from holon.apps import Inputs, Outputs, apps, data_store
from holon.apps.orders import TOOLS, Outputs as Orders
from mcp.server import MCPServer
from mcp.server.extension import Extension
class Declared(Extension):
    identifier = "sh.holon/app"
    def settings(self):
        return ` + declared + `
CALL = apps.orders.lookup.prepare(id=data_store.STORE_URL)
CONTRACTS = {tool["name"]: tool for tool in TOOLS}
reader = App("example.com/reader", version="1.0.0", description="Reads orders.")
@reader.fn.read
async def total(order: Inputs.orders.lookup) -> list[Outputs.orders.lookup]:
    """Read totals."""
    return [await apps.orders.lookup(**order)]
server = MCPServer("example.com/shop", version="1.2.0", description="Shop", extensions=[Declared()])
@server.tool()
async def read(id: str) -> Orders.lookup:
    return await apps.orders.lookup(id=id)
`},
		{name: "TypeScript", app: typeScriptApp(t), entry: "server.ts", client: "generated/holon-sh/index.mjs", stale: "// " + header + "\nexport const apps = undefined;\n", source: `import { App } from "holon-sh";
import { apps, "data-store" as store, CallError, type Outputs } from "#holon-sh";
import { tools } from "./generated/holon-sh/tools/orders/index.mjs";
import * as orders from "./generated/holon-sh/tools/orders/index.mjs";
export const contracts = new Map([...tools, ...orders.tools].map(tool => [tool.name, tool]));
export class Unpaid extends CallError {}
export const call = apps.orders.lookup.prepare({ id: store.STORE_URL });
const app = new App({ name: "example.com/shop", version: "1.2.0", description: "Shop", capabilities: { extensions: { "sh.holon/app": ` + declared + ` } } });
export default app;
/** Reads an order. */
export const read = app.fn.read(async ({ id }: { id: string }): Promise<Outputs["orders"]["lookup"]> => apps.orders.lookup({ id }));
/** Orders that changed. */
export const changed = app.event({ now: async () => "0", poll: async (since: string | null): Promise<Outputs["orders"]["changes"]> => apps.orders.changes({ since }) });
` + strings.Repeat("app.fn.read(async () => \"\");\n", 1000)},
		{name: "Go", app: goApp(t, "example.com/shop"), entry: "server.go", client: "holon/orders/client.go", stale: "// " + header + "\npackage orders\n", source: `package main
import (
	"context"; "log"
	holon "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"example.com/shop/holon/datastore"; "example.com/shop/holon/orders"
)
type AppConfig struct { Requires map[string]struct{}; Bindings []string }
var config = AppConfig{Requires: map[string]struct{}{"orders": {}}, Bindings: []string{"data-store"}}
func total(ctx context.Context, _ *mcp.CallToolRequest, in orders.LookupInput) (*mcp.CallToolResult, any, error) {
	order, err := orders.Client{}.Lookup(ctx, orders.LookupInput{ID: datastore.STORE_URL()})
	return nil, order, err
}
func main() {
	capabilities := &mcp.ServerCapabilities{}
	capabilities.AddExtension("sh.holon/app", map[string]any{"requires": config.Requires, "bindings": config.Bindings})
	server := mcp.NewServer(&mcp.Implementation{Name: "example.com/shop", Version: "1.2.0", Description: "Shop"}, &mcp.ServerOptions{Capabilities: capabilities})
	mcp.AddTool(server, &mcp.Tool{Name: "total"}, total)
	log.Fatal(holon.Serve(context.Background(), server))
}
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			put(t, tc.app, tc.entry, tc.source)
			if tc.name == "TypeScript" {
				put(t, tc.app, "package.json", `{"type":"module","imports":{"#holon-sh":"./generated/holon-sh/index.mjs"},"dependencies":{"holon-sh":"^0.0.1"}}`)
			}
			want := must(declares(declared))(t)
			for _, clients := range []string{"no clients", "stale clients"} {
				if got, err := Descriptor(t.Context(), tc.app, options); err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("with %s: %+v, %v", clients, got, err)
				}
				put(t, tc.app, tc.client, tc.stale)
			}
		})
	}
}

// Go can't compile an app before its clients exist, and an import says neither an app's dashes nor its URL or version.
func TestGoClientsComeFromConstantsOrSources(t *testing.T) {
	t.Parallel()
	app, orders := goApp(t, "example.com/shop"), ordersServer(t)
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"server":{"name":"example.com/billing","version":"1.2.0","description":"Billing","remotes":[{"type":"streamable-http","url":%q}]}}`, orders)
	}))
	t.Cleanup(registry.Close)
	put(t, app, "server.go", `package main
import (
	"context"; "log"
	holon "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"example.com/shop/config"; "example.com/shop/holon/billing"; "example.com/shop/holon/huggingface"; "example.com/shop/holon/incidentio"
)
var _, _, _ = billing.Client{}.GetOrder, huggingface.Client{}.GetOrder, incidentio.Client{}.Lookup
func main() {
	capabilities := &mcp.ServerCapabilities{}
	capabilities.AddExtension("sh.holon/app", map[string]any{"requires": config.Shop.Requires})
	log.Fatal(holon.Serve(context.Background(), mcp.NewServer(&mcp.Implementation{Name: "example.com/shop", Version: "1.2.0", Description: "Shop"}, &mcp.ServerOptions{Capabilities: capabilities})))
}
`)
	want := map[string]mcpregistry.Requirement{
		"billing":      {RegistryRef: protocol.RegistryRef{Name: "example.com/billing", Version: "1.2.0", Registry: registry.URL}},
		"hugging-face": {URL: orders}, "incident-io": {},
	}
	requires := fmt.Sprintf(`map[string]Requirement{"billing": {Name: "example.com/billing", Version: "1.2.0", Registry: %q}, hub: {URL: "http://" + host}, "incident-io": {}}`, registry.URL)
	computed := "var Shop = AppConfig{Requires: requires()}\nfunc requires() map[string]Requirement { return " + requires + " }"
	for _, tc := range []struct {
		name, config, refused string
		sources               []Source
	}{
		{name: "constants", config: "var Shop = AppConfig{Requires: " + requires + "}"},
		{name: "a computed URL", config: "var Shop = AppConfig{Requires: " + strings.Replace(requires, `"http://" + host`, "url()", 1) + "}\nfunc url() string { return host }", refused: "hugging-face: MCP URL must be"},
		{name: "computed", config: computed, refused: "billing is not in Requires or Bindings"},
		{name: "computed, with sources", config: computed, sources: []Source{
			{Alias: "billing", Server: Endpoint(orders)}, {Alias: "hugging-face", Server: Endpoint(orders)}, {Alias: "incident-io", Server: Installed("incident-io")},
		}},
	} {
		put(t, app, "config/config.go", fmt.Sprintf(`package config
const hub, host = "hugging-face", %q
type (
	Requirement struct {
		URL string "json:\"url,omitempty\""
		Name string "json:\"name,omitempty\""
		Version string "json:\"version,omitempty\""
		Registry string "json:\"registry,omitempty\""
	}
	AppConfig struct { Requires map[string]Requirement }
)
%s
`, strings.TrimPrefix(orders, "http://"), tc.config))
		got, err := Descriptor(t.Context(), app, Options{Sources: tc.sources, AppContract: func(_ context.Context, name string) (*Document, error) {
			if name != "incident-io" {
				return nil, fmt.Errorf("%s is not installed", name)
			}
			return NewDocument(ordersMetadata())
		}})
		if tc.refused != "" {
			if err == nil || !strings.Contains(err.Error(), tc.refused) {
				t.Errorf("%s: %v, want %s", tc.name, err, tc.refused)
			}
		} else if err != nil || !reflect.DeepEqual(got.Requires, want) {
			t.Errorf("%s: %+v, %v", tc.name, got, err)
		}
	}
}

// Where Run starts the servers, this machine needs no Go to tell whose clients a Go app is built with.
func TestGoAppIsReadElsewhereWithTheContractsItsCodeNames(t *testing.T) {
	t.Setenv("PATH", "")
	root := t.TempDir()
	calls := func(imports, config string) string {
		return "package main\nimport (" + imports + ")\ntype AppConfig struct { Requires map[string]struct{}; Bindings []string }\nvar _ = AppConfig{" + config + "}\nfunc main() {}\n"
	}
	testfiles.Write(t, root, map[string]string{
		"shop/go.mod": "module example.com/shop\n", "gateway/go.mod": "module example.com/gateway\n", "data-store/server.py": "",
		"shop/cmd/shop/main.go": calls(`"example.com/shop/stock"; "example.com/shop/holon/gateway"`, `Requires: map[string]struct{}{"gateway": {}}, Bindings: []string{"data-store"}`),
		"shop/stock/stock.go":   "package stock\nimport \"example.com/shop/holon/datastore\"\nvar _ = datastore.STORE_URL\n",
		"gateway/server.go":     calls(`"example.com/gateway/holon/datastore"`, `Requires: map[string]struct{}{"data-store": {}}`),
	})
	siblings := map[string]Path{"shop": {Dir: filepath.Join(root, "shop/cmd/shop/main.go")}, "gateway": {Dir: filepath.Join(root, "gateway")}, "data-store": {Dir: filepath.Join(root, "data-store")}}
	var mu sync.Mutex
	var started []string
	options := Options{
		Workspace: func(string) (map[string]Path, AppContract, func()) { return siblings, nil, func() {} },
		Run: func(_ context.Context, source string, clients []Source, methods []string) (*Served, error) {
			name, _ := filepath.Rel(root, source)
			start := fmt.Sprintf("%s lists %d", name, len(methods))
			for _, client := range clients {
				start += " with " + client.Alias + "'s " + client.Server.(*Document).Schema.Tools[0].Name
			}
			mu.Lock()
			defer mu.Unlock()
			started = append(started, start)
			answer := listing(lookupTool)
			answer.ServerInfo = json.RawMessage(`{"name":"example.com/app","version":"1.0.0","description":"App"}`)
			return &answer, nil
		},
	}
	must(Descriptor(t.Context(), siblings["shop"].Dir, options))(t)
	slices.Sort(started)
	if want := []string{
		"data-store lists 3", "data-store lists 3", "gateway lists 3 with data-store's lookup",
		"shop/cmd/shop/main.go lists 0 with gateway's lookup with data-store's lookup",
	}; !slices.Equal(started, want) {
		t.Errorf("started %q, want %q", started, want)
	}
	put(t, root, "gateway/server.go", calls(`"example.com/gateway/holon/shop"`, `Requires: map[string]struct{}{"shop": {}}`))
	if _, err := Descriptor(t.Context(), siblings["shop"].Dir, options); err == nil || !strings.Contains(err.Error(), "contract dependency cycle") {
		t.Errorf("Descriptor of an app that calls one that calls it = %v", err)
	}
}

func TestOnlyHolonDevManagesClients(t *testing.T) {
	app := Consumer{Dir: t.TempDir()}
	for _, tc := range []struct {
		acquire func() (func(), error)
		managed bool
		want    string
	}{
		{func() (func(), error) { return acquireLocks([]Consumer{app}, ".lock") }, false, "another holon command"},
		{func() (func(), error) { return AcquireLocks([]Consumer{app}) }, true, "holon dev"},
	} {
		release, err := tc.acquire()
		ok(t, err)
		if Managed(app) != tc.managed {
			t.Errorf("Managed = %v, want %v", !tc.managed, tc.managed)
		}
		if err := Generate(t.Context(), []Consumer{app}, Options{}); err == nil || strings.Contains(err.Error(), "holon dev") != tc.managed || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Generate under lock = %v, want %q (dev=%v)", err, tc.want, tc.managed)
		}
		release()
	}
}

func TestGenerateGoesOnPastAFailedApp(t *testing.T) {
	t.Parallel()
	stock, broken, shop, till := Endpoint(ordersServer(t)), pythonApp(t), t.TempDir(), t.TempDir()
	put(t, broken, "server.py", "import os\nos.environ['DATABASE_URL']\n")
	for _, app := range []string{shop, till} {
		put(t, app, "go.mod", "module example.com/app\n")
		put(t, app, "server.go", "package main\n\nfunc main() { panic(\"no app calls this one, so nothing runs it\") }\n")
	}
	calls := func(name, dir, target string, requires Server) Consumer {
		return Consumer{Name: name, Dir: dir, Server: Path{Dir: dir}, Targets: []string{target}, Sources: []Source{{Alias: "requires", Server: requires}}}
	}
	uninstalled, astray, nowhere := t.TempDir(), t.TempDir(), t.TempDir()
	put(t, uninstalled, "pyproject.toml", "not TOML")
	var stdout strings.Builder
	err := Generate(t.Context(), []Consumer{
		calls("broken", broken, TargetPy, stock), calls("shop", shop, TargetGo, Path{Dir: broken}),
		{Name: "uninstalled", Dir: uninstalled, Targets: []string{TargetPy}}, {Name: "astray", Dir: astray, Targets: []string{TargetGo}, Sources: []Source{{Alias: "requires", Server: Path{Dir: nowhere}}}},
		calls("till", till, TargetGo, stock),
	}, Options{Stdout: &stdout})
	if stdout.String() != "till: generated go types\n" {
		t.Errorf("Generate printed %q", stdout.String())
	}
	for _, want := range []string{"KeyError: 'DATABASE_URL'", readingHint, "shop: it requires broken, which failed", "uninstalled: ", nowhere} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Generate = %v, want %q", err, want)
		}
	}
	if !IsFile(filepath.Join(broken, "holon/apps/requires/__init__.py")) || !IsFile(filepath.Join(till, "holon/requires/client.go")) || IsFile(filepath.Join(shop, "holon/requires/client.go")) {
		t.Error("want the clients of every app but shop")
	}
}

// A Go app that another one requires is read only for that, after its own turn. What it fails with is still said, and once.
func TestGenerateSaysWhyARequiredGoAppFailed(t *testing.T) {
	t.Parallel()
	stock, booking, desk := Endpoint(ordersServer(t)), goApp(t, "example.com/booking"), t.TempDir()
	put(t, booking, "server.go", "package main\n\nfunc main() { undeclared() }\n")
	put(t, desk, "go.mod", "module example.com/desk\n")
	put(t, desk, "server.go", "package main\n\nfunc main() {}\n")
	calls := func(name, dir string, requires Server) Consumer {
		return Consumer{Name: name, Dir: dir, Server: Path{Dir: dir}, Targets: []string{TargetGo}, Sources: []Source{{Alias: "requires", Server: requires}}}
	}
	first, second := calls("booking", booking, stock), calls("desk", desk, Path{Dir: booking})
	for _, apps := range [][]Consumer{{first, second}, {second, first}} {
		err := Generate(t.Context(), apps, Options{})
		for _, want := range []string{"undefined: undeclared", "desk: it requires booking, which failed"} {
			if err == nil || strings.Count(err.Error(), want) != 1 {
				t.Errorf("Generate with %s first = %v, want %q once", apps[0].Name, err, want)
			}
		}
	}
	if !IsFile(filepath.Join(booking, "holon/requires/client.go")) {
		t.Error("want the clients of booking, which does not compile yet")
	}
	ok(t, Generate(t.Context(), []Consumer{first}, Options{}))
}
