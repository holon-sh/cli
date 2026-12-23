// Pre-sandbox static signature derivation for TypeScript apps using `holon-sh/signatures`.
// Evaluates the checkout's `holon-sh/signatures` module inside a locked-down VM sandbox with
// read-only fs and a host bridge restricted strictly to `typescript/sync`, `typescript/ast`,
// and `typescript/package.json`.
import { existsSync, readFileSync, realpathSync, writeFileSync } from "node:fs";
import { dirname, join, relative, resolve, sep } from "node:path";
import { fileURLToPath } from "node:url";
import { createSandbox, MissingPackage } from "./sandbox.mjs";

const posix = p => p.split(sep).join("/");
const readable = p => !process.permission || process.permission.has("fs.read", p);
const hasFile = p => { try { return readable(p) && existsSync(p); } catch { return false; } };

function conditionalTarget(value, conditions) {
  if (typeof value === "string") return value;
  if (!value || typeof value !== "object") return undefined;
  const list = Array.isArray(value)
    ? value
    : Object.entries(value).filter(([k]) => k === "default" || conditions.includes(k)).map(([, v]) => v);
  for (const option of list) {
    const resolved = conditionalTarget(option, conditions);
    if (resolved !== undefined) return resolved;
  }
  return undefined;
}

export function resolveHolonSignatures(root) {
  for (let dir = resolve(root); ; dir = dirname(dir)) {
    const pkgDir = join(dir, "node_modules", "holon-sh");
    const pkgPath = join(pkgDir, "package.json");
    if (hasFile(pkgPath)) {
      const manifest = JSON.parse(readFileSync(pkgPath, "utf8"));
      const sub = manifest.exports?.["./signatures"];
      if (!sub) return undefined;
      const target = conditionalTarget(sub, ["import", "node"]);
      const file = target && resolve(pkgDir, target);
      return file && hasFile(file) ? file : undefined;
    }
    if (dirname(dir) === dir) return undefined;
  }
}

export function isMissingTypeScript(error) {
  return Boolean(
    error && (
      error.name === "MissingTypeScript" ||
      (error instanceof MissingPackage && error.cause === "typescript") ||
      (error.code === "MODULE_NOT_FOUND" && /typescript/.test(String(error.message)))
    ),
  );
}

export async function deriveSignatures(root, entry, clients) {
  const sigModule = resolveHolonSignatures(root);
  if (!sigModule) return null;
  const absRoot = realpathSync(resolve(root));
  const entryFile = resolve(absRoot, entry);
  const vendor = join(dirname(realpathSync(fileURLToPath(import.meta.url))), "vendor", "node_modules");
  const sandbox = createSandbox(absRoot, vendor, clients ?? {}, { deriveMode: true });
  const mod = await sandbox.import(sigModule);
  const options = clients && Object.keys(clients).length > 0 ? { clients } : undefined;
  if (typeof mod.deriveAll === "function" && hasFile(join(absRoot, "tsconfig.json"))) {
    const out = await mod.deriveAll(absRoot, options);
    return out && typeof out === "object" && out.version === 1 && out.files && typeof out.files === "object"
      ? out
      : { version: 1, files: out ?? {} };
  }
  if (typeof mod.derive === "function") {
    const sigs = await mod.derive(entryFile, options);
    return { version: 1, files: { [posix(relative(absRoot, entryFile))]: sigs } };
  }
  return null;
}

if (process.argv[1] && realpathSync(process.argv[1]) === realpathSync(fileURLToPath(import.meta.url))) {
  const [rootArg, entry, clientsArg, outFile] = process.argv.slice(2);
  try {
    const clients = clientsArg
      ? JSON.parse(hasFile(clientsArg) ? readFileSync(clientsArg, "utf8") : clientsArg)
      : undefined;
    const bundle = await deriveSignatures(rootArg, entry, clients);
    if (bundle !== null) {
      const json = JSON.stringify(bundle);
      if (outFile) writeFileSync(outFile, json, "utf8");
      else await new Promise(done => process.stdout.write(json, done));
    }
    process.exit(0);
  } catch (error) {
    const missing = isMissingTypeScript(error) ? "typescript" : undefined;
    const message = error?.message ?? String(error);
    await new Promise(done => process.stderr.write(`${entry}: ${message}\n${missing ? `${missing}\n` : ""}`, done));
    process.exit(missing ? 3 : 2);
  }
}
