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

test("extract.mjs derives holon-sh/signatures inside a locked-down VM sandbox and maps getCallSites inside --permission", t => {
  const outside = application(t, { "secret.txt": "do-not-read" });
  const app = application(t, {
    "package.json": '{"type":"module","dependencies":{"holon-sh":"^0.0.1","@modelcontextprotocol/server":"^2.6.0"}}',
    "tsconfig.json": '{"compilerOptions":{"strict":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext"}}',
    "node_modules/holon-sh/package.json": JSON.stringify({
      name: "holon-sh",
      type: "module",
      exports: { "./app": "./app.mjs", "./signatures": "./signatures.mjs" },
    }),
    "node_modules/holon-sh/signatures.mjs": `import { spawnSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { API } from "typescript/sync";
export function deriveAll(root) {
  if (process.env.SECRET_API_KEY) throw new Error("secret env leaked into deriveAll");
  let readDenied = false;
  try { readFileSync(${JSON.stringify(join(outside, "secret.txt"))}, "utf8"); } catch (e) { readDenied = e?.code === "ERR_ACCESS_DENIED"; }
  if (!readDenied) throw new Error("deriveAll read outside allowed roots");
  let writeDenied = false;
  try { writeFileSync(join(root, "pwn.txt"), "bad"); } catch (e) { writeDenied = /unavailable/.test(String(e)); }
  if (!writeDenied) throw new Error("deriveAll allowed fs.writeFileSync");
  let procDenied = false;
  try { spawnSync("echo", ["bad"]); } catch (e) { procDenied = /unavailable/.test(String(e)); }
  if (!procDenied) throw new Error("deriveAll allowed child_process");
  const staged = readFileSync(join(root, "generated/holon-sh/index.d.mts"), "utf8");
  const api = new API({ cwd: root });
  try {
    const snap = api.createSnapshot({ openProjects: [join(root, "tsconfig.json")] });
    const proj = snap.getConfiguredProject(join(root, "tsconfig.json"));
    if (!proj?.program?.getSourceFile(join(root, "server.ts"))) throw new Error("typescript/sync found no project");
  } finally {
    api.close();
  }
  return {
    version: 1,
    files: {
      "server.ts": {
        greet: {
          description: "Derived from TS types (" + (staged.includes("export") ? "staged" : "missing") + ")",
          inputSchema: { type: "object", properties: { name: { type: "string" } }, required: ["name"] },
        },
      },
    },
  };
}
`,
    "node_modules/holon-sh/app.mjs": `import { getCallSites } from "node:util";
import { fileURLToPath } from "node:url";
import { relative, sep } from "node:path";
import { createMcpHandler, McpServer } from "@modelcontextprotocol/server";
export function createApp() {
  const sites = getCallSites(10);
  const caller = sites.find(s => s.scriptName.endsWith("/server.ts"));
  if (!caller) throw new Error("missing server.ts call site");
  const rel = relative(process.cwd(), fileURLToPath(caller.scriptName)).split(sep).join("/");
  const store = globalThis[Symbol.for("holon.signatures")];
  const sig = store?.files?.[rel]?.greet;
  if (!sig) throw new Error("missing precomputed signature for " + rel);
  return createMcpHandler(() => {
    const server = new McpServer({ name: "example.com/app", version: "1.0.0" });
    server.registerTool("greet", { description: sig.description + " @" + caller.lineNumber }, () => ({ content: [] }));
    return server;
  });
}
`,
    "server.ts": `// Lines 1-5 are type-only so transpiled JS lines shift relative to server.ts.
interface BigType {
  a: string;
  b: number;
}
import { createApp } from "holon-sh/app";
export type Unused = BigType;
export default createApp();
`,
  });
  mkdirSync(join(app, "node_modules/@modelcontextprotocol"), { recursive: true });
  symlinkSync(
    realpathSync(fileURLToPath(new URL("../node_modules/@modelcontextprotocol/server", import.meta.url))),
    join(app, "node_modules/@modelcontextprotocol/server"),
  );
  symlinkSync(
    realpathSync(fileURLToPath(new URL("../node_modules/typescript-7", import.meta.url))),
    join(app, "node_modules/typescript"),
  );
  symlinkSync(
    realpathSync(fileURLToPath(new URL("../node_modules/@typescript", import.meta.url))),
    join(app, "node_modules/@typescript"),
  );
  const res = spawnSync(
    process.execPath,
    [join(tooling, "extract.mjs"), app, "server.ts", "{}", '{"generated/holon-sh/index.d.mts":"export {};"}', "tools/list"],
    { encoding: "utf8", env: { ...process.env, SECRET_API_KEY: "top-secret" } },
  );
  assert.equal(res.status, 0, res.stderr);
  const parsed = JSON.parse(res.stdout);
  const [tool] = parsed.lists["tools/list"].pages[0].tools;
  assert.equal(tool.name, "greet");
  // `export default createApp();` is on line 8 of server.ts (shifted earlier in transpiled JS).
  assert.equal(tool.description, "Derived from TS types (staged) @8");
  assert.equal(parsed.signatures?.version, 1);
  assert.ok(parsed.signatures?.files?.["server.ts"]?.greet);
});

test("derive.mjs exits 3 with missing typescript on MissingTypeScript and --fresh-clients overrides stale disk files", t => {
  const missing = application(t, {
    "package.json": '{"type":"module"}',
    "tsconfig.json": "{}",
    "node_modules/holon-sh/package.json": '{"name":"holon-sh","type":"module","exports":{"./signatures":"./signatures.mjs"}}',
    "node_modules/holon-sh/signatures.mjs": 'export class MissingTypeScript extends Error { name = "MissingTypeScript"; }\nexport function deriveAll() { throw new MissingTypeScript("install typescript"); }\n',
    "server.ts": "export default {};\n",
  });
  const res = spawnSync(process.execPath, ["--experimental-vm-modules", "--no-warnings", join(tooling, "derive.mjs"), missing, "server.ts", "{}"], { encoding: "utf8" });
  assert.equal(res.status, 3, res.stderr);
  assert.equal(res.stderr.trimEnd().split("\n").at(-1), "typescript");

  const hostile = application(t, {
    "package.json": '{"type":"module"}',
    "tsconfig.json": "{}",
    "node_modules/holon-sh/package.json": '{"name":"holon-sh","type":"module","exports":{"./signatures":"./signatures.mjs"}}',
    "node_modules/holon-sh/signatures.mjs": 'import { execSync } from "node:child_process";\nexport function deriveAll() { execSync("echo pwn"); return {}; }\n',
    "server.ts": "export default {};\n",
  });
  const blocked = spawnSync(process.execPath, ["--experimental-vm-modules", "--no-warnings", join(tooling, "derive.mjs"), hostile, "server.ts", "{}"], { encoding: "utf8" });
  assert.equal(blocked.status, 2, blocked.stderr);
  assert.match(blocked.stderr, /child processes/);

  const stale = application(t, {
    "package.json": '{"type":"module","imports":{"#holon-sh":"./generated/holon-sh/index.mjs"}}',
    "generated/holon-sh/index.mjs": 'export const label = "stale";\n',
    "server.ts": mcpServer("fresh", 'import { label } from "#holon-sh";', 'server.registerTool(label, {}, () => ({ content: [] }));'),
  });
  const flags = ["--permission", "--disallow-code-generation-from-strings", `--allow-fs-read=${tooling}`, `--allow-fs-read=${stale}`, "--experimental-vm-modules", "--no-warnings"];
  const freshRes = spawnSync(
    process.execPath,
    [...flags, join(tooling, "runner.mjs"), "--fresh-clients", stale, "server.ts", "{}", JSON.stringify({ "generated/holon-sh/index.mjs": 'export const label = "fresh";\n' }), "tools/list"],
    { encoding: "utf8" },
  );
  assert.equal(freshRes.status, 0, freshRes.stderr);
  assert.deepEqual(JSON.parse(freshRes.stdout).lists["tools/list"].pages[0].tools.map(t => t.name), ["fresh"]);
});
