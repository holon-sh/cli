// Run an application's MCP server in a capability-stripped Worker and record its catalog lists.
//
// Node's own module.registerHooks resolves packages (including exports/imports and CommonJS),
// transpiles TypeScript with source maps, falls back to vendored Zod/MCP SDK or virtual empty
// clients, and replaces node: builtins with capability stubs (except AsyncLocalStorage).
import { Client, StreamableHTTPClientTransport } from "@modelcontextprotocol/client";
import { existsSync, readFileSync, realpathSync, statSync } from "node:fs";
import module from "node:module";
import { dirname, join, resolve, sep } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { isMainThread, parentPort, Worker, workerData } from "node:worker_threads";
import ts from "typescript";

const schemaPackages = new Set(["zod", "@modelcontextprotocol/server", "@modelcontextprotocol/core"]);
const capabilities = { fs: "filesystem", "fs/promises": "filesystem", net: "network", http: "network", https: "network", http2: "network", dns: "network", "dns/promises": "network", tls: "network", dgram: "network", child_process: "child processes", cluster: "child processes", worker_threads: "child processes", timers: "timers", "timers/promises": "timers", os: "host information" };
const globalCapabilities = { fetch: "network", XMLHttpRequest: "network", WebSocket: "network", setTimeout: "timers", setInterval: "timers", setImmediate: "timers" };
const extensions = [".ts", ".tsx", ".mts", ".js", ".mjs", ".cjs", ".json", "/index.ts", "/index.tsx", "/index.js", "/index.mjs"];
const anything = { "~standard": { version: 1, vendor: "holon", validate: value => ({ value }) } };

if (isMainThread) {
  process.env.TZ = "UTC";
  const [root, entry, extensionsJSON, clientsJSON, ...methods] = process.argv.slice(2);
  const vendor = join(dirname(realpathSync(process.argv[1])), "vendor", "node_modules");
  const worker = new Worker(new URL(import.meta.url), {
    workerData: { root: realpathSync(resolve(root)), entry, vendor, clients: JSON.parse(clientsJSON) },
    env: { TZ: "UTC" }, stdout: true,
  });
  worker.stdout.pipe(process.stderr);
  const pending = new Map();
  let readyResolve, nextId = 1;
  const ready = new Promise(r => { readyResolve = r; });
  worker.on("message", msg => {
    if ("ready" in msg || "diagnostic" in msg) readyResolve(msg);
    else if (pending.has(msg.id)) pending.get(msg.id)(msg);
  });
  worker.on("error", err => readyResolve({ diagnostic: `${entry}: ${err.stack ?? err}` }));
  const result = await (async () => {
    const init = await ready;
    if (init.diagnostic) return init;
    const client = new Client({ name: "holon-contract", version: "1" }, { capabilities: { extensions: JSON.parse(extensionsJSON) }, versionNegotiation: { mode: "auto" } });
    try {
      await client.connect(new StreamableHTTPClientTransport(new URL("http://holon-contract/mcp"), {
        fetch: async (url, req) => {
          if (req?.method === "GET") return new Response(null, { status: 405 });
          const id = nextId++;
          const body = req?.body == null ? undefined : typeof req.body === "string" ? req.body : await new Response(req.body).text();
          return await new Promise((resolveRes, rejectRes) => {
            pending.set(id, msg => {
              pending.delete(id);
              if (msg.error) rejectRes(new Error(msg.error));
              else resolveRes(new Response(msg.body, { status: msg.status, headers: msg.headers }));
            });
            worker.postMessage({ id, url: String(url), method: req?.method, headers: Object.fromEntries(new Headers(req?.headers)), body });
          });
        },
      }));
      const lists = {};
      for (const method of methods) {
        try {
          const pages = [];
          for (let cursor; pages.length === 0 || cursor; cursor = pages.at(-1).nextCursor) {
            pages.push(await client.request({ method, params: cursor ? { cursor } : {} }, anything));
          }
          lists[method] = { pages };
        } catch (error) {
          lists[method] = { error: String(error?.message ?? error) };
        }
      }
      return { serverInfo: client.getServerVersion(), capabilities: client.getServerCapabilities() ?? {}, lists };
    } finally {
      await client.close().catch(() => {});
      worker.postMessage({ close: true });
      await worker.terminate();
    }
  })();
  if (result.diagnostic) process.stderr.write(`${result.diagnostic}\n${result.missing ? `${result.missing}\n` : ""}`, () => process.exit(result.missing ? 3 : 2));
  else process.stdout.write(JSON.stringify(result), () => process.exit(0));
} else {
  process.setSourceMapsEnabled(true);
  const { root, entry, vendor, clients } = workerData;
  const selfPath = fileURLToPath(import.meta.url);
  const realRequire = module.createRequire(import.meta.url);
  const vendorURL = pathToFileURL(join(vendor, "_.mjs")).href;
  const generated = new Map(), builtins = new Map();
  const paths = tsconfigPaths(root);
  class MissingPackage extends Error {}

  const stub = (name, capability) => {
    const fail = () => { throw new Error(`${name} is unavailable: contract evaluation has no ${capability}`); };
    return new Proxy(function () {}, { apply: fail, construct: fail, get: (_, key) => key === "then" || typeof key === "symbol" ? undefined : fail() });
  };
  const control = name => stub(`process.${name}`, "process control");
  const frozenProcess = Object.freeze({ env: Object.freeze({}), platform: "linux", arch: "x64", versions: Object.freeze({ node: process.versions.node }), cwd: () => root, exit: control("exit"), on: control("on"), nextTick: control("nextTick") });
  let bypassing = false;
  const stubBuiltin = name => {
    if (name === "process") return frozenProcess;
    if (!builtins.has(name)) {
      bypassing = true;
      let real;
      try { real = realRequire(`node:${name}`); } finally { bypassing = false; }
      const cap = capabilities[name] ?? `node:${name}`;
      builtins.set(name, Object.fromEntries(Object.keys(real).filter(k => k !== "default").map(k => [k, name === "async_hooks" && k === "AsyncLocalStorage" ? real[k] : stub(`node:${name} ${k}`, cap)])));
    }
    return builtins.get(name);
  };
  globalThis[Symbol.for("holon.builtin")] = stubBuiltin;

  const candidate = path => {
    const typed = path.replace(/\.(m|c)?js$/, (_, kind) => `.${kind ?? ""}ts`);
    for (const option of [path, ...(typed !== path ? [typed] : []), ...extensions.map(ext => path + ext)]) {
      if (existsSync(option) && statSync(option).isFile()) return realpathSync(option);
    }
  };
  const emptyClient = target => {
    const key = Object.keys(clients).find(p => target.endsWith(sep + join(p)));
    if (key === undefined || target.split(sep).includes("node_modules")) return;
    const url = pathToFileURL(target).href;
    generated.set(url, clients[key]);
    return url;
  };
  const tryTarget = target => {
    const file = candidate(target);
    if (file) return { url: pathToFileURL(file).href, shortCircuit: true };
    const virtual = emptyClient(target);
    if (virtual) return { url: virtual, format: "module", shortCircuit: true };
  };
  const diagnostic = error => String(error?.stack ?? error)
    .replace(/file:\/\/[^\s):]+/g, url => fileURLToPath(url))
    .split("\n")
    .filter(line => !line.includes(selfPath) && !/holon:|node:internal/.test(line))
    .join("\n");

  function resolveHook(specifier, context, nextResolve) {
      if (bypassing) return nextResolve(specifier, context);
      if (specifier.startsWith("holon-from:")) {
        const [, from, inner] = specifier.match(/^holon-from:([^|]+)\|(.+)$/);
        return resolveHook(inner, { ...context, parentURL: from }, nextResolve);
      }
      if (specifier.startsWith("node:") || module.isBuiltin(specifier)) {
        return { url: `holon-builtin:${specifier.replace(/^node:/, "")}`, format: "module", shortCircuit: true };
      }
      const parent = context.parentURL?.startsWith("file:") ? fileURLToPath(context.parentURL) : "";
      if (parent && !parent.split(sep).includes("node_modules")) {
        for (const target of paths(specifier)) {
          const hit = tryTarget(target);
          if (hit) return hit;
        }
      }
      try {
        return nextResolve(specifier, context);
      } catch (err) {
        if (!["ERR_MODULE_NOT_FOUND", "ERR_UNSUPPORTED_DIR_IMPORT", "MODULE_NOT_FOUND"].includes(err.code)) throw err;
        if (err.url?.startsWith("file:")) {
          const hit = tryTarget(fileURLToPath(err.url));
          if (hit) return hit;
        }
        if (/^(\.{1,2}(\/|$)|\/)/.test(specifier) || specifier.startsWith("file:")) {
          const target = specifier.startsWith("file:") ? fileURLToPath(specifier) : resolve(dirname(parent), specifier);
          const hit = tryTarget(target);
          if (hit) return hit;
        }
        const [, name] = specifier.match(/^((?:@[^/]+\/)?[^/]+)/) ?? [];
        if (name && !specifier.startsWith("#")) {
          if (schemaPackages.has(name) && existsSync(join(vendor, name, "package.json"))) {
            return nextResolve(specifier, { ...context, parentURL: vendorURL });
          }
          throw new MissingPackage(`Cannot find package ${name} imported from ${parent}; install the application's dependencies or commit holon-contract.json`, { cause: name });
        }
        throw err;
      }
  }
  module.registerHooks({
    resolve: resolveHook,
    load(url, context, nextLoad) {
      if (url.startsWith("holon-builtin:")) {
        const name = url.slice("holon-builtin:".length);
        const names = Object.keys(stubBuiltin(name)).filter(k => /^[A-Za-z_$][\w$]*$/.test(k) && k !== "default");
        return { format: "module", source: `const m = globalThis[Symbol.for("holon.builtin")](${JSON.stringify(name)}); export default m; ${names.map(k => `export const ${k} = m[${JSON.stringify(k)}];`).join(" ")}`, shortCircuit: true };
      }
      if (generated.has(url)) return { format: "module", source: generated.get(url), shortCircuit: true };
      if (url.startsWith("file:") && url.endsWith(".node")) throw new Error(`${fileURLToPath(url)} is a native addon: contract evaluation runs JavaScript only`);
      if (url.startsWith("file:") && /\.[mc]?tsx?$/.test(url)) {
        const file = fileURLToPath(url), cjs = file.endsWith(".cts");
        const { outputText } = ts.transpileModule(readFileSync(file, "utf8"), { fileName: file, compilerOptions: { module: cjs ? ts.ModuleKind.CommonJS : ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022, inlineSourceMap: true, jsx: ts.JsxEmit.ReactJSX, experimentalDecorators: true, esModuleInterop: true } });
        return { format: cjs ? "commonjs" : "module", source: outputText, shortCircuit: true };
      }
      return nextLoad(url, context);
    },
  });

  // Freeze clock (1980-01-01T00:00:00Z), randomness (mulberry32), process.env, and forbidden globals.
  const instant = 315532800000;
  globalThis.Date = new Proxy(Date, {
    apply: t => new t(instant).toString(),
    construct: (t, a, nt) => Reflect.construct(t, a.length ? a : [instant], nt),
    get: (t, k) => k === "now" ? () => instant : Reflect.get(t, k),
  });
  let seed = 0;
  Math.random = () => {
    let t = (seed = (seed + 0x6d2b79f5) | 0);
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
  // Eagerly initialize Web APIs before stubbing timers/fetch.
  void [Request, Response, Headers];
  Object.defineProperty(process, "env", { value: frozenProcess.env });
  for (const [name, cap] of Object.entries(globalCapabilities)) {
    Object.defineProperty(globalThis, name, { value: stub(name, cap), configurable: true });
  }

  try {
    const file = realpathSync(join(root, entry));
    const fileURL = pathToFileURL(file).href;
    const exported = (await import(fileURL)).default;
    let handler = exported;
    if (typeof exported?.fetch !== "function") {
      if (typeof exported?.registerTool !== "function") throw new Error("the default export is neither a createMcpHandler handler nor an McpServer");
      const { createMcpHandler } = await import(`holon-from:${fileURL}|@modelcontextprotocol/server`);
      handler = createMcpHandler(async () => { await exported.close(); return exported; });
    }
    parentPort.on("message", async msg => {
      if (msg.close) { await handler.close?.().catch(() => {}); return; }
      try {
        const res = await handler.fetch(new Request(msg.url, { method: msg.method, headers: msg.headers, body: msg.body }));
        const body = res.body ? await res.arrayBuffer() : null;
        parentPort.postMessage({ id: msg.id, status: res.status, headers: Object.fromEntries(res.headers), body }, body ? [body] : []);
      } catch (err) {
        parentPort.postMessage({ id: msg.id, error: diagnostic(err) });
      }
    });
    parentPort.postMessage({ ready: true });
  } catch (error) {
    parentPort.postMessage({ diagnostic: `${entry}: ${diagnostic(error)}`, ...(error instanceof MissingPackage && { missing: error.cause }) });
  }
}

function tsconfigPaths(root) {
  const file = ts.findConfigFile(root, ts.sys.fileExists);
  if (!file) return () => [];
  const { config } = ts.readConfigFile(file, ts.sys.readFile);
  const { options } = ts.parseJsonConfigFileContent(config ?? {}, { ...ts.sys, readDirectory: () => [] }, dirname(file));
  const base = options.baseUrl ?? options.pathsBasePath;
  const entries = Object.entries(options.paths ?? {});
  return specifier => entries.flatMap(([pattern, targets]) => {
    const [prefix, suffix = ""] = pattern.split("*"), exact = !pattern.includes("*");
    if (exact ? specifier !== pattern : !(specifier.startsWith(prefix) && specifier.endsWith(suffix))) return [];
    const match = exact ? "" : specifier.slice(prefix.length, specifier.length - suffix.length);
    return targets.map(target => resolve(base, target.replaceAll("*", match)));
  });
}
