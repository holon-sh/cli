import vm from "node:vm";
import module from "node:module";
import util from "node:util";
import { existsSync, readFileSync, realpathSync, statSync } from "node:fs";
import { dirname, join, relative, resolve, sep } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import ts from "typescript";

const mcpServerPackage = "@modelcontextprotocol/server";
const schemaPackages = new Set(["zod", mcpServerPackage, "@modelcontextprotocol/core"]);
const deriveHostPackages = new Set(["typescript/sync", "typescript/ast", "typescript/package.json"]);
const deriveReadOnlyFs = new Set(["existsSync", "readFileSync", "realpathSync", "statSync", "lstatSync", "readdirSync"]);
const capabilities = { fs: "filesystem", "fs/promises": "filesystem", net: "network", http: "network", https: "network", http2: "network", dns: "network", "dns/promises": "network", tls: "network", dgram: "network", child_process: "child processes", cluster: "child processes", worker_threads: "child processes", timers: "timers", "timers/promises": "timers", os: "host information" };
const provided = {
  async_hooks: ["AsyncLocalStorage"],
  url: ["fileURLToPath", "pathToFileURL"],
  path: ["basename", "delimiter", "dirname", "extname", "format", "isAbsolute", "join", "normalize", "parse", "posix", "relative", "sep"],
  "path/posix": ["basename", "delimiter", "dirname", "extname", "format", "isAbsolute", "join", "normalize", "parse", "relative", "sep"],
};
const globalCapabilities = { fetch: "network", XMLHttpRequest: "network", WebSocket: "network", setTimeout: "timers", setInterval: "timers", setImmediate: "timers", Buffer: "Node.js buffers", require: "require", __dirname: "filesystem", __filename: "filesystem" };
const extensions = [".ts", ".tsx", ".mts", ".js", ".mjs", ".cjs", ".json", "/index.ts", "/index.tsx", "/index.js", "/index.mjs"];

export class MissingPackage extends Error {}

export function createSandbox(root, vendor, clients, { signatures, freshClients = false, deriveMode = false } = {}) {
  root = realpath(root);
  vendor = vendor && existsSync(vendor) ? realpath(vendor) : "";
  const context = vm.createContext(Object.create(null), { codeGeneration: { strings: false, wasm: false } });
  for (const name of ["URL", "URLSearchParams", "Headers", "Request", "Response", "ReadableStream", "TextEncoder", "TextDecoder", "AbortController", "AbortSignal", "Event", "EventTarget", "TransformStream"]) context[name] = globalThis[name];
  let factoryError, fallbackError;
  const onFactoryError = error => { factoryError ??= error; };
  const onHandlerError = error => { if (error?.name !== "UnsupportedProtocolVersionError") fallbackError ??= error; };
  const [stub, parse, makeRecord, wrapHandler, wrapCallSites] = vm.runInContext(`(cwd, node, write, onFactory, onHandler) => {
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
    const wrapCallSites = read => (...args) => JSON.parse(read(...args));
    return [stub, JSON.parse, () => ({ exports: {} }), wrapHandler, wrapCallSites];
  }`, context, { filename: "holon:stub" })(root, process.versions.node, line => { process.stderr.write(`${line}\n`); }, onFactoryError, onHandlerError);
  if (signatures !== undefined) {
    context[Symbol.for("holon.signatures")] = parse(typeof signatures === "string" ? signatures : JSON.stringify(signatures));
  }
  const wrapCjs = loaded => typeof loaded?.createMcpHandler === "function" ? { ...loaded, createMcpHandler: wrapHandler(loaded.createMcpHandler) } : loaded;
  const modules = new Map(), commonjs = new Map(), builtins = new Map(), maps = new Map(), wrappers = new Map();
  const vendored = new Set(), undeclared = new Set(), boundaries = new Set([root]);
  const paths = tsconfigPaths(root);
  const toolingUrl = import.meta.url, toolingPath = fileURLToPath(import.meta.url);
  const getCallSites = wrapCallSites((...args) => {
    let frameCount = 10, options;
    if (typeof args[0] === "number") {
      frameCount = args[0];
      options = args[1];
    } else if (args[0] && typeof args[0] === "object") {
      options = args[0];
    }
    const limit = Math.max(0, Math.trunc(frameCount));
    const asked = Math.min(200, Math.max(1, limit + 4));
    const raw = typeof util.getCallSites === "function"
      ? (options ? util.getCallSites(asked, options) : util.getCallSites(asked))
      : [];
    const mapped = [];
    for (const site of raw) {
      const name = site.scriptName;
      if (name === toolingUrl || name === toolingPath || name === "holon:stub") continue;
      let lineNumber = site.lineNumber;
      let columnNumber = site.columnNumber ?? site.column ?? 0;
      const entry = maps.get(name)?.findEntry(lineNumber - 1, columnNumber - 1);
      if (entry?.originalLine !== undefined) {
        lineNumber = entry.originalLine + 1;
        columnNumber = entry.originalColumn + 1;
      }
      mapped.push({
        functionName: site.functionName,
        scriptId: site.scriptId,
        scriptName: name,
        lineNumber,
        columnNumber,
        column: columnNumber,
      });
      if (mapped.length >= limit) break;
    }
    return JSON.stringify(mapped);
  });
  // clientSource is the clients module the runner was given for a path where the application has none yet,
  // or freshly generated clients that supersede stale on-disk files during topological extraction.
  const clientSource = target => {
    if (inNodeModules(target)) return undefined;
    const rel = relative(root, target).split(sep).join("/");
    const hit = Object.hasOwn(clients, rel)
      ? clients[rel]
      : Object.entries(clients).find(([p]) => target.endsWith(sep + join(p)))?.[1];
    if (hit === undefined) return undefined;
    return freshClients || !candidate(target) ? hit : undefined;
  };
  const localFile = target => {
    if (freshClients && clientSource(target) !== undefined) return target;
    return candidate(target) ?? (clientSource(target) === undefined ? undefined : target);
  };

  function resolveSpecifier(specifier, referrer, conditions, track = true) {
    const resolved = classifySpecifier(specifier, referrer, paths, conditions, localFile);
    if (resolved.missing) fail(resolved.missing);
    if (!resolved.name) return resolved;
    const { name, subpath, referrer: from } = resolved;
    const found = resolvePackage(from, name, subpath, conditions, vendor && schemaPackages.has(name) ? [vendor] : []);
    if (!found) throw new MissingPackage(`Cannot find package ${name} imported from ${from}; install the application's dependencies or commit holon-contract.json`, { cause: name });
    if (!inNodeModules(found.file)) boundaries.add(found.pkg);
    if (vendor && !from.startsWith(vendor + sep) && found.dir === vendor) vendored.add(name);
    else if (track && name === mcpServerPackage && !inNodeModules(from) && !(vendor && from.startsWith(vendor + sep))) {
      const problem = undeclaredIn(from, name, boundaries);
      if (problem) undeclared.add(problem);
    }
    return { file: found.file };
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
      let overrides;
      if (name === "util") {
        overrides = { getCallSites };
      } else if (name === "path" || name === "path/posix") {
        overrides = { resolve: (...parts) => resolve(root, ...parts) };
      } else if (deriveMode && name === "fs") {
        overrides = Object.fromEntries([...deriveReadOnlyFs].filter(k => k in real).map(k => [k, real[k]]));
      } else if (deriveMode && name === "module") {
        overrides = {
          createRequire: from => {
            const fromFile = typeof from === "string" && from.startsWith("file:") ? fileURLToPath(from) : String(from);
            const req = module.createRequire(fromFile);
            const restricted = spec => {
              if (!deriveHostPackages.has(spec)) fail(`module ${spec} is unavailable during signature derivation`);
              return req(spec);
            };
            restricted.resolve = spec => {
              if (!deriveHostPackages.has(spec)) fail(`module ${spec} is unavailable during signature derivation`);
              return req.resolve(spec);
            };
            return restricted;
          },
        };
      }
      const keys = new Set([...Object.keys(real).filter(n => n !== "default"), ...Object.keys(overrides ?? {})]);
      return Object.fromEntries([...keys].map(n => [n, overrides && Object.hasOwn(overrides, n) ? overrides[n] : provided[name]?.includes(n) ? real[n] : stub(`node:${name} ${n}`, capability)]));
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
      if (deriveMode && deriveHostPackages.has(specifier)) {
        resolveSpecifier(specifier, file, ["require", "node"], false);
        return module.createRequire(file)(specifier);
      }
      const target = resolveSpecifier(specifier, file, ["require", "node"]);
      if (target.builtin) return stubs(target.builtin);
      if (formatOf(target.file) === "module") throw new Error(`require() of the ES module ${target.file} is unsupported in contract evaluation`);
      const loaded = require(target.file);
      return specifier === mcpServerPackage ? wrapCjs(loaded) : loaded;
    }, record, file, dirname(file));
    return record.exports;
  }

  async function linker(specifier, referencing, { attributes } = {}) {
    if (wrappers.has(referencing.identifier)) {
      return specifier === "holon:mcp-server"
        ? load(wrappers.get(referencing.identifier))
        : memo(modules, specifier, () => synthetic(specifier, { wrap: wrapHandler }));
    }
    if (deriveMode && deriveHostPackages.has(specifier)) {
      const target = resolveSpecifier(specifier, fileURLToPath(referencing.identifier), ["import", "node"], false);
      const id = `${pathToFileURL(target.file).href}#derive-host`;
      if (!modules.has(id)) {
        const loaded = formatOf(target.file) === "json"
          ? parse(readFileSync(target.file, "utf8"))
          : await import(pathToFileURL(target.file).href);
        modules.set(id, synthetic(id, loaded));
      }
      return modules.get(id);
    }
    const target = resolveSpecifier(specifier, fileURLToPath(referencing.identifier), ["import", "node"]);
    if (target.builtin) return memo(modules, `node:${target.builtin}`, () => synthetic(`node:${target.builtin}`, stubs(target.builtin)));
    if (attributes?.type === "json" && formatOf(target.file) !== "json") throw new Error(`${specifier} is not JSON`);
    if (specifier === mcpServerPackage) {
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
    resolve: (specifier, referrer) => resolveSpecifier(specifier, realpath(referrer), ["import", "node"], false).file,
    handlerError: () => factoryError ?? fallbackError,
    clearHandlerError: () => { factoryError = fallbackError = undefined; },
    vendored: () => [...vendored].sort(),
    undeclared: () => [...undeclared].sort(),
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

export function checkImports(root, entry) {
  root = realpath(root);
  const paths = tsconfigPaths(root), boundaries = new Set([root]), seen = new Set(), vendored = new Set(), undeclared = new Set();
  const start = candidate(join(root, entry));
  for (const queue = start ? [start] : []; queue.length; ) {
    const file = queue.pop();
    if (seen.has(file) || file.endsWith(".json")) continue;
    seen.add(file);
    for (const { specifier, conditions } of collectSpecifiers(file, readFileSync(file, "utf8"))) {
      const resolved = classifySpecifier(specifier, file, paths, conditions, candidate);
      if (resolved.file) {
        if (!inNodeModules(resolved.file)) queue.push(resolved.file);
      } else if (resolved.name) {
        const { name, subpath, referrer: from } = resolved;
        let found;
        try { found = resolvePackage(from, name, subpath, conditions); } catch {}
        if (name === mcpServerPackage) {
          if (!found) vendored.add(name);
          else {
            const problem = undeclaredIn(from, name, boundaries);
            if (problem) undeclared.add(problem);
          }
        } else if (found && !inNodeModules(found.file)) {
          boundaries.add(found.pkg);
          queue.push(found.file);
        }
      }
    }
  }
  return {
    ...(vendored.size && { vendored: [...vendored].sort() }),
    ...(undeclared.size && { undeclared: [...undeclared].sort() }),
  };
}

function collectSpecifiers(file, text) {
  const source = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, false);
  const top = Object.create(null), found = [];
  for (const stmt of source.statements) {
    if (ts.isVariableStatement(stmt) && (stmt.declarationList.flags & ts.NodeFlags.Const)) {
      for (const d of stmt.declarationList.declarations) {
        if (ts.isIdentifier(d.name) && d.initializer && ts.isStringLiteralLike(d.initializer)) top[d.name.text] = d.initializer.text;
      }
    }
  }
  const typeOnlyBindings = bindings => bindings && "elements" in bindings && bindings.elements.length > 0 && bindings.elements.every(e => e.isTypeOnly);
  const visit = (node, consts) => {
    if (ts.isBlock(node) || ts.isFunctionLike(node)) consts = Object.create(consts);
    if (ts.isVariableDeclaration(node) && ts.isIdentifier(node.name) && node.initializer && ts.isStringLiteralLike(node.initializer)
      && (ts.getCombinedNodeFlags(node) & ts.NodeFlags.Const)) {
      consts[node.name.text] = node.initializer.text;
    }
    if (ts.isImportDeclaration(node) && ts.isStringLiteralLike(node.moduleSpecifier)) {
      const clause = node.importClause;
      const typeOnly = clause && (clause.isTypeOnly || (!clause.name && typeOnlyBindings(clause.namedBindings)));
      if (!typeOnly) found.push({ specifier: node.moduleSpecifier.text, conditions: ["import", "node"] });
    } else if (ts.isExportDeclaration(node) && node.moduleSpecifier && ts.isStringLiteralLike(node.moduleSpecifier)) {
      if (!node.isTypeOnly && !typeOnlyBindings(node.exportClause)) found.push({ specifier: node.moduleSpecifier.text, conditions: ["import", "node"] });
    } else if (ts.isCallExpression(node) && node.arguments.length >= 1) {
      const arg = node.arguments[0];
      const specifier = ts.isStringLiteralLike(arg) ? arg.text : ts.isIdentifier(arg) ? consts[arg.text] : undefined;
      if (specifier) {
        if (node.expression.kind === ts.SyntaxKind.ImportKeyword) found.push({ specifier, conditions: ["import", "node"] });
        else if (ts.isIdentifier(node.expression) && node.expression.text === "require") found.push({ specifier, conditions: ["require", "node"] });
      }
    }
    ts.forEachChild(node, child => visit(child, consts));
  };
  visit(source, top);
  return found;
}

function classifySpecifier(specifier, referrer, paths, conditions, localFile) {
  if (specifier.startsWith("node:") || module.isBuiltin(specifier)) return { builtin: specifier.replace(/^node:/, "") };
  if (/^(\.{1,2}(\/|$)|\/)/.test(specifier) || specifier.startsWith("file:")) {
    const target = specifier.startsWith("file:") ? fileURLToPath(specifier) : resolve(dirname(referrer), specifier);
    const file = localFile(target);
    return file ? { file } : { missing: `Cannot find ${specifier} imported from ${referrer}` };
  }
  if (specifier.startsWith("#")) {
    const scope = packageScope(referrer);
    const mapped = scope && mapTarget(manifestOf(scope).imports ?? {}, specifier, conditions);
    if (!mapped) return { missing: `Cannot find ${specifier} imported from ${referrer}` };
    return classifySpecifier(mapped, join(scope, "package.json"), paths, conditions, localFile);
  }
  if (!inNodeModules(referrer)) {
    const file = paths(specifier).map(localFile).find(Boolean);
    if (file) return { file };
  }
  const match = specifier.match(/^((?:@[^/]+\/)?[^/]+)(\/.*)?$/);
  return match ? { name: match[1], subpath: match[2], referrer } : { missing: `Invalid specifier ${specifier}` };
}

function resolvePackage(from, name, subpath, conditions, extraDirs = []) {
  for (const dir of [...[...ancestors(from)].map(d => join(d, "node_modules")), ...extraDirs]) {
    const pkg = join(dir, name);
    if (hasFile(join(pkg, "package.json"))) {
      const manifest = manifestOf(pkg), sub = `.${subpath ?? ""}`;
      const target = (manifest.exports === undefined ? (sub === "." ? manifest.main ?? "index.js" : sub) : mapTarget(manifest.exports, sub, conditions)) ?? fail(`${manifest.name} does not export ${sub}`);
      const file = candidate(join(pkg, target)) ?? fail(`Cannot find ${join(pkg, target)}`);
      return { dir, pkg: realpath(pkg), file };
    }
  }
}

const formatMarker = manifest => {
  const keys = manifest && typeof manifest === "object" && !Array.isArray(manifest) ? Object.keys(manifest) : [];
  return keys.length > 0 && keys.every(k => k === "type");
};
const isWorkspaceRoot = (dir, manifest) => Boolean(manifest?.workspaces) || hasFile(join(dir, "pnpm-workspace.yaml"));

function manifestScope(file, boundaries) {
  let first;
  for (const dir of ancestors(file)) {
    const boundary = boundaries.has(dir);
    if (!hasFile(join(dir, "package.json"))) continue;
    const manifest = manifestOf(dir);
    if (!boundary && isWorkspaceRoot(dir, manifest)) return first;
    first ??= dir;
    if (boundary || !formatMarker(manifest)) return dir;
  }
  return first;
}

const declares = (manifest, name) => Boolean(
  manifest.dependencies?.[name] || manifest.devDependencies?.[name]
  || manifest.peerDependencies?.[name] || manifest.optionalDependencies?.[name]
);

function undeclaredIn(referrer, name, boundaries) {
  const scope = manifestScope(referrer, boundaries);
  if (!scope) return `${name} (no package.json)`;
  if (!declares(manifestOf(scope), name)) return `${name} (${join(scope, "package.json")} does not declare it)`;
}

const memo = (map, key, make) => map.has(key) ? map.get(key) : map.set(key, make()).get(key);
const inNodeModules = path => path.split(sep).includes("node_modules");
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
