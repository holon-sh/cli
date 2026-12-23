// Bundle the standalone extractor and check runner into the archive pkg/tooling embeds.
// Type checking uses the consumer's installed compiler and standard declarations.
// The output is byte-for-byte reproducible from package-lock.json.
import { existsSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import { basename, dirname, join, relative } from "node:path";
import { fileURLToPath } from "node:url";
import { build } from "esbuild-wasm";
import { zipSync } from "fflate";

const root = dirname(fileURLToPath(import.meta.url));
const destination = join(root, "..", "..", "pkg", "tooling");
const nodeBanner = 'import { createRequire as _createRequire } from "node:module"; import { fileURLToPath as _fileURLToPath } from "node:url"; import { dirname as _dirname } from "node:path"; const require = _createRequire(import.meta.url); const __filename = _fileURLToPath(import.meta.url); const __dirname = _dirname(__filename);';
const { metafile, outputFiles } = await build({ entryPoints: [join(root, "runner.mjs"), join(root, "derive.mjs")], bundle: true, splitting: true, write: false, metafile: true, format: "esm", legalComments: "inline", absWorkingDir: root, platform: "node", target: "node22", banner: { js: nodeBanner }, outdir: ".", outExtension: { ".js": ".mjs" } });

// Zod and the MCP SDK ship as published ES modules for applications that have not installed them.
const vendored = ["zod", "@modelcontextprotocol/server", "@modelcontextprotocol/core"].map(name => join(root, "node_modules", name));
const packages = new Set(vendored);
for (const path of Object.keys(metafile.inputs)) {
  if (!path.includes("node_modules/")) continue;
  let directory = dirname(join(root, path));
  while (!existsSync(join(directory, "package.json"))) directory = dirname(directory);
  packages.add(directory);
}
const notices = [...packages].sort().map(directory => {
  const pkg = JSON.parse(readFileSync(join(directory, "package.json"), "utf8"));
  for (let dir = directory; ; dir = dirname(dir)) {
    const licenses = readdirSync(dir).filter(f => /^(licen[sc]e|notice)(\.|$)/i.test(f));
    if (licenses.length) return `${pkg.name ?? relative(root, directory)} ${pkg.version ?? ""}\n${licenses.sort().map(name => readFileSync(join(dir, name), "utf8")).join("\n")}`;
    if (!dir.includes("node_modules/")) throw new Error(`Missing license notice for ${relative(root, directory)}`);
  }
});

const files = {
  ...Object.fromEntries(outputFiles.map(out => [basename(out.path), out.contents])),
  "extract.mjs": readFileSync(join(root, "extract.mjs")),
  "THIRD-PARTY-NOTICES.txt": Buffer.from(notices.join("\n\n")),
};
for (const directory of vendored) {
  for (const file of readdirSync(directory, { recursive: true })) {
    if (/(^|\/)(package\.json|[^/]*\.m?js|licen[sc]e[^/]*)$/i.test(file) && !file.startsWith("src/")) files[`vendor/${relative(root, directory)}/${file}`] = readFileSync(join(directory, file));
  }
}
const bytes = zipSync(Object.fromEntries(Object.entries(files).sort(([a], [b]) => a.localeCompare(b)).map(([name, data]) => [name, [new Uint8Array(data), { mtime: new Date(1980, 0, 1) }]])), { level: 9 });
const archive = join(destination, "cli-tooling-ts.zip");
writeFileSync(archive, bytes);
console.log(relative(process.cwd(), archive));
