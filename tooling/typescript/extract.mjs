// Contract extraction orchestrator: runs static `holon-sh/signatures` derivation inside a
// locked-down VM sandbox under Node `--permission`, then runs `runner.mjs` without child processes.
import { spawnSync } from "node:child_process";
import { existsSync, lstatSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, realpathSync, rmSync, rmdirSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, dirname, isAbsolute, join, relative, resolve, sep } from "node:path";
import { fileURLToPath } from "node:url";
import { resolveHolonSignatures } from "./derive.mjs";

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

function tsSyncProbePaths(root) {
  for (let d = resolve(root); ; d = dirname(d)) {
    const p = join(d, "node_modules", "typescript", "dist", "api", "options.js");
    if (existsSync(p)) {
      return [...new Set([p, realpathSync(p)])].map(c => c.replace(/\w/g, ch => (ch === ch.toUpperCase() ? ch.toLowerCase() : ch.toUpperCase())));
    }
    if (d === dirname(d)) return [];
  }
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

async function main() {
  let bundle = null, sigDir, cleanupStaged = () => {};
  try {
    const runnerFlags = [];
    if (resolveHolonSignatures(root)) {
      cleanupStaged = stageMissingClients(root, parsedClients);
      sigDir = realpathSync(mkdtempSync(join(tmpdir(), "holon-sig-")));
      const sigFile = join(sigDir, "signatures.json");
      const deriveReadRoots = [...outermostRoots([...readRoots, sigDir].filter(existsSync)), ...tsSyncProbePaths(root)];
      const deriveEnv = { TZ: "UTC", HOME: sigDir, USERPROFILE: sigDir, TMPDIR: sigDir, TEMP: sigDir, TMP: sigDir };
      for (const key of ["PATH", "SYSTEMROOT"]) if (process.env[key]) deriveEnv[key] = process.env[key];
      const derived = spawnSync(process.execPath, [
        perm, "--disallow-code-generation-from-strings", "--allow-child-process", "--experimental-vm-modules", "--no-warnings",
        ...deriveReadRoots.map(r => `--allow-fs-read=${r}`), `--allow-fs-write=${sigDir}`,
        join(toolingDir, "derive.mjs"), root, entry, "{}", sigFile,
      ], { encoding: "utf8", env: deriveEnv, maxBuffer: 64 * 1024 * 1024 });
      cleanupStaged();
      cleanupStaged = () => {};
      if (derived.stderr) process.stderr.write(derived.stderr);
      if (derived.status !== 0) return derived.status ?? 2;
      if (existsSync(sigFile)) {
        bundle = JSON.parse(readFileSync(sigFile, "utf8"));
        readRoots.push(sigDir);
        runnerFlags.push(`--signatures=${sigFile}`);
      }
    }
    if (freshClients) runnerFlags.push("--fresh-clients");
    if (resolvedClientsFile) runnerFlags.push(`--clients-file=${resolvedClientsFile}`);
    const res = spawnSync(process.execPath, [
      perm, "--disallow-code-generation-from-strings",
      ...outermostRoots(readRoots.filter(existsSync)).map(r => `--allow-fs-read=${r}`),
      "--experimental-vm-modules", "--no-warnings",
      join(toolingDir, "runner.mjs"), ...runnerFlags, root, entry, extensions, resolvedClientsFile ? "{}" : clientsArg, ...methods,
    ], { encoding: "utf8", env: { TZ: "UTC" }, maxBuffer: 64 * 1024 * 1024 });
    if (res.stderr) process.stderr.write(res.stderr);
    if (res.status !== 0) return res.status ?? 2;
    const output = bundle !== null ? JSON.stringify({ ...JSON.parse(res.stdout), signatures: bundle }) : res.stdout;
    await new Promise(done => process.stdout.write(output, done));
    return 0;
  } finally {
    cleanupStaged();
    if (sigDir) rmSync(sigDir, { recursive: true, force: true });
  }
}

process.exitCode = await main();
