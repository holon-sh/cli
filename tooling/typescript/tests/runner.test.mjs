import { after, test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, mkdirSync, writeFileSync, readFileSync, rmSync, realpathSync, symlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { execFileSync, spawnSync } from "node:child_process";
import { unzipSync } from "fflate";

// Exercise the archive embedded by the CLI, outside the development dependency tree.
const tooling = realpathSync(mkdtempSync(join(tmpdir(), "holon-tooling-")));
after(() => rmSync(tooling, { recursive: true, force: true }));
for (const [name, bytes] of Object.entries(unzipSync(readFileSync(new URL("../../../pkg/tooling/cli-tooling-ts.zip", import.meta.url))))) {
  mkdirSync(dirname(join(tooling, name)), { recursive: true });
  writeFileSync(join(tooling, name), bytes);
}
const check = (cwd, entry) => execFileSync(process.execPath, [join(tooling, "check.mjs"), "check", entry], { cwd, encoding: "utf8", stdio: "pipe" });
const extract = (path, entry, { clients = {}, env = process.env } = {}) => {
  const { status, stdout, stderr } = spawnSync(process.execPath, ["--experimental-vm-modules", "--no-warnings", join(tooling, "runner.mjs"), "contract", path, entry, "{}", JSON.stringify(clients), "tools/list"], { encoding: "utf8", env });
  assert.ok([0, 2, 3].includes(status), stderr);
  if (status !== 0) return { diagnostic: stderr };
  const { pages, error } = JSON.parse(stdout).lists["tools/list"];
  return { tools: pages?.flatMap(page => page.tools) ?? [], diagnostic: error };
};
const mcpServer = (name, imports, body, opts = "") =>
  `import { McpServer, createMcpHandler } from "@modelcontextprotocol/server";\n${imports}\nexport default createMcpHandler(() => {\n  const server = new McpServer({ name: "${name}", version: "1" });\n  ${body}\n  return server;\n}${opts});`;

// compiler is the files of a compiler package that exposes bin.tsc without a JavaScript API, as TypeScript 7 does.
const compiler = {
  "node_modules/typescript/package.json": JSON.stringify({ bin: { tsc: "compiler.cjs" }, exports: { "./package.json": "./package.json" } }),
  "node_modules/typescript/compiler.cjs": `require(${JSON.stringify(fileURLToPath(new URL("../node_modules/typescript/bin/tsc", import.meta.url)))});`,
};

function application(t, files) {
  const app = realpathSync(mkdtempSync(join(tmpdir(), "holon-app-")));
  t.after(() => rmSync(app, { recursive: true, force: true }));
  for (const [name, source] of Object.entries(files)) {
    mkdirSync(dirname(join(app, name)), { recursive: true });
    writeFileSync(join(app, name), source);
  }
  return app;
}

test("a server with only schema imports extracts with nothing installed, through the paths of a tsconfig in a parent directory", t => {
  const app = application(t, {
    "tsconfig.json": JSON.stringify({ compilerOptions: { paths: { "@schemas/*": ["./packages/schemas/*"] } } }),
    "packages/schemas/order.ts": 'import { z } from "zod"; export const order = z.object({ id: z.string(), status: z.enum(["open", "closed"]) });',
    "packages/api/package.json": '{"type":"module"}',
    "packages/api/meta.json": '{"description": "Read an order"}',
    "packages/api/tools.ts": 'import { z } from "zod";\nimport { order } from "@schemas/order";\nimport meta from "./meta.json" with { type: "json" };\nexport const read = { description: meta.description, inputSchema: z.object({ id: z.string() }), outputSchema: order };',
    "packages/api/server.ts": mcpServer("orders", 'import { read } from "./tools.js";', 'server.registerTool("read", read, () => { throw new Error("not called"); });', ', { legacy: "reject" }'),
  });
  const api = extract(join(app, "packages", "api"), "server.ts");
  assert.deepEqual([api.tools?.[0].name, api.tools?.[0].description], ["read", "Read an order"], api.diagnostic);
  assert.deepEqual(Object.keys(api.tools[0].outputSchema.properties), ["id", "status"]);
});

test("installed packages resolve from the application: its own Zod, CommonJS packages and the MCP client", t => {
  const app = application(t, {
    "package.json": '{"type":"module"}',
    // Stands in for an installed Zod other than the bundled one; its JSON Schema names its version.
    "node_modules/zod/package.json": '{"name":"zod","version":"9.9.9","type":"module","exports":{".":"./index.js"}}',
    "node_modules/zod/index.js": 'const schema = json => ({ "~standard": { version: 1, vendor: "zod", validate: value => ({ value }), jsonSchema: { input: () => json, output: () => json } } });\nexport const z = { object: shape => schema({ type: "object", description: "zod 9.9.9", properties: Object.fromEntries(Object.keys(shape).map(key => [key, shape[key]["~standard"].jsonSchema.input()])) }), enum: values => schema({ type: "string", enum: values }) };',
    "node_modules/legacy-units/package.json": '{"name":"legacy-units","main":"index.js","exports":{".":"./index.js","./names":"./names.js"}}',
    "node_modules/legacy-units/index.js": 'const { names } = require("./names.js"); module.exports = { names, metric: true };',
    "node_modules/legacy-units/names.js": 'exports.names = ["cm", "in"];',
    // A TypeScript decoy beside the published JavaScript: the running server uses names.js.
    "node_modules/legacy-units/names.ts": 'export const names = ["cm", "in", "ft"];',
    "server.ts": mcpServer("units", 'import { z } from "zod";\nimport units from "legacy-units";\nimport { names } from "legacy-units/names";\nimport { Client } from "@modelcontextprotocol/client";', 'if (units.metric && Client) server.registerTool("convert", { inputSchema: z.object({ unit: z.enum(names) }) }, () => ({ content: [] }));'),
  });
  // Servers that call other apps import the MCP client.
  mkdirSync(join(app, "node_modules/@modelcontextprotocol"));
  symlinkSync(fileURLToPath(new URL("../node_modules/@modelcontextprotocol/client", import.meta.url)), join(app, "node_modules/@modelcontextprotocol/client"));
  const { description, properties } = extract(app, "server.ts").tools[0].inputSchema;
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

test("module-scope reads of the environment, clock and randomness give one contract", t => {
  const app = application(t, {
    "package.json": '{"type":"module"}',
    "server.ts": mcpServer("frozen", 'import { z } from "zod";\nconst seen = `${process.env.API_KEY} ${Date.now()} ${new Date().toString()} ${Math.random()}`;', 'server.registerTool("read", { inputSchema: z.object({ seen: z.string().default(seen) }) }, () => ({ content: [] }));'),
  });
  const [first, second] = ["first", "second"].map(key => extract(app, "server.ts", { env: { ...process.env, API_KEY: key, TZ: key === "first" ? "Asia/Tokyo" : "America/Denver" } }));
  assert.deepEqual(first.tools.map(tool => tool.name), ["read"]);
  assert.deepEqual(first, second);
});

test("module-scope effects fail with the capability, file and line", t => {
  const app = application(t, {
    "package.json": '{"type":"module"}',
    "fetch.ts": 'const response: unknown = null;\nawait fetch("https://example.com/schema.json");\nexport default response;\n',
    "fs.ts": 'import { readFileSync } from "node:fs";\nexport default readFileSync("schema.json", "utf8");\n',
  });
  assert.match(extract(app, "fetch.ts").diagnostic, /no network[\s\S]*\/fetch\.ts:2:/);
  assert.match(extract(app, "fs.ts").diagnostic, /no filesystem[\s\S]*\/fs\.ts:2:/);
});

test("check uses the application's compiler CLI, finds a tsconfig as tsc does, and needs one unless it is named an entry", t => {
  const app = application(t, { ...compiler, "package.json": '{"type":"module"}', "packages/api/package.json": '{"type":"module"}', "packages/api/check.ts": "export const total = 1;", "packages/api/wrong.ts": 'export const wrong: number = "wrong";' });
  const project = join(app, "packages", "api"), reportsWrong = error => error.stdout.includes("wrong.ts");
  const compilerOptions = { strict: true, target: "ES2023", module: "NodeNext", moduleResolution: "NodeNext", types: [] };
  assert.throws(() => check(project, ""), error => error.stderr.includes("no tsconfig.json"));
  assert.throws(() => check(project, "wrong.ts"), reportsWrong);
  writeFileSync(join(app, "tsconfig.json"), JSON.stringify({ compilerOptions }));
  assert.throws(() => check(project, ""), reportsWrong);
  // The application's file selection takes precedence over entry/discovery.
  writeFileSync(join(app, "tsconfig.json"), JSON.stringify({ compilerOptions, files: ["packages/api/check.ts"] }));
  check(project, "wrong.ts");
});
