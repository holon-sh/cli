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

function checkWithTS5(cwd, config, entries) {
  const ts = require(resolve("typescript"));
  const overlay = new Map(entries.map(([file, text]) => [p.resolve(file), text]));
  const overlayDirs = new Set();
  for (const file of overlay.keys()) {
    for (let d = p.dirname(file); d !== cwd && d !== p.dirname(d); d = p.dirname(d)) overlayDirs.add(d);
    overlayDirs.add(cwd);
  }
  const parseHost = {
    ...ts.sys,
    useCaseSensitiveFileNames: ts.sys.useCaseSensitiveFileNames,
    fileExists: f => overlay.has(p.resolve(f)) || ts.sys.fileExists(f),
    readFile: (f, enc) => overlay.get(p.resolve(f)) ?? ts.sys.readFile(f, enc),
    readDirectory: (root, exts, excl, incl, depth) => {
      const base = ts.sys.readDirectory(root, exts, excl, incl, depth);
      const rootAbs = p.resolve(root);
      const extra = [...overlay.keys()].filter(f => f.startsWith(rootAbs + p.sep) && (!exts || exts.some(e => f.endsWith(e))));
      return [...new Set([...base, ...extra])];
    },
  };
  const read = ts.readConfigFile(config, parseHost.readFile);
  const parsed = ts.parseJsonConfigFileContent(read.config, parseHost, p.dirname(config), { noEmit: true }, config);
  const host = ts.createCompilerHost(parsed.options);
  const origFileExists = host.fileExists.bind(host), origReadFile = host.readFile.bind(host);
  const origDirExists = host.directoryExists?.bind(host), origRealpath = host.realpath?.bind(host);
  host.fileExists = f => overlay.has(p.resolve(f)) || origFileExists(f);
  host.readFile = f => overlay.get(p.resolve(f)) ?? origReadFile(f);
  host.directoryExists = d => overlayDirs.has(p.resolve(d)) || (origDirExists ? origDirExists(d) : false);
  host.realpath = f => overlay.has(p.resolve(f)) || overlayDirs.has(p.resolve(f)) ? p.resolve(f) : (origRealpath ? origRealpath(f) : f);
  const program = ts.createProgram({ rootNames: parsed.fileNames, options: parsed.options, projectReferences: parsed.projectReferences, host });
  const diagnostics = [...(read.error ? [read.error] : []), ...parsed.errors, ...ts.getPreEmitDiagnostics(program)];
  if (diagnostics.length) {
    process.stdout.write(ts.formatDiagnostics(diagnostics, {
      getCurrentDirectory: () => cwd,
      getCanonicalFileName: f => ts.sys.useCaseSensitiveFileNames ? f : f.toLowerCase(),
      getNewLine: () => "\n",
    }));
  }
  process.exitCode = diagnostics.length ? 2 : 0;
}

async function checkProject(cwd, config, hooks) {
  const { version } = require(resolve("typescript/package.json"));
  const entries = readOverlay(cwd, overlayDir);
  if (parseFloat(version) < 7.1) {
    if (mode === "hooks") throw `checking deploy hooks needs TypeScript 7.1 or later; this project has ${version}`;
    return checkWithTS5(cwd, config, entries);
  }
  const { API, formatDiagnostics } = await import(pathToFileURL(resolve("typescript/sync")));
  const api = new API({ cwd }), seen = new Set(), found = new Set();
  const report = diagnostics => diagnostics.forEach(diagnostic => found.add(formatDiagnostics([diagnostic], api)));
  let snap;
  if (entries.length) {
    const { createFileSystemLayer } = await import(pathToFileURL(resolve("typescript/fs")));
    snap = api.createSnapshot({ fileSystem: createFileSystemLayer(entries) });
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
  try {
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
