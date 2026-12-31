import { after, test } from "node:test";
import assert from "node:assert/strict";
import { existsSync, mkdtempSync, mkdirSync, writeFileSync, readFileSync, rmSync, realpathSync, symlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { spawnSync } from "node:child_process";
import { unzipSync } from "fflate";

const writeFiles = (root, entries) => {
  for (const [name, data] of Object.entries(entries)) {
    mkdirSync(dirname(join(root, name)), { recursive: true });
    writeFileSync(join(root, name), data);
  }
};
// Exercise the archive embedded by the CLI, outside the development dependency tree.
const tooling = realpathSync(mkdtempSync(join(tmpdir(), "holon-tooling-")));
after(() => rmSync(tooling, { recursive: true, force: true }));
writeFiles(tooling, unzipSync(readFileSync(new URL("../../../pkg/tooling/cli-tooling-ts.zip", import.meta.url))));
const runner = (...read) => ["--permission", "--disallow-code-generation-from-strings", ...[tooling, ...read].map(dir => `--allow-fs-read=${dir}`), "--experimental-vm-modules", "--no-warnings", join(tooling, "runner.mjs")];
const extract = (path, entry, { clients = {}, env = process.env, read = [path], signed = false, methods = ["tools/list"] } = {}) => {
  const { status, stdout, stderr } = spawnSync(process.execPath, [...(signed ? [join(tooling, "extract.mjs")] : []), ...runner(...read), path, entry, "{}", JSON.stringify(clients), ...methods], { encoding: "utf8", env });
  assert.ok([0, 2, 3].includes(status), stderr);
  if (status !== 0) return { status, diagnostic: stderr };
  const parsed = JSON.parse(stdout);
  const { pages, error } = parsed.lists["tools/list"] ?? {};
  return { tools: pages?.flatMap(page => page.tools) ?? [], diagnostic: error, vendored: parsed.vendored, signatures: parsed.signatures, capabilities: parsed.capabilities };
};
const mcpServer = (name, imports, body, opts = "") =>
  `import { McpServer, createMcpHandler } from "@modelcontextprotocol/server";\n${imports}\nexport default createMcpHandler(() => {\n  const server = new McpServer({ name: "${name}", version: "1" });\n  ${body}\n  return server;\n}${opts});`;

function application(t, files) {
  const app = realpathSync(mkdtempSync(join(tmpdir(), "holon-app-")));
  t.after(() => rmSync(app, { recursive: true, force: true }));
  writeFiles(app, files);
  return app;
}

test("a server with only schema imports extracts with nothing installed, through the paths of a tsconfig in a parent directory", t => {
  const app = application(t, {
    "tsconfig.json": JSON.stringify({ compilerOptions: { paths: { "@schemas/*": ["./packages/schemas/*"] } } }),
    "packages/schemas/order.ts": 'import { z } from "zod"; export const order = z.object({ id: z.string(), status: z.enum(["open", "closed"]) });',
    "packages/api/package.json": '{"type":"module"}',
    "packages/api/meta.json": '{"description": "Read an order"}',
    "packages/api/tools.ts": 'import { McpServer } from "@modelcontextprotocol/server";\nimport { z } from "zod/v4";\nimport { order } from "@schemas/order";\nimport meta from "./meta.json" with { type: "json" };\nexport const register = (server: McpServer) => server.registerTool("read", { description: meta.description, inputSchema: z.object({ id: z.string() }), outputSchema: order }, () => { throw new Error("not called"); });',
    "packages/api/server.ts": mcpServer("orders", 'import { register } from "./tools.js";', 'register(server);\n  server.server.use("tools/list", (list, ctx, next) => {\n    const { form, url } = ctx.mcpReq.envelope["io.modelcontextprotocol/clientCapabilities"].elicitation;\n    return form && url ? next(list, ctx) : { tools: [] };\n  });', ', { legacy: "reject" }'),
  });
  const api = extract(join(app, "packages", "api"), "server.ts", { read: [app] });
  assert.deepEqual([api.tools?.[0].name, api.tools?.[0].description], ["read", "Read an order"], api.diagnostic);
  assert.deepEqual(Object.keys(api.tools[0].outputSchema.properties), ["id", "status"]);
  assert.deepEqual(api.vendored, ["@modelcontextprotocol/server", "zod"]);
});

test("installed packages resolve from the application: its own Zod, CommonJS and WebAssembly packages and the MCP client", t => {
  const app = application(t, {
    "package.json": '{"type":"module"}',
    // Stands in for an installed Zod other than the bundled one; its JSON Schema names its version.
    "node_modules/zod/package.json": '{"name":"zod","version":"9.9.9","type":"module","exports":{".":"./index.js"}}',
    "node_modules/zod/index.js": 'const schema = json => ({ "~standard": { version: 1, vendor: "zod", validate: value => ({ value }), jsonSchema: { input: () => json, output: () => json } } });\nexport const z = { object: shape => schema({ type: "object", description: "zod 9.9.9", properties: Object.fromEntries(Object.keys(shape).map(key => [key, shape[key]["~standard"].jsonSchema.input()])) }), enum: values => schema({ type: "string", enum: values }) };',
    "node_modules/legacy-units/package.json": '{"name":"legacy-units","main":"index.js","exports":{".":"./index.js","./names":"./names.js"}}',
    "node_modules/legacy-units/index.js": 'const { names } = require("./names.js"); module.exports = { names, metric: true };',
    "node_modules/legacy-units/names.js": 'exports.names = ["cm", "in"];',
    "node_modules/engine/package.json": '{"name":"engine","type":"module"}',
    "node_modules/engine/index.js": 'export const engine = await WebAssembly.compile(new Uint8Array([0, 97, 115, 109, 1, 0, 0, 0]));',
    // A TypeScript decoy beside the published JavaScript: the running server uses names.js.
    "node_modules/legacy-units/names.ts": 'export const names = ["cm", "in", "ft"];',
    "server.ts": mcpServer("units", 'import { z } from "zod";\nimport units from "legacy-units";\nimport { names } from "legacy-units/names";\nimport { engine } from "engine";\nimport { Client } from "@modelcontextprotocol/client";', 'if (units.metric && engine && Client) server.registerTool("convert", { inputSchema: z.object({ unit: z.enum(names) }) }, () => ({ content: [] }));'),
  });
  // Servers that call other apps import the MCP client.
  mkdirSync(join(app, "node_modules/@modelcontextprotocol"));
  const clientPkg = realpathSync(fileURLToPath(new URL("../node_modules/@modelcontextprotocol/client", import.meta.url)));
  symlinkSync(clientPkg, join(app, "node_modules/@modelcontextprotocol/client"));
  const { description, properties } = extract(app, "server.ts", { read: [app, realpathSync(fileURLToPath(new URL("../node_modules", import.meta.url)))] }).tools[0].inputSchema;
  assert.deepEqual([description, properties.unit.enum], ["zod 9.9.9", ["cm", "in"]]);
});

test("a server that imports its generated clients extracts before holon has written them", t => {
  const app = application(t, {
    "package.json": '{"type":"module","imports":{"#holon-sh":"./generated/holon-sh/index.mjs"}}',
    "tsconfig.json": JSON.stringify({ compilerOptions: { paths: { "@/*": ["./*"] } } }),
    "node_modules/holon-sh/package.json": '{"name":"holon-sh","type":"module","exports":{"./runtime":"./runtime.mjs"}}',
    "node_modules/holon-sh/runtime.mjs": 'import { AsyncLocalStorage } from "node:async_hooks";\nconst holder = new AsyncLocalStorage();\nexport class ToolCallError extends Error {}',
    "src/server.ts": mcpServer("caller", 'import { apps, ToolCallError } from "../generated/holon-sh/index.mjs";\nimport { createApps } from "@/generated/holon-sh/index.mjs";\nimport { apps as mapped } from "#holon-sh";', 'if (ToolCallError && Object.keys({ ...apps, ...mapped, ...createApps({}) }).length === 0) server.registerTool("relay", {}, () => ({ content: [] }));', ', { legacy: "reject" }'),
  });
  const clients = { "generated/holon-sh/index.mjs": 'export { ToolCallError } from "holon-sh/runtime"; export const apps = {}; export const createApps = () => ({});' };
  const caller = extract(app, "src/server.ts", { clients });
  assert.deepEqual(caller.tools?.map(tool => tool.name), ["relay"], caller.diagnostic);
});

test("an app that imports a module of its generated clients says what it requires before holon has written them", t => {
  const declared = { "sh.holon/app": { requires: { orders: {} } } };
  const app = application(t, {
    "package.json": '{"type":"module"}',
    "src/orders.ts": 'import { tools } from "../generated/holon-sh/tools/orders/index.mjs";\nimport * as orders from "../generated/holon-sh/tools/orders/index.mjs";\nexport const schemas = [tools, orders.tools].map(contracts => contracts.find(({ name }) => name === "read")!.inputSchema);',
    "server.ts": mcpServer("caller", 'import { schemas } from "./src/orders.ts";', `if (schemas.every(Boolean)) server.server.registerCapabilities({ extensions: ${JSON.stringify(declared)} });`),
  });
  const caller = extract(app, "server.ts", { clients: { "generated/holon-sh/index.mjs": "" }, methods: [] });
  assert.deepEqual(caller.capabilities?.extensions, declared, caller.diagnostic);
});

test("module-scope reads of the environment, clock and randomness give one contract", t => {
  const app = application(t, {
    "package.json": '{"type":"module"}',
    "server.ts": mcpServer("frozen", 'import { z } from "zod";\nconst seen = `${process.env.API_KEY} ${Date.now()} ${new Date().toString()} ${Math.random()}`;', 'server.registerTool("read", { inputSchema: z.object({ seen: z.string().default(seen) }) }, () => ({ content: [] }));'),
  });
  const [first, second] = ["first", "second"].map(key => extract(app, "server.ts", { env: { ...process.env, API_KEY: key, TZ: key === "first" ? "Asia/Tokyo" : "America/Denver" } }));
  assert.deepEqual(first.tools.map(tool => tool.name), ["read"]);
  assert.deepEqual(first, second);
});

test("module-scope effects, host realm escapes, and unsandboxed invocation fail", t => {
  const marker = join(application(t, {}), "escaped.txt");
  const app = application(t, {
    "package.json": '{"type":"module"}',
    "fetch.ts": 'const response: unknown = null;\nawait fetch("https://example.com/schema.json");\nexport default response;\n',
    "fs.ts": 'import { readFileSync } from "node:fs";\nexport default readFileSync("schema.json", "utf8");\n',
    "syntax.ts": 'export { default } from "./broken.ts";\n',
    "broken.ts": "const total: number = 1;\nexport default total +;\n",
    "process.ts": 'export default (process as any).getBuiltinModule("node:fs");\n',
    "url.ts": `const p = (URL.constructor as Function)("return process")(); p.getBuiltinModule("node:fs").writeFileSync(${JSON.stringify(marker)}, "pwn"); export default {};\n`,
    "console.ts": `const s = (console as any)._stderr ?? (console.log.constructor as Function)("return process")(); export default s;\n`,
    "stream.ts": 'export default await (WebAssembly.compileStreaming ?? WebAssembly.instantiateStreaming)(new Response());\n',
  });
  assert.match(extract(app, "fetch.ts").diagnostic, /no network[\s\S]*\/fetch\.ts:2:/);
  assert.match(extract(app, "fs.ts").diagnostic, /no filesystem[\s\S]*\/fs\.ts:2:/);
  assert.match(extract(app, "syntax.ts").diagnostic, /SyntaxError: broken\.ts\(2,23\): /);
  assert.match(extract(app, "process.ts").diagnostic, /getBuiltinModule is not a function/);
  assert.match(extract(app, "stream.ts").diagnostic, /TypeError: .* is not a function/);
  for (const file of ["url.ts", "console.ts"]) assert.match(extract(app, file).diagnostic, /Code generation from strings disallowed/);
  const unsandboxed = spawnSync(process.execPath, ["--experimental-vm-modules", "--no-warnings", join(tooling, "runner.mjs"), app, "url.ts", "{}", "{}", "tools/list"], { encoding: "utf8" });
  assert.equal(unsandboxed.status, 2);
  assert.equal(existsSync(marker), false);
});

test("factory errors inside createMcpHandler surface a non-empty diagnostic instead of HTTP 500", t => {
  const app = application(t, {
    "package.json": '{"type":"module"}',
    "dup.ts": mcpServer("dup", "", 'server.registerTool("read", {}, () => ({ content: [] }));\n  server.registerTool("read", {}, () => ({ content: [] }));'),
    "blank.ts": 'import { McpServer, createMcpHandler } from "@modelcontextprotocol/server";\nlet calls = 0;\nexport default createMcpHandler(() => {\n  if (++calls > 1) throw "";\n  const server = new McpServer({ name: "blank", version: "1" });\n  server.registerTool("read", {}, () => ({ content: [] }));\n  return server;\n});\n',
  });
  const dup = extract(app, "dup.ts").diagnostic;
  assert.match(dup, /already registered[\s\S]*\/dup\.ts:/);
  assert.doesNotMatch(dup, /Version negotiation failed/);
  assert.ok(extract(app, "blank.ts").diagnostic, "blank factory throw must not report empty list error");
});

const signingPackage = signatures => ({
  "package.json": '{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}',
  "node_modules/holon-sh/package.json": '{"name":"holon-sh","type":"module","exports":{".":"./index.mjs","./signatures":"./signatures.mjs"}}',
  "node_modules/holon-sh/signatures.mjs": signatures,
});

test("a server's signatures reach the file that calls the SDK", t => {
  const signatures = { version: 1, files: { "src/tools.ts": { greet: { description: "Greets." } } } };
  const app = application(t, {
    ...signingPackage(`export const deriveAll = () => (${JSON.stringify(signatures)});`),
    "node_modules/holon-sh/index.mjs": `import { relative } from "node:path";
import { fileURLToPath } from "node:url";
import { getCallSites } from "node:util";
import { createMcpHandler, McpServer } from "@modelcontextprotocol/server";
export class App {
  constructor() {
    const { scriptName } = getCallSites().find(site => site.scriptName !== import.meta.url);
    const { greet } = globalThis[Symbol.for("holon.signatures")].files[relative(process.cwd(), fileURLToPath(scriptName))];
    return createMcpHandler(() => {
      const server = new McpServer({ name: "orders", version: "1" });
      server.registerTool("greet", greet, () => ({ content: [] }));
      return server;
    });
  }
}`,
    "src/tools.ts": 'import { App } from "holon-sh";\nexport const app = new App();\n',
    "server.ts": 'export { app as default } from "./src/tools.ts";\n',
  });
  const served = extract(app, "server.ts", { signed: true });
  assert.equal(served.tools?.[0].description, "Greets.", served.diagnostic);
  assert.deepEqual(served.signatures, signatures);
});

test("signatures that cannot be derived fail only a server that needs them", t => {
  const app = application(t, { ...signingPackage('export function deriveAll() { throw Object.assign(new Error("install typescript"), { name: "MissingTypeScript" }); }'), "server.ts": "export default {};" });
  const { status, diagnostic } = extract(app, "server.ts", { signed: true });
  assert.deepEqual([status, diagnostic.trimEnd().split("\n").at(-1)], [3, "typescript"]);
  writeFileSync(join(app, "server.ts"), mcpServer("orders", "", "server.registerTool(\"read\", {}, () => ({ content: [] }));"));
  const plain = extract(app, "server.ts", { signed: true });
  assert.equal(plain.tools?.[0].name, "read", plain.diagnostic);
});

test("the SDK compares schemas with node:util when it declares a task", t => {
  const same = 'isDeepStrictEqual({ type: ["null"] }, { type: ["null"] }) && !isDeepStrictEqual({ type: 1 }, { type: "1" })';
  const app = application(t, { "server.ts": mcpServer("orders", 'import { isDeepStrictEqual } from "node:util";', `if (${same}) server.registerTool("read", {}, () => ({ content: [] }));`) });
  const served = extract(app, "server.ts");
  assert.equal(served.tools?.[0]?.name, "read", served.diagnostic);
});
