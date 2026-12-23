// Container contract extraction wrapper: runs static `holon-sh/signatures` derivation inside a
// locked-down VM sandbox under Node `--permission`, then runs `runner.mjs` without child processes.
import { spawnSync } from "node:child_process";
import { existsSync, lstatSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, realpathSync, rmSync, rmdirSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, dirname, isAbsolute, join, relative, resolve, sep } from "node:path";
import { fileURLToPath } from "node:url";
import { resolveHolonSignatures } from "./derive.mjs";

const inside = (path, base) => {
  const rel = relative(base, path);
  return rel === "" || (!rel.startsWith("..") && !isAbsolute(rel));
};

// Node.js denies reading a directory granted after one it contains; keep only outermost roots.
function outermostRoots(roots) {
  let kept = [];
  for (const root of roots) {
    if (!root || kept.some(k => inside(root, k))) continue;
    kept = kept.filter(k => !inside(k, root));
    kept.push(root);
  }
  return kept;
}

function collectReadRoots(toolingDir, root) {
  const roots = new Set([toolingDir, root]);
  const visitedNM = new Set();
  const add = p => {
    if (!p) return;
    roots.add(p);
    try { roots.add(realpathSync(p)); } catch {}
  };
  const walkNM = start => {
    for (let d = start; ; d = dirname(d)) {
      const nm = join(d, "node_modules");
      if (existsSync(nm)) {
        let realNM;
        try { realNM = realpathSync(nm); } catch {}
        if (realNM && !visitedNM.has(realNM)) {
          visitedNM.add(realNM);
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
          for (const entry of (() => { try { return readdirSync(realNM, { withFileTypes: true }); } catch { return []; } })()) {
            const p = join(realNM, entry.name);
            if (entry.name.startsWith("@")) {
              try {
                if (!statSync(p).isDirectory()) continue;
                if (lstatSync(p).isSymbolicLink()) add(p);
                for (const sub of readdirSync(p)) checkPkg(join(p, sub));
              } catch {}
            } else {
              checkPkg(p);
            }
          }
        }
      }
      if (d === dirname(d)) break;
    }
  };
  walkNM(root);
  return [...roots].filter(existsSync);
}

function permissionFlag() {
  for (const flag of ["--permission", "--experimental-permission"]) {
    if (spawnSync(process.execPath, [flag, "--disallow-code-generation-from-strings", "-e", ""], { env: { TZ: "UTC" } }).status === 0) return flag;
  }
  return "--permission";
}

function tsSyncProbePaths(root) {
  const out = [];
  for (let d = resolve(root); ; d = dirname(d)) {
    const p = join(d, "node_modules", "typescript", "dist", "api", "options.js");
    if (existsSync(p)) {
      for (const candidate of new Set([p, realpathSync(p)])) {
        out.push(candidate.replace(/\w/g, c => (c === c.toUpperCase() ? c.toLowerCase() : c.toUpperCase())));
      }
      break;
    }
    if (d === dirname(d)) break;
  }
  return out;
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
    const target = resolve(root, relPath);
    const rel = relative(root, target);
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
while (argv[0]?.startsWith("--")) {
  const flag = argv.shift();
  if (flag.startsWith("--clients-file=")) clientsFile = flag.slice("--clients-file=".length);
  else if (flag === "--fresh-clients") freshClients = true;
  else break;
}
const [rootArg, entry, extensions, clientsArg, ...methods] = argv;
const root = realpathSync(resolve(rootArg));
const toolingDir = dirname(realpathSync(fileURLToPath(import.meta.url)));
const parsedClients = JSON.parse(clientsFile ? readFileSync(clientsFile, "utf8") : clientsArg);

const perm = permissionFlag();
const readRoots = collectReadRoots(toolingDir, root);
let resolvedClientsFile;
if (clientsFile) {
  resolvedClientsFile = realpathSync(resolve(clientsFile));
  readRoots.push(dirname(resolvedClientsFile));
}

let bundle = null, sigDir, cleanupStaged = () => {};
try {
  const runnerFlags = [];
  if (resolveHolonSignatures(root)) {
    cleanupStaged = stageMissingClients(root, parsedClients);
    sigDir = realpathSync(mkdtempSync(join(tmpdir(), "holon-sig-")));
    const sigFile = join(sigDir, "signatures.json");
    const deriveReadRoots = [...outermostRoots([...readRoots, sigDir].filter(existsSync)), ...tsSyncProbePaths(root)];
    const deriveEnv = { TZ: "UTC", HOME: sigDir, USERPROFILE: sigDir, TMPDIR: sigDir, TEMP: sigDir, TMP: sigDir };
    for (const key of ["PATH", "SYSTEMROOT"]) {
      if (process.env[key]) deriveEnv[key] = process.env[key];
    }
    const deriveArgs = [
      perm,
      "--disallow-code-generation-from-strings",
      "--allow-child-process",
      "--experimental-vm-modules",
      "--no-warnings",
      ...deriveReadRoots.map(r => `--allow-fs-read=${r}`),
      `--allow-fs-write=${sigDir}`,
      join(toolingDir, "derive.mjs"),
      root,
      entry,
      "{}",
      sigFile,
    ];
    const derived = spawnSync(process.execPath, deriveArgs, { encoding: "utf8", env: deriveEnv, maxBuffer: 64 * 1024 * 1024 });
    cleanupStaged();
    cleanupStaged = () => {};
    if (derived.stderr) process.stderr.write(derived.stderr);
    if (derived.status !== 0) process.exit(derived.status ?? 2);
    if (existsSync(sigFile)) {
      bundle = JSON.parse(readFileSync(sigFile, "utf8"));
      readRoots.push(sigDir);
      runnerFlags.push(`--signatures=${sigFile}`);
    }
  }
  if (freshClients) runnerFlags.push("--fresh-clients");
  if (resolvedClientsFile) runnerFlags.push(`--clients-file=${resolvedClientsFile}`);

  const nodeArgs = [
    perm,
    "--disallow-code-generation-from-strings",
    ...outermostRoots(readRoots.filter(existsSync)).map(r => `--allow-fs-read=${r}`),
    "--experimental-vm-modules",
    "--no-warnings",
    join(toolingDir, "runner.mjs"),
    ...runnerFlags,
    root,
    entry,
    extensions,
    resolvedClientsFile ? "{}" : clientsArg,
    ...methods,
  ];
  const res = spawnSync(process.execPath, nodeArgs, { encoding: "utf8", env: { TZ: "UTC" }, maxBuffer: 64 * 1024 * 1024 });
  if (res.stderr) process.stderr.write(res.stderr);
  if (res.status !== 0) process.exit(res.status ?? 2);
  if (bundle !== null) {
    const out = JSON.parse(res.stdout);
    out.signatures = bundle;
    await new Promise(done => process.stdout.write(JSON.stringify(out), done));
  } else {
    await new Promise(done => process.stdout.write(res.stdout, done));
  }
  process.exit(0);
} finally {
  cleanupStaged();
  if (sigDir) rmSync(sigDir, { recursive: true, force: true });
}
