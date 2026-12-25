// Runs the application's own TypeScript, adding deploy hooks its tsconfig.json leaves out.
const cp = require("node:child_process"), fs = require("node:fs"), p = require("node:path"), { pathToFileURL } = require("node:url");
const { resolve } = require("node:module").createRequire(p.join(process.cwd(), "package.json"));
const [mode, ...args] = process.argv.slice(1); // tsc FLAG..., hooks FILE... or only-hooks FILE...
const outsideRootDir = 6059;

function compile(flags) {
  const manifest = resolve("typescript/package.json"), { bin } = require(manifest);
  const { error, status } = cp.spawnSync(process.execPath, [p.join(p.dirname(manifest), typeof bin === "string" ? bin : bin.tsc), ...flags], { stdio: "inherit" });
  if (error) throw error;
  process.exitCode = status ?? 1;
}

async function checkHooks(config) {
  const { version } = require(resolve("typescript/package.json"));
  if (parseFloat(version) < 7.1) throw `checking deploy hooks needs TypeScript 7.1 or later; this project has ${version}`;
  const { API, formatDiagnostics } = await import(pathToFileURL(resolve("typescript/sync")));
  const api = new API({ cwd: process.cwd() }), seen = new Set(), found = new Set();
  const report = diagnostics => diagnostics.forEach(diagnostic => found.add(formatDiagnostics([diagnostic], api)));
  const check = (file, hooks) => {
    if (seen.has(file) || !fs.existsSync(file)) return;
    seen.add(file);
    const { error } = api.readConfigFile(file), { fileNames: listed, options, projectReferences = [], errors = [] } = api.parseConfigFile(file);
    const fileNames = mode === "hooks" ? listed : listed.filter(name => /\.d\.[cm]?ts$/.test(name)); // global types apply to a hook too
    const added = hooks.filter(hook => !fileNames.includes(hook) && (options.allowJs || !/\.[cm]?js$/i.test(hook)));
    const create = files => api.createProgram(files, { ...options, noEmit: true }, { projectReferences });
    const project = create(fileNames), program = added.length ? create([...fileNames, ...added]) : project;
    const own = new Set(project.getSourceFileNames()), raised = new Set(program.getProgramDiagnostics().map(({ text }) => text));
    report([...(error ? [error] : []), ...errors, ...project.getProgramDiagnostics(), ...program.getSyntacticDiagnostics()]);
    report(program.getGlobalDiagnostics().filter(({ text }) => !raised.has(text)));
    report(program.getSemanticDiagnostics().filter(({ code, fileName }) => code !== outsideRootDir || own.has(fileName)));
    if (mode === "hooks") for (const { path } of projectReferences) check(p.extname(path) === ".json" ? path : p.join(path, "tsconfig.json"), []);
  };
  try {
    check(config, args.map(file => p.resolve(file)));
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

const config = mode !== "tsc" && findConfig(process.cwd());
if (config) checkHooks(config).catch(error => {
  console.error(error);
  process.exitCode = 1;
});
else compile(mode === "tsc" ? args : ["--noEmit"]);
