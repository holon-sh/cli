import { spawnSync } from "node:child_process";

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

const args = process.argv.slice(2), runner = args.findIndex(arg => !arg.startsWith("--")) + 1;
const [root, entry] = args.slice(runner);
const node = (args, options) => spawnSync(process.execPath, args, { encoding: "utf8", maxBuffer: 64 * 1024 * 1024, ...options });
const derived = node(["--input-type=module", "--no-warnings", "-e", derive, entry], { cwd: root });
const signatures = derived.status === 0 ? derived.stdout : "";
const run = node([...args.slice(0, runner), ...(signatures ? ["--signatures"] : []), ...args.slice(runner)], { env: { TZ: "UTC" }, input: signatures });
const { status, stderr } = run.status !== 0 && derived.status !== 0 ? derived : run;
process.stderr.write(stderr ?? "");
process.exitCode = status ?? 2;
if (status === 0) process.stdout.write(signatures ? JSON.stringify({ ...JSON.parse(run.stdout), signatures: JSON.parse(signatures) }) : run.stdout);
