import { AsyncLocalStorage } from "node:async_hooks";
import vm from "node:vm";
import module from "node:module";
import util from "node:util";
import { existsSync, readFileSync, realpathSync, statSync } from "node:fs";
import path, { dirname, join, resolve, sep } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import ts from "typescript";

const mcpServerPackage = "@modelcontextprotocol/server";
const schemaPackages = new Set(["zod", mcpServerPackage, "@modelcontextprotocol/core"]);
const capabilities = { fs: "filesystem", "fs/promises": "filesystem", net: "network", http: "network", https: "network", http2: "network", dns: "network", "dns/promises": "network", tls: "network", dgram: "network", child_process: "child processes", cluster: "child processes", worker_threads: "child processes", timers: "timers", "timers/promises": "timers", os: "host information" };
const globalCapabilities = { fetch: "network", XMLHttpRequest: "network", WebSocket: "network", setTimeout: "timers", setInterval: "timers", setImmediate: "timers", Buffer: "Node.js buffers", require: "require", __dirname: "filesystem", __filename: "filesystem" };
const extensions = [".ts", ".tsx", ".mts", ".js", ".mjs", ".cjs", ".json", "/index.ts", "/index.tsx", "/index.js", "/index.mjs"];

export class MissingPackage extends Error {}

export function createSandbox(root, vendor, clients, signatures) {
  vendor = realpath(vendor);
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
    const wrapCallSites = read => () => JSON.parse(read());
    return [stub, JSON.parse, () => ({ exports: {} }), wrapHandler, wrapCallSites];
  }`, context, { filename: "holon:stub" })(root, process.versions.node, line => { process.stderr.write(`${line}\n`); }, onFactoryError, onHandlerError);
  if (signatures) context[Symbol.for("holon.signatures")] = parse(signatures);
  const callers = () => util.getCallSites(20).map(({ scriptName }) => ({ scriptName })).filter(({ scriptName }) => scriptName !== import.meta.url && scriptName !== "holon:stub");
  const inRoot = path => ({ ...path, resolve: (...parts) => path.resolve(root, ...parts) });
  const provided = {
    async_hooks: { AsyncLocalStorage },
    path: inRoot(path),
    "path/posix": inRoot(path.posix),
    url: { fileURLToPath, pathToFileURL },
    util: { getCallSites: wrapCallSites(() => JSON.stringify(callers())) },
  };
  const wrapCjs = loaded => typeof loaded?.createMcpHandler === "function" ? { ...loaded, createMcpHandler: wrapHandler(loaded.createMcpHandler) } : loaded;
  const modules = new Map(), commonjs = new Map(), builtins = new Map(), maps = new Map(), wrappers = new Map();
  const vendored = new Set(), undeclared = new Set(), boundaries = new Set([root]);
  const paths = tsconfigPaths(root);
  // clientSource is the clients module the runner was given for a path where the application has none yet.
  const clientSource = target => inNodeModules(target) || candidate(target) ? undefined : Object.entries(clients).find(([path]) => target.endsWith(sep + join(path)))?.[1];
  const localFile = target => candidate(target) ?? (clientSource(target) === undefined ? undefined : target);

  function resolveSpecifier(specifier, referrer, conditions, track = true) {
    const resolved = classifySpecifier(specifier, referrer, paths, conditions, localFile);
    if (resolved.missing) fail(resolved.missing);
    if (!resolved.name) return resolved;
    const { name, subpath, referrer: from } = resolved;
    const found = resolvePackage(from, name, subpath, conditions, schemaPackages.has(name) ? [vendor] : []);
    if (!found) throw new MissingPackage(`Cannot find package ${name} imported from ${from}; install the application's dependencies or commit holon-contract.json`, { cause: name });
    if (!inNodeModules(found.file)) boundaries.add(found.pkg);
    if (!from.startsWith(vendor + sep) && found.dir === vendor) vendored.add(name);
    else if (track && name === mcpServerPackage && !inNodeModules(from) && !from.startsWith(vendor + sep)) {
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
      return { ...Object.fromEntries(Object.keys(real).filter(n => n !== "default").map(n => [n, stub(`node:${name} ${n}`, capability)])), ...provided[name] };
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

const nodeModuleKinds = new Set([ts.ModuleKind.Node16, ts.ModuleKind.Node18, ts.ModuleKind.Node20, ts.ModuleKind.NodeNext]);
const nodeResolutionKinds = new Set([ts.ModuleResolutionKind.Node16, ts.ModuleResolutionKind.NodeNext]);

function moduleMode(file, options) {
  const cjsExt = /\.cts$/i.test(file), esmExt = /\.mts$/i.test(file);
  const isNodeModule = !options.module || nodeModuleKinds.has(options.module);
  const isNodeRes = nodeResolutionKinds.has(options.moduleResolution) || (!options.moduleResolution && isNodeModule);
  let staticMode = "import";
  if (cjsExt && isNodeRes) staticMode = "require";
  else if (!esmExt && (options.module === ts.ModuleKind.CommonJS || (isNodeRes && formatOf(file) === "commonjs"))) staticMode = "require";
  if (options.module === ts.ModuleKind.Preserve) return { staticMode, emitModule: ts.ModuleKind.Preserve, transpileName: file };
  if (cjsExt) return { staticMode, emitModule: ts.ModuleKind.NodeNext, transpileName: file };
  if (esmExt) return { staticMode, emitModule: options.module === ts.ModuleKind.CommonJS ? ts.ModuleKind.CommonJS : ts.ModuleKind.NodeNext, transpileName: file };
  if (options.module === ts.ModuleKind.CommonJS) return { staticMode, emitModule: ts.ModuleKind.CommonJS, transpileName: file };
  if (isNodeModule) {
    if (formatOf(file) === "module") {
      return /\.ts$/i.test(file)
        ? { staticMode, emitModule: ts.ModuleKind.NodeNext, transpileName: file.replace(/\.ts$/i, ".mts") }
        : { staticMode, emitModule: ts.ModuleKind.ESNext, transpileName: file };
    }
    return { staticMode, emitModule: ts.ModuleKind.NodeNext, transpileName: file };
  }
  return { staticMode, emitModule: options.module, transpileName: file };
}

export function checkClientImports(root, files, targets) {
  const realRoot = realpath(root), options = tsconfigOptions(root), paths = tsconfigPaths(root, options);
  const toPath = specifier => {
    if (!specifier.startsWith("file:")) return specifier;
    try { return fileURLToPath(specifier); } catch { return ""; }
  };
  const inside = (candidatePath, dir) => {
    if (!candidatePath) return false;
    const resolved = resolve(candidatePath);
    return resolved === dir || resolved.startsWith(dir + sep);
  };
  const matchPath = targetPath => targets.find(({ dir }) => inside(targetPath, dir))?.target;
  const checkSpecifiers = (file, specifiers, withTypes, isDecl = false) => {
    for (const { specifier, conditions, runtimeOnly } of specifiers) {
      if (isDecl && runtimeOnly) continue;
      if (/^(\.{1,2}(\/|$)|\/)/.test(specifier) || specifier.startsWith("file:")) {
        const matched = matchPath(specifier.startsWith("file:") ? toPath(specifier) : resolve(dirname(file), specifier));
        if (matched) return matched;
        continue;
      }
      if (specifier.startsWith("#")) {
        const scope = packageScope(file);
        const active = withTypes && !runtimeOnly && !conditions.includes("types") ? ["types", ...conditions] : conditions;
        let mapped;
        if (scope) {
          try { mapped = mapTarget(manifestOf(scope).imports ?? {}, specifier, active); } catch {}
        }
        if (mapped) {
          if (/^(\.{1,2}(\/|$)|\/)/.test(mapped) || mapped.startsWith("file:")) {
            const matched = matchPath(mapped.startsWith("file:") ? toPath(mapped) : resolve(scope, mapped));
            if (matched) return matched;
          }
          continue;
        }
        if (!scope || realpath(scope) === realRoot) {
          const direct = targets.find(({ pkg }) => specifier === pkg || specifier.startsWith(pkg + "/"));
          if (direct) return direct.target;
        }
        continue;
      }
      if (runtimeOnly) continue;
      const mappedPaths = paths(specifier);
      if (!mappedPaths.some(candidate)) {
        for (const mapped of mappedPaths) {
          const matched = matchPath(mapped);
          if (matched) return matched;
        }
      }
    }
  };
  for (const file of files) {
    let text;
    try { text = readFileSync(file, "utf8"); } catch { continue; }
    const isTS = /\.[mc]?tsx?$/i.test(file), isDecl = /\.d\.[mc]?ts$/i.test(file);
    if (!isTS) {
      const matched = checkSpecifiers(file, collectSpecifiers(file, text, false), false);
      if (matched) return { target: matched };
      continue;
    }
    const { staticMode, emitModule, transpileName } = moduleMode(file, options);
    const typeMatch = checkSpecifiers(file, collectSpecifiers(file, text, true, staticMode), true, isDecl);
    if (typeMatch) return { target: typeMatch };
    if (isDecl) continue;
    const { outputText } = ts.transpileModule(text, {
      fileName: transpileName,
      compilerOptions: {
        ...options,
        module: emitModule,
        target: ts.ScriptTarget.ESNext,
        jsx: options.jsx ?? ts.JsxEmit.ReactJSX,
        noEmit: false,
        declaration: false,
        emitDeclarationOnly: false,
        sourceMap: false,
        inlineSourceMap: false,
      },
    });
    const emittedName = file.replace(/\.([mc]?)ts(x?)$/i, ".$1js$2");
    const runtimeMatch = checkSpecifiers(file, collectSpecifiers(emittedName, outputText, false), false);
    if (runtimeMatch) return { target: runtimeMatch };
  }
  return {};
}

function resolutionMode(attrs, fallback) {
  const el = attrs?.elements?.find(e => e.name.text === "resolution-mode");
  return el && ts.isStringLiteralLike(el.value) && (el.value.text === "import" || el.value.text === "require") ? el.value.text : fallback;
}

const isImportMetaProp = (arg, ...names) => Boolean(arg && ts.isPropertyAccessExpression(arg)
  && ts.isMetaProperty(arg.expression)
  && arg.expression.keywordToken === ts.SyntaxKind.ImportKeyword
  && arg.expression.name.text === "meta"
  && names.includes(arg.name.text));

const isSelfRequireArg = (arg, fileURLToPaths) => Boolean(arg && (
  (ts.isIdentifier(arg) && arg.text === "__filename") ||
  isImportMetaProp(arg, "url", "filename") ||
  (ts.isCallExpression(arg) && ts.isIdentifier(arg.expression)
    && fileURLToPaths.has(arg.expression.text)
    && isImportMetaProp(arg.arguments[0], "url"))
));

function collectSpecifiers(file, text, includeTypes = false, staticMode = "import") {
  const source = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, true);
  const top = Object.create(null), topLoaders = Object.assign(Object.create(null), { require: "require" });
  const found = [], createRequires = new Set(), fileURLToPaths = new Set();
  const isSelfLoader = init => Boolean(init && ts.isCallExpression(init)
    && ts.isIdentifier(init.expression) && createRequires.has(init.expression.text)
    && isSelfRequireArg(init.arguments[0], fileURLToPaths));
  const bindNames = (name, fn) => {
    if (!name) return;
    if (ts.isIdentifier(name)) fn(name.text);
    else if (ts.isObjectBindingPattern(name) || ts.isArrayBindingPattern(name)) {
      for (const el of name.elements) if (ts.isBindingElement(el)) bindNames(el.name, fn);
    }
  };
  for (const stmt of source.statements) {
    if (ts.isImportDeclaration(stmt) && ts.isStringLiteralLike(stmt.moduleSpecifier)) {
      const mod = stmt.moduleSpecifier.text, named = stmt.importClause?.namedBindings;
      if (named && ts.isNamedImports(named)) {
        for (const spec of named.elements) {
          const orig = (spec.propertyName ?? spec.name).text;
          if ((mod === "module" || mod === "node:module") && orig === "createRequire") createRequires.add(spec.name.text);
          if ((mod === "url" || mod === "node:url") && orig === "fileURLToPath") fileURLToPaths.add(spec.name.text);
        }
      }
    }
    if (ts.isVariableStatement(stmt) && (stmt.declarationList.flags & ts.NodeFlags.Const)) {
      for (const d of stmt.declarationList.declarations) {
        if (ts.isIdentifier(d.name) && d.initializer && ts.isStringLiteralLike(d.initializer)) top[d.name.text] = d.initializer.text;
        if (ts.isIdentifier(d.name) && isSelfLoader(d.initializer)) topLoaders[d.name.text] = "createRequire";
      }
    }
  }
  const isAmbient = node => Boolean(ts.getCombinedModifierFlags(node) & ts.ModifierFlags.Ambient);
  const isVarScope = node => ts.isFunctionLike(node) || ts.isClassStaticBlockDeclaration(node) || ts.isModuleBlock(node);
  const hoistVars = (container, fnConsts, fnLoaders) => {
    const scan = node => {
      if (node !== container && isVarScope(node)) return;
      if (ts.isVariableDeclaration(node) && node.parent && ts.isVariableDeclarationList(node.parent)
        && !(node.parent.flags & ts.NodeFlags.BlockScoped) && !isAmbient(node)) {
        bindNames(node.name, n => { fnConsts[n] = undefined; fnLoaders[n] = false; });
      }
      ts.forEachChild(node, scan);
    };
    ts.forEachChild(container, scan);
  };
  const typeOnlyBindings = bindings => bindings && "elements" in bindings && bindings.elements.length > 0 && bindings.elements.every(e => e.isTypeOnly);
  const visit = (node, consts, loaders) => {
    if (ts.isFunctionLike(node)) {
      if (ts.isFunctionDeclaration(node) && node.name && node.body && !isAmbient(node)) {
        consts[node.name.text] = undefined;
        loaders[node.name.text] = false;
      }
      if (node.modifiers) for (const m of node.modifiers) visit(m, consts, loaders);
      if (node.name) visit(node.name, consts, loaders);
      const fnConsts = Object.create(consts), fnLoaders = Object.create(loaders);
      if (ts.isFunctionExpression(node) && node.name) {
        fnConsts[node.name.text] = undefined;
        fnLoaders[node.name.text] = false;
      }
      if (node.typeParameters) for (const tp of node.typeParameters) visit(tp, fnConsts, fnLoaders);
      for (const p of node.parameters) {
        visit(p, fnConsts, fnLoaders);
        bindNames(p.name, n => { fnConsts[n] = undefined; fnLoaders[n] = false; });
      }
      if (node.type) visit(node.type, fnConsts, fnLoaders);
      if (node.body) {
        const bodyConsts = Object.create(fnConsts), bodyLoaders = Object.create(fnLoaders);
        hoistVars(node.body, bodyConsts, bodyLoaders);
        if (ts.isBlock(node.body)) ts.forEachChild(node.body, child => visit(child, bodyConsts, bodyLoaders));
        else visit(node.body, bodyConsts, bodyLoaders);
      }
      return;
    }
    if (ts.isBlock(node) || ts.isCaseBlock(node) || ts.isClassStaticBlockDeclaration(node) || ts.isModuleBlock(node) || ts.isCatchClause(node) || ts.isForStatement(node) || ts.isForInStatement(node) || ts.isForOfStatement(node) || ts.isClassExpression(node)) {
      consts = Object.create(consts);
      loaders = Object.create(loaders);
    }
    if (ts.isClassStaticBlockDeclaration(node) || ts.isModuleBlock(node)) {
      hoistVars(node, consts, loaders);
    }
    if (ts.isClassExpression(node) && node.name) {
      consts[node.name.text] = undefined;
      loaders[node.name.text] = false;
    }
    if (ts.isCatchClause(node) && node.variableDeclaration) bindNames(node.variableDeclaration.name, n => { consts[n] = undefined; loaders[n] = false; });
    if (ts.isVariableDeclaration(node) && node.parent && ts.isVariableDeclarationList(node.parent) && !isAmbient(node)) {
      const flags = node.parent.flags;
      const isConst = Boolean(flags & ts.NodeFlags.Const);
      if (flags & ts.NodeFlags.BlockScoped) {
        bindNames(node.name, n => { consts[n] = undefined; loaders[n] = false; });
      }
      if (ts.isIdentifier(node.name) && node.initializer && ts.isStringLiteralLike(node.initializer) && isConst) {
        consts[node.name.text] = node.initializer.text;
      }
      if (ts.isIdentifier(node.name) && isConst && isSelfLoader(node.initializer)) {
        loaders[node.name.text] = "createRequire";
      }
    } else if (ts.isClassDeclaration(node) && node.name && !isAmbient(node)) {
      consts[node.name.text] = undefined;
      loaders[node.name.text] = false;
    }
    if (ts.isImportDeclaration(node) && ts.isStringLiteralLike(node.moduleSpecifier)) {
      const clause = node.importClause;
      const typeOnly = Boolean(clause && (clause.isTypeOnly || (!clause.name && typeOnlyBindings(clause.namedBindings))));
      if (includeTypes || !typeOnly) {
        const mode = typeOnly ? resolutionMode(node.attributes, staticMode) : staticMode;
        found.push({ specifier: node.moduleSpecifier.text, conditions: [mode, "node"] });
      }
    } else if (ts.isExportDeclaration(node) && node.moduleSpecifier && ts.isStringLiteralLike(node.moduleSpecifier)) {
      const typeOnly = Boolean(node.isTypeOnly || typeOnlyBindings(node.exportClause));
      if (includeTypes || !typeOnly) {
        const mode = typeOnly ? resolutionMode(node.attributes, staticMode) : staticMode;
        found.push({ specifier: node.moduleSpecifier.text, conditions: [mode, "node"] });
      }
    } else if (includeTypes && ts.isImportEqualsDeclaration(node) && ts.isExternalModuleReference(node.moduleReference) && ts.isStringLiteralLike(node.moduleReference.expression)) {
      found.push({ specifier: node.moduleReference.expression.text, conditions: ["require", "node"] });
    } else if (includeTypes && ts.isImportTypeNode(node) && ts.isLiteralTypeNode(node.argument) && ts.isStringLiteralLike(node.argument.literal)) {
      found.push({ specifier: node.argument.literal.text, conditions: [resolutionMode(node.attributes, staticMode), "types", "node"] });
    } else if (ts.isCallExpression(node) && node.arguments.length >= 1) {
      const arg = node.arguments[0];
      const specifier = ts.isStringLiteralLike(arg) ? arg.text : ts.isIdentifier(arg) ? consts[arg.text] : undefined;
      if (specifier) {
        if (node.expression.kind === ts.SyntaxKind.ImportKeyword) found.push({ specifier, conditions: ["import", "node"] });
        else if (ts.isIdentifier(node.expression) && loaders[node.expression.text]) {
          found.push({ specifier, conditions: ["require", "node"], runtimeOnly: loaders[node.expression.text] !== "require" });
        }
      }
    }
    ts.forEachChild(node, child => visit(child, consts, loaders));
  };
  hoistVars(source, top, topLoaders);
  visit(source, top, topLoaders);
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

function tsconfigOptions(root) {
  const file = ts.findConfigFile(root, hasFile);
  if (!file) return {};
  const { config } = ts.readConfigFile(file, ts.sys.readFile);
  return ts.parseJsonConfigFileContent(config ?? {}, { ...ts.sys, fileExists: hasFile, readDirectory: () => [] }, dirname(file)).options ?? {};
}

function tsconfigPaths(root, options = tsconfigOptions(root)) {
  const base = options.baseUrl ?? options.pathsBasePath, entries = Object.entries(options.paths ?? {});
  if (!base || !entries.length) return () => [];
  return specifier => entries.flatMap(([pattern, targets]) => {
    const [prefix, suffix] = pattern.split("*");
    if (suffix === undefined ? specifier !== pattern : !(specifier.startsWith(prefix) && specifier.endsWith(suffix))) return [];
    const match = suffix === undefined ? "" : specifier.slice(prefix.length, specifier.length - suffix.length);
    return targets.map(target => resolve(base, target.replaceAll("*", match)));
  });
}
