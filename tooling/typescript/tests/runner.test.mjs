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
const extract = (path, entry, { clients = {}, env = process.env, read = [path] } = {}) => {
  const { status, stdout, stderr } = spawnSync(process.execPath, [...runner(...read), path, entry, "{}", JSON.stringify(clients), "tools/list"], { encoding: "utf8", env });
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

const extractSigned = app =>
  spawnSync(process.execPath, [join(tooling, "extract.mjs"), ...runner(app), app, "server.ts", "{}", "{}", "tools/list"], { encoding: "utf8" });
const signingPackage = signatures => ({
  "package.json": '{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}',
  "tsconfig.json": "{}",
  "node_modules/holon-sh/package.json": '{"name":"holon-sh","type":"module","exports":{"./app":"./app.mjs","./signatures":"./signatures.mjs"}}',
  "node_modules/holon-sh/signatures.mjs": signatures,
});

test("a server's signatures reach the file that calls the SDK", t => {
  const signatures = { version: 1, files: { "src/tools.ts": { greet: { description: "Greets." } } } };
  const app = application(t, {
    ...signingPackage(`export const deriveAll = () => (${JSON.stringify(signatures)});`),
    "node_modules/holon-sh/app.mjs": `import { relative } from "node:path";
import { fileURLToPath } from "node:url";
import { getCallSites } from "node:util";
import { createMcpHandler, McpServer } from "@modelcontextprotocol/server";
export function newApp() {
  const { scriptName } = getCallSites().find(site => site.scriptName !== import.meta.url);
  const { greet } = globalThis[Symbol.for("holon.signatures")].files[relative(process.cwd(), fileURLToPath(scriptName))];
  return createMcpHandler(() => {
    const server = new McpServer({ name: "orders", version: "1" });
    server.registerTool("greet", greet, () => ({ content: [] }));
    return server;
  });
}`,
    "src/tools.ts": 'import { newApp } from "holon-sh/app";\nexport const app = newApp();\n',
    "server.ts": 'export { app as default } from "./src/tools.ts";\n',
  });
  const { status, stdout, stderr } = extractSigned(app);
  assert.equal(status, 0, stderr);
  const served = JSON.parse(stdout);
  assert.equal(served.lists["tools/list"].pages[0].tools[0].description, "Greets.");
  assert.deepEqual(served.signatures, signatures);
});

test("signatures that cannot be derived fail only a server that needs them", t => {
  const app = application(t, { ...signingPackage('export function deriveAll() { throw Object.assign(new Error("install typescript"), { name: "MissingTypeScript" }); }'), "server.ts": "export default {};" });
  const { status, stderr } = extractSigned(app);
  assert.deepEqual([status, stderr.trimEnd().split("\n").at(-1)], [3, "typescript"]);
  writeFileSync(join(app, "server.ts"), mcpServer("orders", "", "server.registerTool(\"read\", {}, () => ({ content: [] }));"));
  const plain = extractSigned(app);
  assert.equal(plain.status, 0, plain.stderr);
  assert.equal(JSON.parse(plain.stdout).lists["tools/list"].pages[0].tools[0].name, "read");
});

test("client-imports detects generated client references in JavaScript and ignores comments", t => {
  const app = application(t, {
    "package.json": JSON.stringify({
      type: "module",
      imports: {
        "#clients": "./generated/holon-sh/index.mjs",
        "#helper": { require: "./generated/holon-sh/index.cjs", import: "./helper.mjs" },
        "#cjs-ok": { import: "./generated/holon-sh/index.mjs", require: "./helper.cjs" },
        "#typed-split": { types: "./local.d.mts", import: "./generated/holon-sh/index.mjs" },
        "#cts-split": { types: "./local.d.mts", require: "./helper.cjs", import: "./generated/holon-sh/index.mjs" },
        "#req-split": { types: "./local.d.mts", require: "./generated/holon-sh/index.cjs", import: "./helper.mjs" },
        "#mode-import-ok": { import: { types: "./local.d.mts", default: "./helper.mjs" }, require: "./generated/holon-sh/index.cjs" },
        "#mode-require-ok": { require: { types: "./local.d.mts", default: "./helper.cjs" }, import: "./generated/holon-sh/index.mjs" },
        "#runtime-helper": { types: "./generated/holon-sh/helper.d.cts", require: "./helper.cjs" },
      },
    }),
    "tsconfig.json": JSON.stringify({
      compilerOptions: {
        module: "NodeNext",
        moduleResolution: "NodeNext",
        noEmit: true,
        paths: {
          "@app/*": ["./src/*", "./generated/holon-sh/*"],
        },
      },
    }),
    "local.d.mts": "export declare const apps: Record<string, never>;\n",
    "helper.mjs": "export const ok = 1;\n",
    "helper.cjs": "module.exports = { ok: 1 };\n",
    "src/existing.ts": "export const existing = 1;\n",
    "ok.js": '// import { apps } from "#holon-sh";\nexport const note = "from #holon-sh";\n',
    "direct.js": 'import { apps } from "#holon-sh";\nexport const x = apps;\n',
    "alias.js": 'import { apps } from "#clients";\nexport const x = apps;\n',
    "esm-branch.mts": 'import { ok } from "#helper";\nexport const x = ok;\n',
    "cjs-branch.cjs": 'const h = require("#helper");\nmodule.exports = h;\n',
    "cjs-ok.cjs": 'const h = require("#cjs-ok");\nmodule.exports = h;\n',
    "typed-value.mts": 'import { apps } from "#typed-split";\nexport const x = apps;\n',
    "typed-only.mts": 'import type { apps } from "#typed-split";\nexport type X = typeof apps;\n',
    "erased.mts": 'import { apps } from "#typed-split";\nexport type X = typeof apps;\n',
    "decl.d.mts": 'import { apps } from "#typed-split";\nexport type X = typeof apps;\n',
    "cts-static.cts": 'import { apps } from "#cts-split";\nexport const x = apps;\n',
    "cts-dynamic.cts": 'export const load = () => import("#cts-split");\n',
    "mts-req-live.mts": 'import helper = require("#req-split");\nexport const x = helper.apps;\n',
    "mts-req-erased.mts": 'import helper = require("#req-split");\nexport type X = typeof helper;\n',
    "cts-mode-import.cts": 'import type { apps } from "#mode-import-ok" with { "resolution-mode": "import" };\nexport type X = typeof apps;\n',
    "mts-mode-require.mts": 'import type { apps } from "#mode-require-ok" with { "resolution-mode": "require" };\nexport type X = typeof apps;\n',
    "cts-preserve-import.cts": 'import { apps } from "#req-split";\nexport const x = apps;\n',
    "cts-preserve-req.cts": 'import helper = require("#req-split");\nexport const x = helper.apps;\n',
    "rebased-req.mjs": 'import { createRequire } from "node:module";\nconst load = createRequire(new URL("./packages/worker/package.json", import.meta.url));\nexport const x = load("#helper");\n',
    "self-url-req.mjs": 'import { createRequire } from "node:module";\nimport { fileURLToPath } from "node:url";\nconst load = createRequire(fileURLToPath(import.meta.url));\nexport const x = load("./generated/holon-sh/index.cjs");\n',
    "mts-runtime-req.mts": 'import { createRequire } from "node:module";\nimport { fileURLToPath } from "node:url";\nconst load = createRequire(fileURLToPath(import.meta.url));\nexport const x = load("#runtime-helper");\n',
    "cts-runtime-req.cts": 'import { createRequire } from "node:module";\nconst load = createRequire(__filename);\nexport const x = load("./generated/holon-sh/index.cjs");\n',
    "cts-shadowed-req.cts": 'import { createRequire } from "node:module";\nconst load = createRequire(__filename);\nexport const meta = load("./package.json");\nexport function startWorker() {\n  const load = createRequire("./packages/worker/package.json");\n  return load("#holon-sh");\n}\n',
    "cts-bare-req.cts": 'import { createRequire } from "node:module";\nconst load = createRequire(__filename);\nexport const log = load("@app/logger");\n',
    "switch-var-shadow.cjs": 'const target = "./generated/holon-sh/index.cjs";\nfunction run(k) {\n  switch (k) {\n    case 1: var target = "./helper.cjs"; break;\n    default: var target = "./helper.cjs";\n  }\n  return require(target);\n}\nmodule.exports = { target, run };\n',
    "static-block-inner.cjs": 'const target = "./generated/holon-sh/index.cjs";\nclass C {\n  static {\n    var target = "./helper.cjs";\n    require(target);\n  }\n}\nmodule.exports = { target, C };\n',
    "static-block-outer.cjs": 'const target = "./generated/holon-sh/index.cjs";\nclass C {\n  static { var target = "./helper.cjs"; }\n  load() { return require(target); }\n}\nmodule.exports = C;\n',
    "catch-shadow.cjs": 'const target = "./generated/holon-sh/index.cjs";\nfunction run() {\n  try {} catch ({ target }) { void target; }\n  return require(target);\n}\nmodule.exports = run;\n',
    "param-default.cjs": 'const target = "./generated/holon-sh/index.cjs";\nfunction start(client = require(target)) {\n  var target = "./helper.cjs";\n  return client;\n}\nmodule.exports = start;\n',
    "computed-method.cjs": 'const target = "./generated/holon-sh/index.cjs";\nclass C {\n  [require(target)]() {\n    var target = "./helper.cjs";\n    return target;\n  }\n}\nmodule.exports = C;\n',
    "es5-dyn.mts": 'const name = "#typed-split";\nexport const load = () => import(name);\n',
    "path-existing.ts": 'import { existing } from "@app/existing";\nexport const x = existing;\n',
    "path-fallback.ts": 'import { apps } from "@app/index.mjs";\nexport const x = apps;\n',
    "packages/worker/package.json": '{"type":"module","imports":{"#holon-sh":"./generated/holon-sh/index.mjs"}}',
    "packages/worker/generated/holon-sh/index.mjs": "export const apps = {};\n",
    "packages/worker/index.js": 'import { apps } from "#holon-sh";\nexport const x = apps;\n',
  });
  const check = file => {
    const list = join(tooling, "files.json");
    writeFileSync(list, JSON.stringify([join(app, file)]));
    const targets = [{ target: "ts", pkg: "#holon-sh", dir: join(app, "generated", "holon-sh") }];
    const flags = ["--permission", "--disallow-code-generation-from-strings", `--allow-fs-read=${tooling}`, `--allow-fs-read=${app}`, "--experimental-vm-modules", "--no-warnings"];
    const { status, stdout, stderr } = spawnSync(process.execPath, [...flags, join(tooling, "runner.mjs"), app, list, "--client-imports", JSON.stringify(targets)], { encoding: "utf8" });
    assert.equal(status, 0, stderr);
    return JSON.parse(stdout);
  };
  assert.deepEqual(check("ok.js"), {});
  assert.deepEqual(check("direct.js"), { target: "ts" });
  assert.deepEqual(check("alias.js"), { target: "ts" });
  assert.deepEqual(check("esm-branch.mts"), {});
  assert.deepEqual(check("cjs-branch.cjs"), { target: "ts" });
  assert.deepEqual(check("cjs-ok.cjs"), {});
  assert.deepEqual(check("typed-value.mts"), { target: "ts" });
  assert.deepEqual(check("typed-only.mts"), {});
  assert.deepEqual(check("erased.mts"), {});
  assert.deepEqual(check("decl.d.mts"), {});
  assert.deepEqual(check("cts-static.cts"), {});
  assert.deepEqual(check("cts-dynamic.cts"), { target: "ts" });
  assert.deepEqual(check("mts-req-live.mts"), { target: "ts" });
  assert.deepEqual(check("mts-req-erased.mts"), {});
  assert.deepEqual(check("rebased-req.mjs"), {});
  assert.deepEqual(check("self-url-req.mjs"), { target: "ts" });
  assert.deepEqual(check("mts-runtime-req.mts"), {});
  assert.deepEqual(check("cts-runtime-req.cts"), { target: "ts" });
  assert.deepEqual(check("cts-shadowed-req.cts"), {});
  assert.deepEqual(check("cts-bare-req.cts"), {});
  assert.deepEqual(check("switch-var-shadow.cjs"), {});
  assert.deepEqual(check("static-block-inner.cjs"), {});
  assert.deepEqual(check("static-block-outer.cjs"), { target: "ts" });
  assert.deepEqual(check("catch-shadow.cjs"), { target: "ts" });
  assert.deepEqual(check("param-default.cjs"), { target: "ts" });
  assert.deepEqual(check("computed-method.cjs"), { target: "ts" });
  assert.deepEqual(check("cts-mode-import.cts"), {});
  assert.deepEqual(check("mts-mode-require.mts"), {});
  assert.deepEqual(check("path-existing.ts"), {});
  assert.deepEqual(check("path-fallback.ts"), { target: "ts" });
  assert.deepEqual(check("packages/worker/index.js"), {});
  writeFileSync(join(app, "tsconfig.json"), JSON.stringify({ compilerOptions: { module: "NodeNext", moduleResolution: "NodeNext", target: "ES5", verbatimModuleSyntax: true, noEmit: true } }));
  assert.deepEqual(check("erased.mts"), { target: "ts" });
  assert.deepEqual(check("decl.d.mts"), {});
  assert.deepEqual(check("es5-dyn.mts"), { target: "ts" });
  writeFileSync(join(app, "tsconfig.json"), JSON.stringify({ compilerOptions: { module: "Preserve", noEmit: true } }));
  assert.deepEqual(check("cts-preserve-import.cts"), {});
  assert.deepEqual(check("cts-preserve-req.cts"), { target: "ts" });
});
