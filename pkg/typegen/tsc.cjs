// Runs the application's own TypeScript, adding deploy hooks its tsconfig.json leaves out.
const cp = require("node:child_process"), fs = require("node:fs"), p = require("node:path"), { pathToFileURL } = require("node:url");
const { resolve } = require("node:module").createRequire(p.join(process.cwd(), "package.json"));
const [mode, ...args] = process.argv.slice(1); // tsc FLAG... or hooks FILE...
const overlayDir = process.env.HOLON_CHECK_CLIENTS;
const outsideRootDir = 6059;

function compile(flags) {
  const manifest = resolve("typescript/package.json"), { bin } = require(manifest);
  const { error, status } = cp.spawnSync(process.execPath, [p.join(p.dirname(manifest), typeof bin === "string" ? bin : bin.tsc), ...flags], { stdio: "inherit" });
  if (error) throw error;
  process.exitCode = status ?? 1;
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

function tryResolve(specifier) {
  try { return resolve(specifier); } catch { return undefined; }
}

function unsupportedCompilerError(version) {
  return `checking without generated clients needs TypeScript 5 or TypeScript 7.1 or later; this project has ${version} (run holon types generate first)`;
}

function readDiskEntries(dir) {
  try {
    const files = [], directories = [];
    for (const dirent of fs.readdirSync(dir, { withFileTypes: true })) {
      const name = dirent.name;
      if (name === "." || name === "..") continue;
      let isFile = dirent.isFile(), isDirectory = dirent.isDirectory();
      if (dirent.isSymbolicLink()) {
        try {
          const stat = fs.statSync(p.join(dir, name));
          isFile = stat.isFile();
          isDirectory = stat.isDirectory();
        } catch {
          continue;
        }
      }
      if (isFile) files.push(name);
      else if (isDirectory) directories.push(name);
    }
    files.sort();
    directories.sort();
    return { files, directories };
  } catch {
    return { files: [], directories: [] };
  }
}

function checkWithTS5(ts, cwd, config, entries) {
  const resolvePath = f => p.resolve(cwd, f || ".");
  const key = f => {
    const abs = resolvePath(f);
    return ts.sys.useCaseSensitiveFileNames ? abs : abs.toLowerCase();
  };
  const overlay = new Map();
  const overlayDirs = new Set();
  const overlayChildren = new Map();
  const childrenOf = dir => {
    const k = key(dir);
    let child = overlayChildren.get(k);
    if (!child) {
      child = { files: new Set(), directories: new Set() };
      overlayChildren.set(k, child);
    }
    return child;
  };
  for (const [file, text] of entries) {
    const abs = resolvePath(file);
    overlay.set(key(abs), text);
    childrenOf(p.dirname(abs)).files.add(p.basename(abs));
    for (let d = p.dirname(abs); d !== cwd && d !== p.dirname(d); d = p.dirname(d)) {
      overlayDirs.add(key(d));
      childrenOf(p.dirname(d)).directories.add(p.basename(d));
    }
    overlayDirs.add(key(cwd));
  }
  const realpath = f => overlay.has(key(f)) || overlayDirs.has(key(f)) ? resolvePath(f) : (ts.sys.realpath ? ts.sys.realpath(f) : f);
  const getFileSystemEntries = dir => {
    const disk = readDiskEntries(resolvePath(dir));
    const virtual = overlayChildren.get(key(dir));
    if (!virtual) return disk;
    return {
      files: [...new Set([...disk.files, ...virtual.files])].sort(),
      directories: [...new Set([...disk.directories, ...virtual.directories])].sort(),
    };
  };
  const parseHost = {
    ...ts.sys,
    useCaseSensitiveFileNames: ts.sys.useCaseSensitiveFileNames,
    getCurrentDirectory: () => cwd,
    fileExists: f => overlay.has(key(f)) || ts.sys.fileExists(f),
    readFile: (f, enc) => overlay.get(key(f)) ?? ts.sys.readFile(f, enc),
    readDirectory: (root, exts, excl, incl, depth) => ts.matchFiles(root, exts, excl, incl, ts.sys.useCaseSensitiveFileNames, cwd, depth, getFileSystemEntries, realpath),
  };
  const read = ts.readConfigFile(config, parseHost.readFile);
  let diagnostics;
  if (read.error) {
    diagnostics = [read.error];
  } else {
    const parsed = ts.parseJsonConfigFileContent(read.config, parseHost, p.dirname(config), { noEmit: true }, config);
    const host = ts.createCompilerHost(parsed.options);
    host.getCurrentDirectory = () => cwd;
    const origFileExists = host.fileExists.bind(host), origReadFile = host.readFile.bind(host);
    const origDirExists = host.directoryExists?.bind(host), origGetDirs = host.getDirectories?.bind(host), origRealpath = host.realpath?.bind(host);
    host.fileExists = f => overlay.has(key(f)) || origFileExists(f);
    host.readFile = f => overlay.get(key(f)) ?? origReadFile(f);
    host.directoryExists = d => overlayDirs.has(key(d)) || (origDirExists ? origDirExists(d) : false);
    host.getDirectories = d => {
      const base = origGetDirs ? origGetDirs(d) : [];
      const virtual = overlayChildren.get(key(d));
      return virtual ? [...new Set([...base, ...virtual.directories])].sort() : base;
    };
    host.realpath = f => overlay.has(key(f)) || overlayDirs.has(key(f)) ? resolvePath(f) : (origRealpath ? origRealpath(f) : f);
    const program = ts.createProgram({ rootNames: parsed.fileNames, options: parsed.options, projectReferences: parsed.projectReferences, host });
    diagnostics = [...parsed.errors, ...ts.getPreEmitDiagnostics(program)];
  }
  if (diagnostics.length) {
    process.stdout.write(ts.formatDiagnostics(diagnostics, {
      getCurrentDirectory: () => cwd,
      getCanonicalFileName: f => ts.sys.useCaseSensitiveFileNames ? f : f.toLowerCase(),
      getNewLine: () => "\n",
    }));
  }
  process.exitCode = diagnostics.length ? 2 : 0;
}

async function checkWithTS7(syncModule, fsModule, version, cwd, config, hooks, entries) {
  const { API, formatDiagnostics } = await import(pathToFileURL(syncModule));
  if (typeof API !== "function" || typeof formatDiagnostics !== "function") {
    throw unsupportedCompilerError(version);
  }
  const api = new API({ cwd }), seen = new Set(), found = new Set();
  const report = diagnostics => diagnostics.forEach(diagnostic => found.add(formatDiagnostics([diagnostic], api)));
  let snap;
  try {
    if (entries.length) {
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

async function checkProject(cwd, config, hooks) {
  const { version } = require(resolve("typescript/package.json"));
  const entries = readOverlay(cwd, overlayDir);
  if (mode === "hooks" && parseFloat(version) < 7.1) {
    throw `checking deploy hooks needs TypeScript 7.1 or later; this project has ${version}`;
  }
  const syncModule = tryResolve("typescript/sync") ?? tryResolve("typescript/unstable/sync");
  if (syncModule) {
    const fsModule = tryResolve("typescript/fs") ?? tryResolve("typescript/unstable/fs");
    return checkWithTS7(syncModule, fsModule, version, cwd, config, hooks, entries);
  }
  const ts = require(resolve("typescript"));
  if (ts?.sys && typeof ts.parseJsonConfigFileContent === "function" && typeof ts.createCompilerHost === "function" && typeof ts.createProgram === "function" && typeof ts.matchFiles === "function") {
    return checkWithTS5(ts, cwd, config, entries);
  }
  throw unsupportedCompilerError(version);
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
