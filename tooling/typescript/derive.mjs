// Pre-sandbox static signature derivation for TypeScript apps using `holon-sh/signatures`.
// Evaluates the checkout's `holon-sh/signatures` module inside a locked-down VM sandbox with
// read-only fs and a host bridge restricted strictly to `typescript/sync`, `typescript/ast`,
// and `typescript/package.json`.
import { existsSync, readFileSync, realpathSync, writeFileSync } from "node:fs";
import { dirname, join, relative, resolve, sep } from "node:path";
import { fileURLToPath } from "node:url";
import { conditional, createSandbox, MissingPackage } from "./sandbox.mjs";

const posix = p => p.split(sep).join("/");
const hasFile = p => { try { return (!process.permission || process.permission.has("fs.read", p)) && existsSync(p); } catch { return false; } };

export function resolveHolonSignatures(root) {
  for (let dir = resolve(root); ; dir = dirname(dir)) {
    const pkgDir = join(dir, "node_modules", "holon-sh"), pkgPath = join(pkgDir, "package.json");
    if (hasFile(pkgPath)) {
      const target = conditional(JSON.parse(readFileSync(pkgPath, "utf8")).exports?.["./signatures"], "", ["import", "node"]);
      const file = target && resolve(pkgDir, target);
      return file && hasFile(file) ? file : undefined;
    }
    if (dirname(dir) === dir) return undefined;
  }
}

export function isMissingTypeScript(error) {
  return Boolean(error && (
    error.name === "MissingTypeScript"
    || (error instanceof MissingPackage && error.cause === "typescript")
    || (error.code === "MODULE_NOT_FOUND" && /typescript/.test(String(error.message)))
  ));
}

export async function deriveSignatures(root, entry, clients) {
  const sigModule = resolveHolonSignatures(root);
  if (!sigModule) return null;
  const absRoot = realpathSync(resolve(root)), entryFile = resolve(absRoot, entry);
  const vendor = join(dirname(realpathSync(fileURLToPath(import.meta.url))), "vendor", "node_modules");
  const mod = await createSandbox(absRoot, vendor, clients ?? {}, { deriveMode: true }).import(sigModule);
  const options = clients && Object.keys(clients).length > 0 ? { clients } : undefined;
  if (typeof mod.deriveAll === "function" && hasFile(join(absRoot, "tsconfig.json"))) {
    const out = await mod.deriveAll(absRoot, options);
    return out?.version === 1 && out.files && typeof out.files === "object" ? out : { version: 1, files: out ?? {} };
  }
  if (typeof mod.derive === "function") {
    return { version: 1, files: { [posix(relative(absRoot, entryFile))]: await mod.derive(entryFile, options) } };
  }
  return null;
}

if (process.argv[1] && realpathSync(process.argv[1]) === realpathSync(fileURLToPath(import.meta.url))) {
  const [rootArg, entry, clientsArg, outFile] = process.argv.slice(2);
  try {
    const clients = clientsArg ? JSON.parse(hasFile(clientsArg) ? readFileSync(clientsArg, "utf8") : clientsArg) : undefined;
    const bundle = await deriveSignatures(rootArg, entry, clients);
    if (bundle !== null) {
      const json = JSON.stringify(bundle);
      if (outFile) writeFileSync(outFile, json, "utf8");
      else await new Promise(done => process.stdout.write(json, done));
    }
    process.exit(0);
  } catch (error) {
    const missing = isMissingTypeScript(error) ? "typescript" : undefined;
    await new Promise(done => process.stderr.write(`${entry}: ${error?.message ?? String(error)}\n${missing ? `${missing}\n` : ""}`, done));
    process.exit(missing ? 3 : 2);
  }
}
