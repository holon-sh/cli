// Contract extraction orchestrator: runs the application's own `holon-sh/signatures` with Node, as `holon check`
// runs its compiler, then evaluates the server in `runner.mjs` under Node `--permission`.
import { spawnSync } from "node:child_process";
import { existsSync, lstatSync, mkdirSync, readdirSync, readFileSync, realpathSync, rmSync, rmdirSync, statSync, writeFileSync } from "node:fs";
import { basename, dirname, isAbsolute, join, relative, resolve, sep } from "node:path";
import { fileURLToPath } from "node:url";

// Runs in the application's directory, from which Node resolves its packages.
const derive = `
import { existsSync } from "node:fs";
import { resolve } from "node:path";
const entry = process.argv[1];
try {
  const { derive, deriveAll } = await import("holon-sh/signatures");
  const bundle = existsSync("tsconfig.json") ? await deriveAll(process.cwd()) : { version: 1, files: { [entry]: await derive(resolve(entry)) } };
  process.stdout.write(JSON.stringify(bundle));
} catch (error) {
  if (error.code !== "ERR_PACKAGE_PATH_NOT_EXPORTED" && !error.message.startsWith("Cannot find package 'holon-sh'")) {
    const missing = error.name === "MissingTypeScript";
    process.stderr.write(entry + ": " + error.message + "\\n" + (missing ? "typescript\\n" : ""));
    process.exitCode = missing ? 3 : 2;
  }
}`;

const inside = (p, base) => {
  const rel = relative(base, p);
  return rel === "" || (!rel.startsWith("..") && !isAbsolute(rel));
};

// Node.js denies reading a directory granted after one it contains; keep only outermost roots.
function outermostRoots(roots) {
  let kept = [];
  for (const r of roots) {
    if (!r || kept.some(k => inside(r, k))) continue;
    kept = kept.filter(k => !inside(k, r));
    kept.push(r);
  }
  return kept;
}

function collectReadRoots(toolingDir, root) {
  const roots = new Set([toolingDir, root]), visited = new Set();
  const add = p => { if (p) { roots.add(p); try { roots.add(realpathSync(p)); } catch {} } };
  const walkNM = start => {
    for (let d = start; ; d = dirname(d)) {
      const nm = join(d, "node_modules");
      let realNM;
      try { if (existsSync(nm)) realNM = realpathSync(nm); } catch {}
      if (realNM && !visited.has(realNM)) {
        visited.add(realNM);
        add(nm);
        const checkPkg = p => {
          try {
            if (!lstatSync(p).isSymbolicLink()) return;
            const target = realpathSync(p);
            if (!existsSync(join(target, "package.json"))) return;
            add(target);
            for (let up = dirname(target); up !== dirname(up); up = dirname(up)) {
              if (basename(up) === "node_modules") { add(up); break; }
            }
            walkNM(target);
          } catch {}
        };
        for (const entry of (() => { try { return readdirSync(realNM); } catch { return []; } })()) {
          const p = join(realNM, entry);
          if (entry.startsWith("@")) {
            try {
              if (!statSync(p).isDirectory()) continue;
              if (lstatSync(p).isSymbolicLink()) add(p);
              for (const sub of readdirSync(p)) checkPkg(join(p, sub));
            } catch {}
          } else checkPkg(p);
        }
      }
      if (d === dirname(d)) break;
    }
  };
  walkNM(root);
  return [...roots].filter(existsSync);
}

function stageMissingClients(root, clients) {
  const createdFiles = [], createdDirs = [];
  const ensureDir = dir => {
    if (existsSync(dir)) return;
    ensureDir(dirname(dir));
    mkdirSync(dir);
    createdDirs.push(dir);
  };
  for (const [relPath, content] of Object.entries(clients ?? {})) {
    const target = resolve(root, relPath), rel = relative(root, target);
    if (isAbsolute(rel) || rel.split(sep)[0] === ".." || existsSync(target)) continue;
    ensureDir(dirname(target));
    writeFileSync(target, content, "utf8");
    createdFiles.push(target);
  }
  return () => {
    for (const f of createdFiles) { try { rmSync(f, { force: true }); } catch {} }
    for (let i = createdDirs.length - 1; i >= 0; i--) { try { rmdirSync(createdDirs[i]); } catch {} }
  };
}

const argv = process.argv.slice(2);
let clientsFile, freshClients = false;
const givenRoots = [];
while (argv[0]?.startsWith("--")) {
  const flag = argv.shift();
  if (flag.startsWith("--clients-file=")) clientsFile = flag.slice("--clients-file=".length);
  else if (flag.startsWith("--read-root=")) givenRoots.push(flag.slice("--read-root=".length));
  else if (flag === "--fresh-clients") freshClients = true;
  else break;
}
const [rootArg, entry, extensions, clientsArg, ...methods] = argv;
const root = realpathSync(resolve(rootArg));
const toolingDir = dirname(realpathSync(fileURLToPath(import.meta.url)));
const parsedClients = JSON.parse(clientsFile ? readFileSync(clientsFile, "utf8") : clientsArg);
const perm = ["--permission", "--experimental-permission"].find(f =>
  spawnSync(process.execPath, [f, "--disallow-code-generation-from-strings", "-e", ""], { env: { TZ: "UTC" } }).status === 0
) ?? "--permission";
const readRoots = givenRoots.length ? [...givenRoots, toolingDir, root] : collectReadRoots(toolingDir, root);
const resolvedClientsFile = clientsFile && realpathSync(resolve(clientsFile));
if (resolvedClientsFile) readRoots.push(dirname(resolvedClientsFile));

const node = (args, options) => {
  const run = spawnSync(process.execPath, args, { encoding: "utf8", maxBuffer: 64 * 1024 * 1024, ...options });
  if (run.stderr) process.stderr.write(run.stderr);
  if (run.status === 0) return run.stdout;
  process.exitCode = run.status ?? 2;
};
const removeStaged = stageMissingClients(root, parsedClients);
let signatures;
try {
  signatures = node(["--input-type=module", "--no-warnings", "-e", derive, entry], { cwd: root });
} finally {
  removeStaged();
}
const output = signatures === undefined ? undefined : node([
  perm, "--disallow-code-generation-from-strings",
  ...outermostRoots(readRoots.filter(existsSync)).map(r => `--allow-fs-read=${r}`),
  "--experimental-vm-modules", "--no-warnings",
  join(toolingDir, "runner.mjs"), ...(signatures ? ["--signatures"] : []), ...(freshClients ? ["--fresh-clients"] : []),
  ...(resolvedClientsFile ? [`--clients-file=${resolvedClientsFile}`] : []),
  root, entry, extensions, resolvedClientsFile ? "{}" : clientsArg, ...methods,
], { env: { TZ: "UTC" }, input: signatures });
if (output !== undefined) process.stdout.write(signatures ? JSON.stringify({ ...JSON.parse(output), signatures: JSON.parse(signatures) }) : output);
