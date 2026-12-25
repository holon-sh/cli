// Runs the application's own TypeScript, adding deploy hooks its tsconfig.json leaves out.
const cp = require("node:child_process"), fs = require("node:fs"), os = require("node:os"), p = require("node:path"), { pathToFileURL } = require("node:url");
const { resolve } = require("node:module").createRequire(p.join(process.cwd(), "package.json"));
const [mode, ...args] = process.argv.slice(1); // tsc FLAG... or hooks FILE...
const overlayDir = process.env.HOLON_CHECK_CLIENTS;
const outsideRootDir = 6059;

function tscBin() {
  const manifest = resolve("typescript/package.json"), { bin } = require(manifest);
  return p.join(p.dirname(manifest), typeof bin === "string" ? bin : bin.tsc);
}

function compile(flags) {
  const { error, status } = cp.spawnSync(process.execPath, [tscBin(), ...flags], { stdio: "inherit" });
  if (error) throw error;
  process.exitCode = status ?? 1;
}

function tryResolve(specifier) {
  try { return resolve(specifier); } catch { return undefined; }
}

function unsupportedCompilerError(version) {
  return `checking without generated clients needs TypeScript 5 or TypeScript 7.1 or later; this project has ${version} (run holon types generate first)`;
}

function readOverlay(root, overlayRoot) {
  if (!overlayRoot) return [];
  const entries = [];
  const walk = (dir, rel) => {
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      const full = p.join(dir, entry.name), next = rel ? p.join(rel, entry.name) : entry.name;
      if (entry.isDirectory()) walk(full, next);
      else if (entry.isFile()) entries.push([p.join(root, next), fs.readFileSync(full, "utf8")]);
    }
  };
  walk(overlayRoot, "");
  return entries;
}

function patchFS(cwd, overlayRoot) {
  const bases = [...new Set([cwd, process.cwd()])];
  const { existsSync, statSync, lstatSync, readFileSync, readdirSync, realpathSync, openSync } = fs;
  const realpathNative = realpathSync.native;
  const writeFlags = fs.constants.O_WRONLY | fs.constants.O_RDWR | fs.constants.O_CREAT | fs.constants.O_TRUNC;
  const isWrite = flags => typeof flags === "string" ? /[wa+]/.test(flags) : typeof flags === "number" && Boolean(flags & writeFlags);
  const remap = target => {
    if (typeof target !== "string" && !Buffer.isBuffer(target)) return undefined;
    const text = String(target);
    for (const base of bases) {
      const abs = p.resolve(base, text || ".");
      const rel = p.relative(base, abs);
      if (rel !== ".." && !rel.startsWith(".." + p.sep) && !p.isAbsolute(rel)) {
        return { abs: p.join(cwd, rel), mapped: p.join(overlayRoot, rel) };
      }
    }
  };
  const onMissing = (fn, use) => (target, opts) => {
    try {
      const out = fn(target, opts);
      if (out !== undefined) return out;
      const hit = remap(target);
      return hit && existsSync(hit.mapped) ? use(hit, opts) : undefined;
    } catch (err) {
      const hit = err?.code === "ENOENT" && remap(target);
      if (hit && existsSync(hit.mapped)) return use(hit, opts);
      throw err;
    }
  };
  const mappedCall = fn => onMissing(fn, (hit, opts) => fn(hit.mapped, opts));
  const virtualRealpath = fn => onMissing(fn, (hit, opts) => opts === "buffer" || opts?.encoding === "buffer" ? Buffer.from(hit.abs) : hit.abs);
  fs.existsSync = target => existsSync(target) || Boolean(remap(target) && existsSync(remap(target).mapped));
  fs.statSync = mappedCall(statSync);
  fs.lstatSync = mappedCall(lstatSync);
  fs.readFileSync = mappedCall(readFileSync);
  fs.realpathSync = virtualRealpath(realpathSync);
  if (realpathNative) fs.realpathSync.native = virtualRealpath(realpathNative);
  fs.mkdirSync = fs.writeFileSync = fs.unlinkSync = fs.utimesSync = () => undefined;
  fs.openSync = (target, flags, mode) => isWrite(flags) ? openSync(os.devNull, "w") : openSync(target, flags, mode);
  fs.readdirSync = (target, opts) => {
    const hit = remap(target);
    let entries;
    try {
      entries = readdirSync(target, opts);
    } catch (err) {
      if (err?.code === "ENOENT" && hit && existsSync(hit.mapped)) return readdirSync(hit.mapped, opts);
      throw err;
    }
    if (!hit || !existsSync(hit.mapped)) return entries;
    try {
      const seen = new Set(entries.map(e => typeof e === "string" ? e : e.name));
      for (const extra of readdirSync(hit.mapped, opts)) {
        if (!seen.has(typeof extra === "string" ? extra : extra.name)) entries.push(extra);
      }
    } catch {}
    return entries;
  };
}

async function checkProject(cwd, config, hooks) {
  const { version } = require(resolve("typescript/package.json"));
  if (mode === "hooks" && parseFloat(version) < 7.1) {
    throw `checking deploy hooks needs TypeScript 7.1 or later; this project has ${version}`;
  }
  const syncModule = tryResolve("typescript/sync") ?? tryResolve("typescript/unstable/sync");
  if (!syncModule) {
    if (!require(resolve("typescript"))?.sys) throw unsupportedCompilerError(version);
    patchFS(cwd, overlayDir);
    const bin = tscBin();
    process.argv = [process.execPath, bin, ...args];
    require(bin);
    return;
  }
  const { API, formatDiagnostics } = await import(pathToFileURL(syncModule));
  if (typeof API !== "function" || typeof formatDiagnostics !== "function") {
    throw unsupportedCompilerError(version);
  }
  const entries = readOverlay(cwd, overlayDir);
  const api = new API({ cwd }), seen = new Set(), found = new Set();
  const report = diagnostics => diagnostics.forEach(diagnostic => found.add(formatDiagnostics([diagnostic], api)));
  let snap;
  try {
    if (entries.length) {
      const fsModule = tryResolve("typescript/fs") ?? tryResolve("typescript/unstable/fs");
      const fsPkg = fsModule ? await import(pathToFileURL(fsModule)) : undefined;
      if (typeof fsPkg?.createFileSystemLayer !== "function" || typeof api.createSnapshot !== "function") {
        throw unsupportedCompilerError(version);
      }
      snap = api.createSnapshot({ fileSystem: fsPkg.createFileSystemLayer(entries) });
    }
    const check = (file, extraHooks) => {
      if (seen.has(file) || !fs.existsSync(file)) return;
      seen.add(file);
      let fileNames, options, projectReferences = [], configDiagnostics = [];
      if (snap) {
        snap = snap.update({ openProjects: [file] });
        const configured = snap.getConfiguredProject(file);
        ({ fileNames, options, projectReferences = [] } = configured.parsedCommandLine);
        configDiagnostics = configured.program.getConfigFileParsingDiagnostics();
      } else {
        const { error } = api.readConfigFile(file);
        const parsed = api.parseConfigFile(file);
        ({ fileNames, options, projectReferences = [] } = parsed);
        configDiagnostics = [...(error ? [error] : []), ...(parsed.errors ?? [])];
      }
      const added = extraHooks.filter(hook => !fileNames.includes(hook) && (options.allowJs || !/\.[cm]?js$/i.test(hook)));
      const create = files => {
        if (!snap) return api.createProgram(files, { ...options, noEmit: true }, { projectReferences });
        snap = snap.update({ createPrograms: [{ rootFiles: files, compilerOptions: { ...options, noEmit: true }, options: { projectReferences } }] });
        return snap.operation.createdPrograms[0];
      };
      const project = create(fileNames), program = added.length ? create([...fileNames, ...added]) : project;
      const own = new Set(project.getSourceFileNames()), raised = new Set(program.getProgramDiagnostics().map(({ text }) => text));
      report([...configDiagnostics, ...project.getProgramDiagnostics(), ...program.getSyntacticDiagnostics()]);
      report(program.getGlobalDiagnostics().filter(({ text }) => !raised.has(text)));
      report(program.getSemanticDiagnostics().filter(({ code, fileName }) => code !== outsideRootDir || own.has(fileName)));
      for (const { path } of projectReferences) check(p.extname(path) === ".json" ? path : p.join(path, "tsconfig.json"), []);
    };
    check(config, hooks.map(file => p.resolve(cwd, file)));
  } finally {
    snap?.dispose();
    api.close();
  }
  process.stdout.write([...found].join(""));
  process.exitCode = found.size ? 2 : 0;
}

function findConfig(directory) {
  const config = p.join(directory, "tsconfig.json"), parent = p.dirname(directory);
  return fs.existsSync(config) ? config : parent === directory ? undefined : findConfig(parent);
}

const cwd = fs.realpathSync(process.cwd());
const config = (mode === "hooks" || overlayDir) && findConfig(cwd);
if (config) checkProject(cwd, config, mode === "hooks" ? args : []).catch(error => {
  console.error(error);
  process.exitCode = 1;
});
else compile(mode === "hooks" ? ["--noEmit"] : args);
