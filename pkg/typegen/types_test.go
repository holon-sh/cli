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
	put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":false,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","allowImportingTsExtensions":true}}`)
	put(t, app, ".gitignore", "node_modules\n")
	ok(t, os.Symlink(must(filepath.Abs("../../tooling/typescript/node_modules"))(t), filepath.Join(app, "node_modules")))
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
	put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":false,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","allowImportingTsExtensions":true,"rootDir":"."},"include":["server.ts","main.ts","page.ts"],"references":[{"path":"./lib"}]}`)
	put(t, app, "hooks/pre-deploy.ts", `import { apps } from "#holon-sh"; import { tag } from "../lib/index.js"; export async function run() { await apps.orders.tools.get_order({ id: tag(1) }); }`)
	accepts(t, app)
	rejectsEachLine(t, app, "hooks/pre-deploy.ts", "import { apps } from \"#holon-sh\";\n", `export const bad = () => apps.orders.tools.get_order({ order: "1" });`)
	ok(t, os.RemoveAll(filepath.Join(app, "hooks")))
	ok(t, os.RemoveAll(filepath.Join(app, "lib")))
	put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":false,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","allowImportingTsExtensions":true}}`)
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
	t.Run("cli-only typescript package", func(t *testing.T) {
		root := t.TempDir()
		cliOnly := filepath.Join(root, "apps", "shop")
		realTSC := must(filepath.Abs("../../tooling/typescript/node_modules/typescript/bin/tsc"))(t)
		realTypes := must(filepath.Abs("../../tooling/typescript/node_modules/@types"))(t)
		put(t, root, "shared/types.d.ts", `export type WorkspaceTag = "ws"; declare global { type SharedMode = "prod"; }`)
		put(t, root, "tsconfig.base.json", `{"compilerOptions":{"paths":{"@ws-types":["./shared/types.d.ts"]}}}`)
		put(t, cliOnly, "node_modules/@team/config/package.json", `{"name":"@team/config","tsconfig":"./configs/base.json"}`)
		put(t, cliOnly, "node_modules/@team/config/shared/const.ts", `export const SHARED: string = "ok";`)
		put(t, cliOnly, "node_modules/@team/config/configs/base.json", `{"compilerOptions":{"paths":{"@shared/*":["../shared/*"],"@app/*":["${configDir}/src/*"]}}}`)
		put(t, cliOnly, "package.json", `{"name":"app","version":"1.0.0","type":"module","imports":{"#util":"./dist/util.js","#client":"./dist/client.js","#ver":"./dist/version.js","#entry":{"require":"./dist/legacy.cjs","import":"./dist/modern.mjs"}}}`)
		put(t, cliOnly, "dist/client.d.ts", `export declare const GENERATED: "gen";`)
		put(t, cliOnly, "dist/version.d.ts", `export declare const value: number;`)
		put(t, cliOnly, "node_modules/typescript/package.json", `{"name":"typescript","version":"7.0.2","type":"module","bin":{"tsc":"./bin/tsc"},"exports":{"./package.json":"./package.json",".":"./lib/version.cjs"}}`)
		put(t, cliOnly, "node_modules/typescript/lib/version.cjs", `module.exports = { version: "7.0.2", versionMajorMinor: "7.0" };`)
		put(t, cliOnly, "node_modules/typescript/bin/tsc", fmt.Sprintf("import { execFileSync } from \"node:child_process\";\ntry { execFileSync(process.execPath, [%q, ...process.argv.slice(2)], { stdio: \"inherit\" }); } catch (e) { process.exitCode = e.status ?? 1; }\n", realTSC))
		if info, err := os.Stat(realTypes); err == nil && info.IsDir() {
			ok(t, os.Symlink(realTypes, filepath.Join(cliOnly, "node_modules", "@types")))
		}
		put(t, cliOnly, "node_modules/pkgtypes/package.json", `{"name":"pkgtypes","exports":{"./client":{"types":"./dist/client.d.ts"}}}`)
		put(t, cliOnly, "node_modules/pkgtypes/dist/client.d.ts", `declare const PKG_FLAG: boolean;`)
		put(t, cliOnly, "lib/tsconfig.json", `{"compilerOptions":{"composite":true,"declaration":true,"outDir":"dist","rootDir":".","strict":false,"module":"NodeNext","moduleResolution":"NodeNext"},"include":["index.ts"]}`)
		put(t, cliOnly, "lib/index.ts", `export function tag(v) { return String(v); }`)
		put(t, cliOnly, "sub/tsconfig.json", `{"compilerOptions":{"outDir":"dist","rootDir":"src","incremental":true,"tsBuildInfoFile":"./dist/sub.tsbuildinfo","module":"NodeNext","moduleResolution":"NodeNext"},"include":["src"]}`)
		put(t, cliOnly, "sub/src/app.ts", `export const sub: number = 1;`)
		put(t, cliOnly, "generated/virtual.d.ts", `export declare const VIRTUAL: "v";`)
		put(t, cliOnly, "src/util.ts", `export const local = (n: number): string => String(n);`)
		put(t, cliOnly, "src/version.ts", `export const value = "v2"; export default class { #secret = 1 }`)
		put(t, cliOnly, "src/legacy.cts", `export function val(): number { return 1; }`)
		put(t, cliOnly, "src/modern.mts", `export function val(): string { return "modern"; }`)
		put(t, cliOnly, "src/globals.ts", `import { local } from "#util"; declare global { interface AppGlobal { label: ReturnType<typeof local>; } } export {};`)
		put(t, cliOnly, "src/server.ts", `import { SHARED } from "@shared/const.ts"; import { local } from "#util"; import { GENERATED } from "#client"; import { val } from "#entry"; import { VIRTUAL } from "./virtual.js"; import type { WorkspaceTag } from "../../../shared/types.js"; class Secret { s = 1 } export const leaked = new Secret(); export const ok: [string, string, "gen", string, "v", WorkspaceTag, SharedMode, boolean] = [SHARED, local(1), GENERATED, val(), VIRTUAL, "ws", "prod", PKG_FLAG];`)
		put(t, cliOnly, "src/hooks/pre-deploy.ts", `import { SHARED } from "@shared/const.ts"; import { local } from "#util"; import { tag } from "../../lib/index.js"; export async function run(g: AppGlobal) { const s: [string, string, string, string, boolean] = [SHARED, local(1), g.label, tag(1), PKG_FLAG]; return s; }`)
		put(t, cliOnly, "hooks/pre-deploy.ts", `import { SHARED } from "@shared/const.ts"; import { local } from "@app/util.ts"; import { local as hlocal } from "#util"; import { GENERATED } from "#client"; import { val } from "#entry"; import { tag } from "../lib/index.js"; export async function run(g: AppGlobal) { const s: [string, string, string, "gen", string, string, string, SharedMode, boolean] = [SHARED, local(1), hlocal(1), GENERATED, val(), g.label, tag(1), "prod", PKG_FLAG]; return s; }`)
		put(t, cliOnly, "hooks/post-deploy.cts", `import { val } from "#entry"; export const cjs: number = val();`)
		put(t, cliOnly, "tsconfig.json", `{"extends":"@team/config","compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":true,"incremental":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","allowImportingTsExtensions":true,"types":["pkgtypes/client"],"rootDir":"src","outDir":"dist","rootDirs":["src","generated"]},"include":["src","../../shared/types.d.ts"],"references":[{"path":"./lib"}]}`)
		runCheck := func(dir string, spec CheckSpec) (string, error) {
			cmd := exec.CommandContext(t.Context(), "node", CheckArgs(spec)...)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		if out, err := runCheck(cliOnly, CheckSpec{Language: "typescript", Extra: []string{"src/hooks/pre-deploy.ts"}, HasConfig: true}); err != nil {
			t.Fatalf("included hook with #imports, @team/config, and unbuilt reference failed: %v\n%s", err, out)
		}
		if out, err := runCheck(cliOnly, CheckSpec{Language: "typescript", Extra: []string{"hooks/pre-deploy.ts", "hooks/post-deploy.cts"}, HasConfig: true}); err != nil {
			t.Fatalf("excluded ESM+CJS hooks with conditional #imports, outDir, rootDirs, declare global, @team/config, and unbuilt reference failed: %v\n%s", err, out)
		}
		put(t, cliOnly, "hooks/pre-deploy.ts", `import { value } from "#ver"; export const stale: number = value;`)
		if out, err := runCheck(cliOnly, CheckSpec{Language: "typescript", Extra: []string{"hooks/pre-deploy.ts"}, HasConfig: true}); err == nil {
			t.Fatalf("expected stale dist/version.d.ts not to allow assigning value to number, got:\n%s", out)
		}
		put(t, cliOnly, "hooks/pre-deploy.ts", `import { val } from "#entry"; export const wrong: number = val();`)
		if out, err := runCheck(cliOnly, CheckSpec{Language: "typescript", Extra: []string{"hooks/pre-deploy.ts"}, HasConfig: true}); err == nil || !strings.Contains(out, "TS2322") {
			t.Fatalf("expected ESM #entry assigned to number to fail TS2322, got err=%v\n%s", err, out)
		}
		nested := filepath.Join(root, "apps", "nested")
		put(t, root, "package.json", `{"name":"mono","type":"module","imports":{"#nested":"./dist/nested/index.js"}}`)
		put(t, nested, "generated/client.d.ts", `export declare const CLIENT: string;`)
		ok(t, os.Symlink(filepath.Join(cliOnly, "node_modules"), filepath.Join(nested, "node_modules")))
		put(t, nested, "src/index.ts", `import { CLIENT } from "./client.js"; import type { WorkspaceTag } from "@ws-types"; export const ok: [string, WorkspaceTag, SharedMode] = [CLIENT, "ws", "prod"];`)
		put(t, nested, "hooks/pre-deploy.ts", `import { ok } from "#nested"; export const hk: typeof ok = ok;`)
		put(t, nested, "tsconfig.json", `{"extends":"../../tsconfig.base.json","compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":false,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","types":[],"rootDir":"src","outDir":"../../dist/nested","rootDirs":["src","generated"]},"include":["src","../../shared/types.d.ts"]}`)
		if out, err := runCheck(nested, CheckSpec{Language: "typescript", Extra: []string{"hooks/pre-deploy.ts"}, HasConfig: true}); err != nil {
			t.Fatalf("nested app with parent package imports, external outDir, rootDirs, and skipLibCheck:false shared d.ts failed: %v\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(root, "dist")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no emitted parent dist, stat err=%v", err)
		}
		put(t, cliOnly, "hooks/pre-deploy.ts", `import { SHARED } from "@shared/const.ts"; import { local } from "@app/util.ts"; import { tag } from "../lib/index.js"; export async function run(g: AppGlobal) { const s: [string, string, string, string, boolean] = [SHARED, local(1), g.label, tag(1), PKG_FLAG]; return s; }`)
		put(t, cliOnly, "lib/dist/index.d.ts", `export declare function tag(v: any): string;`)
		put(t, cliOnly, "lib/index.ts", `export function tag(v) { return Number(v); }`)
		if out, err := runCheck(cliOnly, CheckSpec{Language: "typescript", Extra: []string{"src/hooks/pre-deploy.ts"}, HasConfig: true}); err == nil || !strings.Contains(out, "TS2322") {
			t.Fatalf("expected stale lib/dist/index.d.ts not to mask TS2322, got err=%v\n%s", err, out)
		}
		ok(t, os.RemoveAll(filepath.Join(cliOnly, "lib", "dist")))
		put(t, cliOnly, "lib/index.ts", `export function tag(v) { return String(v); }`)
		put(t, cliOnly, "hooks/post-deploy.ts", `import { SHARED } from "@shared/const.ts"; import { local } from "@app/util.ts"; import { tag } from "../lib/index.js"; export async function run() { const s: [string, string, string, boolean] = [SHARED, local(1), tag(1), PKG_FLAG]; return s; }`)
		put(t, cliOnly, "tsconfig.json", `{"extends":"@team/config","compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","allowImportingTsExtensions":true,"types":["pkgtypes/client"]},"files":[],"references":[{"path":"./lib"},{"path":"./sub"}]}`)
		if out, err := runCheck(cliOnly, CheckSpec{Language: "typescript", Extra: []string{"hooks/post-deploy.ts"}, HasConfig: true}); err != nil {
			t.Fatalf("solution config with non-composite reference failed: %v\n%s", err, out)
		}
		for _, dir := range []string{filepath.Join(cliOnly, "lib", "dist"), filepath.Join(cliOnly, "sub", "dist")} {
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected no emitted artifacts at %s, stat err=%v", dir, err)
			}
		}
		if entries, err := os.ReadDir(filepath.Join(cliOnly, "dist")); err != nil || len(entries) != 2 || entries[0].Name() != "client.d.ts" || entries[1].Name() != "version.d.ts" {
			t.Fatalf("unexpected workspace dist entries: %v, %v", entries, err)
		}
		put(t, cliOnly, "tsconfig.json", `{"extends":"@team/config","compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":true,"incremental":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","allowImportingTsExtensions":true,"types":["pkgtypes/client"],"rootDir":"src","outDir":"dist","rootDirs":["src","generated"]},"include":["src","../../shared/types.d.ts"],"references":[{"path":"./lib"}]}`)
		put(t, cliOnly, "hooks/pre-deploy.ts", `import { tag } from "../lib/index.js"; export const bad: number = tag(1);`)
		if out, err := runCheck(cliOnly, CheckSpec{Language: "typescript", Extra: []string{"hooks/pre-deploy.ts"}, HasConfig: true}); err == nil || !strings.Contains(out, "TS2322") {
			t.Fatalf("expected TS2322 on invalid hook, got err=%v\n%s", err, out)
		}
		if out, err := runCheck(cliOnly, CheckSpec{Language: "typescript", Entry: "src/util.ts", HasConfig: false}); err != nil {
			t.Fatalf("configless ESM tscRunner failed: %v\n%s", err, out)
		}
		for _, dir := range []string{cliOnly, filepath.Join(cliOnly, "lib"), filepath.Join(cliOnly, "sub")} {
			entries, err := os.ReadDir(dir)
			ok(t, err)
			for _, e := range entries {
				if strings.Contains(e.Name(), "holon-tsc") || strings.HasSuffix(e.Name(), ".tsbuildinfo") {
					t.Fatalf("left temp or buildinfo file in %s: %s", dir, e.Name())
				}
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
		generateShop(t, app, "till", "shop", orders, Source{Alias: "class", Server: must(NewDocument(ordersMetadata()))(t)})
	}
	put(t, app, "mypy.py", "raise RuntimeError('local mypy executed')\n")
	accepts(t, app)
	ok(t, os.Remove(filepath.Join(app, "mypy.py")))
	runs(t, app, orders, "example.com/shop@1.2.0 example.com/shop@1.2.0 {'app': 'shop', 'name': 'get_order', 'arguments': {'id': '1'}}", filepath.Join(app, ".venv", "bin", "python"), "main.py")
	rejectsEachLine(t, app, "wrong.py", "from holon.apps import Apps, Inputs, apps, create_apps\nasync def wrong() -> None:\n",
		`    await apps.orders.tools.get_order(order="1")`, `    (await apps.orders.tools.get_order(id="1"))["total"]`,
		`    apps.orders.ext.events.subscribe(apps.orders.Events.order_paid)(order="1")`, `    (await apps.pet_shop.tools.getPet(id="1"))["nmae"]`,
		`    apps.pet_shop.ext.events.subscribe(apps.orders.Events.order_paid)`, `    pets: Apps.pet_shop = apps.orders`,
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
