import { after, test } from "node:test";
import assert from "node:assert/strict";
import { existsSync, mkdtempSync, mkdirSync, readdirSync, writeFileSync, readFileSync, rmSync, realpathSync, symlinkSync } from "node:fs";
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
const extract = (path, entry, { clients = {}, env = process.env, read = [path] } = {}) => {
  const flags = ["--permission", "--disallow-code-generation-from-strings", ...[tooling, ...read].map(dir => `--allow-fs-read=${dir}`), "--experimental-vm-modules", "--no-warnings"];
  const { status, stdout, stderr } = spawnSync(process.execPath, [...flags, join(tooling, "runner.mjs"), path, entry, "{}", JSON.stringify(clients), "tools/list"], { encoding: "utf8", env });
  assert.ok([0, 2, 3].includes(status), stderr);
  if (status !== 0) return { diagnostic: stderr };
  const parsed = JSON.parse(stdout);
  const { pages, error } = parsed.lists["tools/list"];
  return { tools: pages?.flatMap(page => page.tools) ?? [], diagnostic: error, vendored: parsed.vendored, undeclared: parsed.undeclared };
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
    "packages/api/server.ts": mcpServer("orders", 'import { register } from "./tools.js";', 'register(server);', ', { legacy: "reject" }'),
  });
  const api = extract(join(app, "packages", "api"), "server.ts", { read: [app] });
  assert.deepEqual([api.tools?.[0].name, api.tools?.[0].description], ["read", "Read an order"], api.diagnostic);
  assert.deepEqual(Object.keys(api.tools[0].outputSchema.properties), ["id", "status"]);
  assert.deepEqual(api.vendored, ["@modelcontextprotocol/server", "zod"]);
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
  const host = application(t, { "secret.txt": "top-secret" });
  const marker = join(host, "escaped.txt");
  const app = application(t, {
    "package.json": '{"type":"module"}',
    "fetch.ts": 'const response: unknown = null;\nawait fetch("https://example.com/schema.json");\nexport default response;\n',
    "fs.ts": 'import { readFileSync } from "node:fs";\nexport default readFileSync("schema.json", "utf8");\n',
    "process.ts": 'export default (process as any).getBuiltinModule("node:fs");\n',
    "url.ts": `const p = (URL.constructor as Function)("return process")(); p.getBuiltinModule("node:fs").writeFileSync(${JSON.stringify(marker)}, "pwn"); export default {};\n`,
    "console.ts": `const s = (console as any)._stderr ?? (console.log.constructor as Function)("return process")(); export default s;\n`,
    "async.ts": `import { AsyncLocalStorage } from "node:async_hooks"; export default (AsyncLocalStorage.constructor as Function)("return process")();\n`,
    "outside.ts": `import secret from ${JSON.stringify(join(host, "secret.txt"))}; export default secret;\n`,
  });
  assert.match(extract(app, "fetch.ts").diagnostic, /no network[\s\S]*\/fetch\.ts:2:/);
  assert.match(extract(app, "fs.ts").diagnostic, /no filesystem[\s\S]*\/fs\.ts:2:/);
  assert.match(extract(app, "process.ts").diagnostic, /getBuiltinModule is not a function/);
  for (const file of ["url.ts", "console.ts", "async.ts", "outside.ts"]) {
    assert.ok(extract(app, file).diagnostic, `${file} should fail`);
  }
  assert.equal(existsSync(marker), false);
  const unsandboxed = spawnSync(process.execPath, ["--experimental-vm-modules", "--no-warnings", join(tooling, "runner.mjs"), app, "url.ts", "{}", "{}", "tools/list"], { encoding: "utf8" });
  assert.equal(unsandboxed.status, 2);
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

const extractInstalled = (app, clients, { flags = [], env = process.env } = {}) =>
  spawnSync(process.execPath, [join(tooling, "extract.mjs"), ...flags, app, "server.ts", "{}", JSON.stringify(clients), "tools/list"], { encoding: "utf8", env });
const isolatedTmpEnv = t => {
  const tmp = application(t, {});
  return { tmp, env: { ...process.env, TMPDIR: tmp, TEMP: tmp, TMP: tmp } };
};
const signingPackage = signatures => ({
  "package.json": '{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}',
  "tsconfig.json": "{}",
  "node_modules/holon-sh/package.json": '{"name":"holon-sh","type":"module","exports":{"./app":"./app.mjs","./signatures":"./signatures.mjs"}}',
  "node_modules/holon-sh/signatures.mjs": signatures,
});

test("signatures derive without other files, writes or child processes, and reach the server at its source line", t => {
  const outside = join(application(t, { "secret.txt": "secret" }), "secret.txt");
  const app = application(t, {
    ...signingPackage(`import { spawnSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { API } from "typescript/sync";
const allowed = act => { try { act(); return true; } catch { return false; } };
export function deriveAll(root) {
  const api = new API({ cwd: root }), config = join(root, "tsconfig.json");
  try {
    const { program } = api.createSnapshot({ openProjects: [config] }).getConfiguredProject(config);
    return { version: 1, files: { "server.ts": { greet: {
      clients: program.getSourceFile(join(root, "generated/holon-sh/index.d.mts")).text,
      allowed: [() => readFileSync(${JSON.stringify(outside)}), () => writeFileSync(join(root, "written.txt"), ""), () => spawnSync("true")].map(allowed),
    } } } };
  } finally {
    api.close();
  }
}`),
    "node_modules/holon-sh/app.mjs": `import { getCallSites } from "node:util";
import { createMcpHandler, McpServer } from "@modelcontextprotocol/server";
export function newApp() {
  const { lineNumber } = getCallSites().find(site => site.scriptName.endsWith("/server.ts"));
  const { greet } = globalThis[Symbol.for("holon.signatures")].files["server.ts"];
  return createMcpHandler(() => {
    const server = new McpServer({ name: "orders", version: "1" });
    server.registerTool("greet", { description: JSON.stringify([lineNumber, greet]) }, () => ({ content: [] }));
    return server;
  });
}`,
    "server.ts": 'interface Order {\n  id: string;\n}\nimport { newApp } from "holon-sh/app";\nexport type { Order };\nexport default newApp();\n',
  });
  for (const [name, source] of [["typescript", "typescript-7"], ["@typescript", "@typescript"]]) {
    symlinkSync(realpathSync(fileURLToPath(new URL(`../node_modules/${source}`, import.meta.url))), join(app, "node_modules", name));
  }
  const { tmp, env } = isolatedTmpEnv(t);
  const { status, stdout, stderr } = extractInstalled(app, { "generated/holon-sh/index.d.mts": "export {};" }, { env });
  assert.equal(status, 0, stderr);
  const { lists, signatures } = JSON.parse(stdout), greet = { clients: "export {};", allowed: [false, false, false] };
  assert.deepEqual(JSON.parse(lists["tools/list"].pages[0].tools[0].description), [6, greet]);
  assert.deepEqual(signatures, { version: 1, files: { "server.ts": { greet } } });
  assert.ok(!existsSync(join(app, "generated")));
  assert.deepEqual(readdirSync(tmp), []);
});

test("signatures that need TypeScript name it as the missing package", t => {
  const app = application(t, { ...signingPackage('export function deriveAll() { throw Object.assign(new Error("install typescript"), { name: "MissingTypeScript" }); }'), "server.ts": "export default {};" });
  const { tmp, env } = isolatedTmpEnv(t);
  const { status, stderr } = extractInstalled(app, {}, { env });
  assert.deepEqual([status, stderr.trimEnd().split("\n").at(-1)], [3, "typescript"]);
  assert.deepEqual(readdirSync(tmp), []);
});

test("fresh clients replace the ones on disk", t => {
  const app = application(t, {
    "package.json": '{"type":"module","imports":{"#holon-sh":"./generated/holon-sh/index.mjs"}}',
    "generated/holon-sh/index.mjs": 'export const label = "disk";',
    "server.ts": mcpServer("orders", 'import { label } from "#holon-sh";', "server.registerTool(label, {}, () => ({ content: [] }));"),
  });
  const { status, stdout, stderr } = extractInstalled(app, { "generated/holon-sh/index.mjs": 'export const label = "fresh";' }, { flags: ["--fresh-clients"] });
  assert.equal(status, 0, stderr);
  assert.equal(JSON.parse(stdout).lists["tools/list"].pages[0].tools[0].name, "fresh");
});
