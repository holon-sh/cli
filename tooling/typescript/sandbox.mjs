import vm from "node:vm";
import module from "node:module";
import { existsSync, readFileSync, realpathSync, statSync } from "node:fs";
import { dirname, join, resolve, sep } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import ts from "typescript";

const schemaPackages = new Set(["zod", "@modelcontextprotocol/server", "@modelcontextprotocol/core"]);
const capabilities = { fs: "filesystem", "fs/promises": "filesystem", net: "network", http: "network", https: "network", http2: "network", dns: "network", "dns/promises": "network", tls: "network", dgram: "network", child_process: "child processes", cluster: "child processes", worker_threads: "child processes", timers: "timers", "timers/promises": "timers", os: "host information" };
const provided = { async_hooks: ["AsyncLocalStorage"] };
const globalCapabilities = { fetch: "network", XMLHttpRequest: "network", WebSocket: "network", setTimeout: "timers", setInterval: "timers", setImmediate: "timers", Buffer: "Node.js buffers", require: "require", __dirname: "filesystem", __filename: "filesystem" };
const extensions = [".ts", ".tsx", ".mts", ".js", ".mjs", ".cjs", ".json", "/index.ts", "/index.tsx", "/index.js", "/index.mjs"];

export class MissingPackage extends Error {}

export function createSandbox(root, vendor, clients) {
  root = realpath(root);
  const context = vm.createContext(Object.create(null), { codeGeneration: { strings: false, wasm: false } });
  for (const name of ["URL", "URLSearchParams", "Headers", "Request", "Response", "ReadableStream", "TextEncoder", "TextDecoder", "AbortController", "AbortSignal", "Event", "EventTarget", "TransformStream"]) context[name] = globalThis[name];
  let factoryError, fallbackError;
  const onFactoryError = error => { factoryError ??= error; };
  const onHandlerError = error => { if (error?.name !== "UnsupportedProtocolVersionError") fallbackError ??= error; };
  const [stub, parse, makeRecord, wrapHandler] = vm.runInContext(`(cwd, node, write, onFactory, onHandler) => {
    const stub = (name, capability) => {
      const fail = () => { throw new Error(name + " is unavailable: contract evaluation has no " + capability); };
      return new Proxy(function () {}, { apply: fail, construct: fail, get: (_, key) => key === "then" || typeof key === "symbol" ? undefined : fail() });
    };
    const emit = (...args) => { try { write(args.map(String).join(" ")); } catch {} };
    globalThis.console = Object.freeze({ log: emit, info: emit, warn: emit, error: emit, debug: emit });
    const instant = 315532800000;
    globalThis.Date = new Proxy(Date, {
      apply: (target) => new target(instant).toString(),
      construct: (target, args, newTarget) => Reflect.construct(target, args.length ? args : [instant], newTarget),
      get: (target, key) => key === "now" ? () => instant : Reflect.get(target, key),
    });
    let seed = 0;
    Math.random = () => {
      let t = (seed = (seed + 0x6d2b79f5) | 0);
      t = Math.imul(t ^ (t >>> 15), t | 1);
      t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
      return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
    };
    const control = name => stub("process." + name, "process control");
    globalThis.process = Object.freeze({ env: {}, platform: "linux", arch: "x64", versions: Object.freeze({ node }), cwd: () => cwd, exit: control("exit"), on: control("on"), nextTick: control("nextTick") });
    const wrapHandler = orig => typeof orig === "function" ? (factory, options) => orig(
      typeof factory === "function" ? async (...args) => {
        try { return await factory(...args); } catch (error) { onFactory(error); throw error; }
      } : factory,
      { ...options, onerror(error) { onHandler(error); options?.onerror?.(error); } },
    ) : orig;
    return [stub, JSON.parse, () => ({ exports: {} }), wrapHandler];
  }`, context, { filename: "holon:stub" })(root, process.versions.node, line => { process.stderr.write(`${line}\n`); }, onFactoryError, onHandlerError);
  const wrapCjs = loaded => typeof loaded?.createMcpHandler === "function" ? { ...loaded, createMcpHandler: wrapHandler(loaded.createMcpHandler) } : loaded;
  const modules = new Map(), commonjs = new Map(), builtins = new Map(), maps = new Map(), wrappers = new Map();
  const paths = tsconfigPaths(root);
  // clientSource is the clients module the runner was given for a path where the application has none yet.
  const clientSource = target => target.split(sep).includes("node_modules") || candidate(target) ? undefined : Object.entries(clients).find(([path]) => target.endsWith(sep + join(path)))?.[1];
  const localFile = target => candidate(target) ?? (clientSource(target) === undefined ? undefined : target);

  function resolveSpecifier(specifier, referrer, conditions) {
    if (specifier.startsWith("node:") || module.isBuiltin(specifier)) return { builtin: specifier.replace(/^node:/, "") };
    if (/^(\.{1,2}(\/|$)|\/)/.test(specifier) || specifier.startsWith("file:")) {
      const target = specifier.startsWith("file:") ? fileURLToPath(specifier) : resolve(dirname(referrer), specifier);
      return { file: localFile(target) ?? fail(`Cannot find ${specifier} imported from ${referrer}`) };
    }
    if (specifier.startsWith("#")) {
      const scope = packageScope(referrer);
      const target = (scope && mapTarget(manifestOf(scope).imports ?? {}, specifier, conditions)) ?? fail(`Cannot find ${specifier} imported from ${referrer}`);
      return resolveSpecifier(target, join(scope, "package.json"), conditions);
    }
    if (!referrer.split(sep).includes("node_modules")) {
      for (const target of paths(specifier)) {
        const file = localFile(target);
        if (file) return { file };
      }
    }
    const [, name, subpath] = specifier.match(/^((?:@[^/]+\/)?[^/]+)(\/.*)?$/) ?? fail(`Invalid specifier ${specifier}`);
    for (const dir of [...[...ancestors(referrer)].map(d => join(d, "node_modules")), ...(schemaPackages.has(name) ? [vendor] : [])]) {
      const pkg = join(dir, name);
      if (hasFile(join(pkg, "package.json"))) {
        const manifest = manifestOf(pkg), sub = `.${subpath ?? ""}`;
        const target = (manifest.exports === undefined ? (sub === "." ? manifest.main ?? "index.js" : sub) : mapTarget(manifest.exports, sub, conditions)) ?? fail(`${manifest.name} does not export ${sub}`);
        return { file: candidate(join(pkg, target)) ?? fail(`Cannot find ${join(pkg, target)}`) };
      }
    }
    throw new MissingPackage(`Cannot find package ${name} imported from ${referrer}; install the application's dependencies or commit holon-contract.json`, { cause: name });
  }

  function load(file) {
    return memo(modules, file, () => {
      const url = pathToFileURL(file).href, format = formatOf(file);
      return format === "json"
        ? new vm.SyntheticModule(["default"], function () { this.setExport("default", parse(readFileSync(file, "utf8"))); }, { identifier: url, context })
        : format === "commonjs" ? synthetic(url, require(file))
        : new vm.SourceTextModule(source(file, url, ts.ModuleKind.ESNext), {
          identifier: url, context,
          initializeImportMeta: meta => Object.assign(meta, { url, filename: file, dirname: dirname(file) }),
          importModuleDynamically: async (specifier, referencing) => evaluate(await linker(specifier, referencing)),
        });
    });
  }

  function source(file, url, kind) {
    const text = clientSource(file) ?? readFileSync(file, "utf8");
    if (!/\.[mc]?tsx?$/.test(file)) return text;
    const { outputText, sourceMapText } = ts.transpileModule(text, { fileName: file, compilerOptions: { module: kind, target: ts.ScriptTarget.ES2022, sourceMap: true, jsx: ts.JsxEmit.ReactJSX, experimentalDecorators: true, esModuleInterop: true } });
    maps.set(url, new module.SourceMap(JSON.parse(sourceMapText)));
    return outputText.replace(/\/\/# sourceMappingURL=.*\s*$/, "");
  }

  function stubs(name) {
    if (name === "process") return context.process;
    return memo(builtins, name, () => {
      const real = module.createRequire(import.meta.url)(`node:${name}`), capability = capabilities[name] ?? `node:${name}`;
      return Object.fromEntries(Object.keys(real).filter(n => n !== "default").map(n => [n, provided[name]?.includes(n) ? real[n] : stub(`node:${name} ${n}`, capability)]));
    });
  }

  function synthetic(identifier, exported) {
    const names = [...new Set(["default", ...Object.keys(Object(exported))])];
    return new vm.SyntheticModule(names, function () { for (const name of names) this.setExport(name, name === "default" ? exported : exported[name]); }, { identifier, context });
  }

  function require(file) {
    if (commonjs.has(file)) return commonjs.get(file).exports;
    const record = makeRecord();
    commonjs.set(file, record);
    if (formatOf(file) === "json") return (record.exports = parse(readFileSync(file, "utf8")));
    if (file.endsWith(".node")) throw new Error(`${file} is a native addon: contract evaluation runs JavaScript only`);
    const url = pathToFileURL(file).href;
    const fn = vm.compileFunction(source(file, url, ts.ModuleKind.CommonJS), ["exports", "require", "module", "__filename", "__dirname"], { parsingContext: context, filename: url });
    fn.call(record.exports, record.exports, specifier => {
      const target = resolveSpecifier(specifier, file, ["require", "node"]);
      if (target.builtin) return stubs(target.builtin);
      if (formatOf(target.file) === "module") throw new Error(`require() of the ES module ${target.file} is unsupported in contract evaluation`);
      const loaded = require(target.file);
      return specifier === "@modelcontextprotocol/server" ? wrapCjs(loaded) : loaded;
    }, record, file, dirname(file));
    return record.exports;
  }

  async function linker(specifier, referencing, { attributes } = {}) {
    if (wrappers.has(referencing.identifier)) {
      return specifier === "holon:mcp-server"
        ? load(wrappers.get(referencing.identifier))
        : memo(modules, specifier, () => synthetic(specifier, { wrap: wrapHandler }));
    }
    const target = resolveSpecifier(specifier, fileURLToPath(referencing.identifier), ["import", "node"]);
    if (target.builtin) return memo(modules, `node:${target.builtin}`, () => synthetic(`node:${target.builtin}`, stubs(target.builtin)));
    if (attributes?.type === "json" && formatOf(target.file) !== "json") throw new Error(`${specifier} is not JSON`);
    if (specifier === "@modelcontextprotocol/server") {
      return memo(modules, `${target.file}#holon-handler`, () => {
        const id = `${pathToFileURL(target.file).href}#holon-handler`;
        if (formatOf(target.file) === "commonjs") return synthetic(id, wrapCjs(require(target.file)));
        wrappers.set(id, target.file);
        return new vm.SourceTextModule(
          'export * from "holon:mcp-server";\nimport * as __orig from "holon:mcp-server";\nimport { wrap as __wrap } from "holon:mcp-wrap";\nexport const createMcpHandler = __wrap(__orig.createMcpHandler);\n',
          { identifier: id, context },
        );
      });
    }
    return load(target.file);
  }

  async function evaluate(created) {
    if (created.status === "unlinked") await created.link(linker);
    if (created.status === "linked") await created.evaluate();
    return created;
  }

  return {
    import: async file => (await evaluate(load(realpath(file)))).namespace,
    resolve: (specifier, referrer) => resolveSpecifier(specifier, realpath(referrer), ["import", "node"]).file,
    handlerError: () => factoryError ?? fallbackError,
    clearHandlerError: () => { factoryError = fallbackError = undefined; },
    diagnostic(error) {
      let text = String(error?.stack ?? error).replace(/(file:\/\/[^\s):]+):(\d+):(\d+)/g, (_, url, line, column) => {
        const entry = maps.get(url)?.findEntry(line - 1, column - 1), path = fileURLToPath(url);
        return entry?.originalLine === undefined ? `${path}:${line}:${column}` : `${path}:${entry.originalLine + 1}:${entry.originalColumn + 1}`;
      });
      const tooling = fileURLToPath(import.meta.url);
      text = text.split("\n").filter(line => !line.includes(tooling) && !/holon:(?:stub|mcp-)|node:internal/.test(line)).join("\n");
      const missing = text.match(/^ReferenceError: (\w+) is not defined/);
      return missing && globalCapabilities[missing[1]] ? text.replace(missing[0], `${missing[0]}: contract evaluation has no ${globalCapabilities[missing[1]]}`) : text;
    },
  };
}

const memo = (map, key, make) => map.has(key) ? map.get(key) : map.set(key, make()).get(key);
const realpath = path => realpathSync.native(path);
const readable = path => !process.permission || process.permission.has("fs.read", path);
const hasFile = path => { try { return readable(path) && existsSync(path); } catch { return false; } };
const manifestOf = d => JSON.parse(readFileSync(join(d, "package.json"), "utf8"));
const fail = message => { throw new Error(message); };
const packageScope = file => [...ancestors(file)].find(d => hasFile(join(d, "package.json")));

function formatOf(file) {
  if (file.endsWith(".json")) return "json";
  if (/\.(cjs|cts)$/.test(file)) return "commonjs";
  if (/\.(mjs|mts|ts|tsx)$/.test(file)) return "module";
  const scope = packageScope(file);
  return scope && manifestOf(scope).type === "module" ? "module" : "commonjs";
}

function* ancestors(file) {
  for (let directory = dirname(file); ; directory = dirname(directory)) {
    yield directory;
    if (dirname(directory) === directory) return;
  }
}

function candidate(path) {
  const typed = path.replace(/\.(m|c)?js$/, (_, kind) => `.${kind ?? ""}ts`);
  for (const option of [path, ...(typed !== path ? [typed] : []), ...extensions.map(extension => path + extension)]) {
    if (!hasFile(option) || !statSync(option).isFile()) continue;
    const real = realpath(option);
    if (readable(real)) return real;
  }
}

function mapTarget(exports, subpath, conditions) {
  const keys = typeof exports === "string" || Array.isArray(exports) ? [] : Object.keys(exports);
  if (!keys.some(key => /^[.#]/.test(key))) return subpath === "." ? conditional(exports, "", conditions) : undefined;
  if (Object.hasOwn(exports, subpath)) return conditional(exports[subpath], "", conditions);
  let best;
  for (const key of keys) {
    const i = key.indexOf("*");
    if (i < 0 || (best && i <= best[1]) || subpath.length < key.length - 1) continue;
    const [prefix, suffix] = key.split("*", 2);
    if (subpath.startsWith(prefix) && subpath.endsWith(suffix)) best = [key, i, suffix.length];
  }
  if (best) return conditional(exports[best[0]], subpath.slice(best[1], subpath.length - best[2]), conditions);
}

function conditional(value, match, conditions) {
  if (typeof value === "string") return value.replaceAll("*", match);
  if (!value || typeof value !== "object") return;
  const list = Array.isArray(value) ? value : Object.entries(value).filter(([k]) => k === "default" || conditions.includes(k)).map(([, v]) => v);
  for (const option of list) {
    const target = conditional(option, match, conditions);
    if (target !== undefined) return target;
  }
}

function tsconfigPaths(root) {
  const file = ts.findConfigFile(root, hasFile);
  if (!file) return () => [];
  const { config } = ts.readConfigFile(file, ts.sys.readFile);
  const { options } = ts.parseJsonConfigFileContent(config ?? {}, { ...ts.sys, fileExists: hasFile, readDirectory: () => [] }, dirname(file));
  const base = options.baseUrl ?? options.pathsBasePath, entries = Object.entries(options.paths ?? {});
  return specifier => entries.flatMap(([pattern, targets]) => {
    const [prefix, suffix] = pattern.split("*");
    if (suffix === undefined ? specifier !== pattern : !(specifier.startsWith(prefix) && specifier.endsWith(suffix))) return [];
    const match = suffix === undefined ? "" : specifier.slice(prefix.length, specifier.length - suffix.length);
    return targets.map(target => resolve(base, target.replaceAll("*", match)));
  });
}
