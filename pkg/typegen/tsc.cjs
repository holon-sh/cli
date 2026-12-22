// Runs the application's own TypeScript, adding deploy hooks its tsconfig.json leaves out.
const cp = require("node:child_process"), fs = require("node:fs"), p = require("node:path"), { pathToFileURL } = require("node:url");
const { resolve } = require("node:module").createRequire(p.join(process.cwd(), "package.json"));
const manifest = resolve("typescript/package.json"), { bin } = require(manifest);
const [mode, ...args] = process.argv.slice(1); // tsc FLAG... or hooks FILE...
const tsc = (args, options) => {
  const result = cp.spawnSync(process.execPath, [p.join(p.dirname(manifest), typeof bin === "string" ? bin : bin.tsc), ...args], options);
  if (result.error) throw result.error;
  return result;
};
const compile = args => process.exit(tsc(args, { stdio: "inherit" }).status ?? 1);
const report = output => {
  process.stdout.write(output);
  process.exitCode = output ? 2 : 0;
};
const extra = options => args.filter(file => options.allowJs || !/\.[cm]?js$/i.test(file)).map(file => p.resolve(file));

function checkWithCompiler(ts, config) {
  const host = { getCanonicalFileName: file => file, getCurrentDirectory: () => process.cwd(), getNewLine: () => "\n" };
  const { config: raw, error } = ts.readConfigFile(config, ts.sys.readFile);
  if (error) return report(ts.formatDiagnostics([error], host));
  const parsed = ts.parseJsonConfigFileContent(raw, ts.sys, p.dirname(config)), options = { ...parsed.options, noEmit: true, rootDir: undefined };
  const compiler = ts.createCompilerHost(options);
  compiler.useSourceOfProjectReferenceRedirect = () => true;
  const program = ts.createProgram({ rootNames: [...new Set([...parsed.fileNames, ...extra(options)])], options, projectReferences: parsed.projectReferences, host: compiler });
  report(ts.formatDiagnostics([...parsed.errors, ...ts.getPreEmitDiagnostics(program)], host));
}

// TypeScript 7 has no createProgram; its API opens a configuration file and reads project references from source.
async function checkWithApi({ API }, config) {
  const shown = tsc(["-p", config, "--showConfig"], { encoding: "utf8", maxBuffer: 64 << 20 });
  if (shown.status !== 0) return report(shown.stdout || shown.stderr);
  const { files = [], references, compilerOptions = {} } = JSON.parse(shown.stdout), directory = p.dirname(config);
  const widened = p.join(directory, `.holon-tsconfig-${process.pid}.json`);
  const all = [...new Set([...files.map(file => p.resolve(directory, file)), ...extra(compilerOptions)])];
  fs.writeFileSync(widened, JSON.stringify({ extends: config, compilerOptions: { noEmit: true }, files: all, include: [], references }));
  const api = new API({ cwd: process.cwd() });
  try {
    const snapshot = (api.createSnapshot ?? api.updateSnapshot).call(api, { openProjects: [widened] });
    const { program } = snapshot.getProjects().find(project => p.basename(project.configFileName) === p.basename(widened));
    const found = ["ConfigFileParsing", "Program", "Syntactic", "Global", "Semantic"].flatMap(kind => program[`get${kind}Diagnostics`]());
    // Adding hooks raises TS6059 for files outside rootDir, and TS6306 for the references of a configuration without files.
    const raised = files.length ? [6059] : [6059, 6306];
    report([...new Set(found.filter(({ code }) => !raised.includes(code)).map(format))].join(""));
  } finally {
    api.close();
    fs.rmSync(widened, { force: true });
  }
}

function format({ fileName, pos, code, text, messageChain = [] }) {
  const chain = (links, indent) => links.map(link => `\n${indent}${link.text}${chain(link.messageChain ?? [], `${indent}  `)}`).join("");
  const before = fileName ? fs.readFileSync(fileName, "utf8").slice(0, pos).split("\n") : [];
  return `${fileName ? `${p.relative("", fileName)}(${before.length},${before.at(-1).length + 1}): ` : ""}error TS${code}: ${text}${chain(messageChain, "  ")}\n`;
}

const tryResolve = name => {
  try {
    return resolve(name);
  } catch {}
};
function findConfig(directory) {
  const config = p.join(directory, "tsconfig.json"), parent = p.dirname(directory);
  return fs.existsSync(config) ? config : parent === directory ? undefined : findConfig(parent);
}

const config = findConfig(process.cwd()), api = tryResolve("typescript/sync") ?? tryResolve("typescript/unstable/sync");
if (mode === "tsc") compile(args);
else if (!config) compile(["--noEmit"]);
else if (api) import(pathToFileURL(api)).then(module => checkWithApi(module, config));
else checkWithCompiler(require(resolve("typescript")), config);
