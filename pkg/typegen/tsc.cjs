// Runs the application's own TypeScript, adding deploy hooks its tsconfig.json leaves out and clients it has not generated.
const cp = require("node:child_process"), fs = require("node:fs"), p = require("node:path"), { pathToFileURL } = require("node:url");
const { resolve } = require("node:module").createRequire(p.join(process.cwd(), "package.json"));
const [mode, ...args] = process.argv.slice(1); // tsc FLAG... or hooks FILE...
const clients = process.env.HOLON_CHECK_CLIENTS; // a directory to read as part of the project
const outsideRootDir = 6059;

function compile(flags) {
  const manifest = resolve("typescript/package.json"), { bin } = require(manifest);
  const { error, status } = cp.spawnSync(process.execPath, [p.join(p.dirname(manifest), typeof bin === "string" ? bin : bin.tsc), ...flags], { stdio: "inherit" });
  if (error) throw error;
  process.exitCode = status ?? 1;
}

async function checkProject(config, hooks) {
  const { version } = require(resolve("typescript/package.json"));
  if (parseFloat(version) < 7.1) throw `checking ${hooks.length ? "deploy hooks" : "without generated clients"} needs TypeScript 7.1 or later; this project has ${version}`;
  const load = name => import(pathToFileURL(resolve(name)));
  const { API, formatDiagnostics } = await load("typescript/sync"), { createFileSystemLayer } = await load("typescript/fs");
  const generated = clients ? fs.readdirSync(clients, { recursive: true }).map(file => [p.resolve(file), p.join(clients, file)]).filter(([, source]) => fs.statSync(source).isFile()) : [];
  const api = new API({ cwd: process.cwd() }), seen = new Set(), found = new Set();
  const report = diagnostics => diagnostics.forEach(diagnostic => found.add(formatDiagnostics([diagnostic], api)));
  let snapshot;
  const check = (file, hooks) => {
    if (seen.has(file) || !fs.existsSync(file)) return;
    seen.add(file);
    snapshot = snapshot.update({ openProjects: [file] });
    const configured = snapshot.getConfiguredProject(file), { fileNames, options, projectReferences = [] } = configured.parsedCommandLine;
    const errors = configured.program.getConfigFileParsingDiagnostics();
    const added = hooks.filter(hook => !fileNames.includes(hook) && (options.allowJs || !/\.[cm]?js$/i.test(hook)));
    const create = rootFiles => {
      snapshot = snapshot.update({ createPrograms: [{ rootFiles, compilerOptions: { ...options, noEmit: true }, options: { projectReferences } }] });
      return snapshot.operation.createdPrograms[0];
    };
    const project = create(fileNames), program = added.length ? create([...fileNames, ...added]) : project;
    const own = new Set(project.getSourceFileNames()), raised = new Set(program.getProgramDiagnostics().map(({ text }) => text));
    report([...errors, ...project.getProgramDiagnostics(), ...program.getSyntacticDiagnostics()]);
    report(program.getGlobalDiagnostics().filter(({ text }) => !raised.has(text)));
    report(program.getSemanticDiagnostics().filter(({ code, fileName }) => code !== outsideRootDir || own.has(fileName)));
    for (const { path } of projectReferences) check(p.extname(path) === ".json" ? path : p.join(path, "tsconfig.json"), []);
  };
  try {
    snapshot = api.createSnapshot({ fileSystem: createFileSystemLayer(generated.map(([file, source]) => [file, fs.readFileSync(source, "utf8")])) });
    check(config, hooks.map(file => p.resolve(file)));
  } finally {
    api.close();
  }
  process.stdout.write([...found].join(""));
  process.exitCode = found.size ? 2 : 0;
}

function findConfig(directory) {
  const config = p.join(directory, "tsconfig.json"), parent = p.dirname(directory);
  return fs.existsSync(config) ? config : parent === directory ? undefined : findConfig(parent);
}

const config = (mode === "hooks" || clients) && findConfig(process.cwd());
if (config) checkProject(config, mode === "hooks" ? args : []).catch(error => {
  console.error(error);
  process.exitCode = 1;
});
else compile(mode === "hooks" ? ["--noEmit"] : args);
