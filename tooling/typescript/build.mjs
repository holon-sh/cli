// Bundle the standalone extractor and check runner into the archive pkg/tooling embeds.
// Type checking uses the consumer's installed compiler and standard declarations.
// The output is byte-for-byte reproducible from package-lock.json.
import { closeSync, createReadStream, createWriteStream, existsSync, mkdirSync, mkdtempSync, openSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, relative } from "node:path";
import { pipeline } from "node:stream/promises";
import { fileURLToPath } from "node:url";
import { build } from "esbuild";
import { zipSync } from "fflate";

const root = dirname(fileURLToPath(import.meta.url));
const destination = join(root, "..", "..", "pkg", "tooling");
const nodeBanner = 'import { createRequire as _createRequire } from "node:module"; import { fileURLToPath as _fileURLToPath } from "node:url"; import { dirname as _dirname } from "node:path"; const require = _createRequire(import.meta.url); const __filename = _fileURLToPath(import.meta.url); const __dirname = _dirname(__filename);';
const { metafile, outputFiles } = await build({ entryPoints: [join(root, "runner.mjs")], bundle: true, write: false, metafile: true, format: "esm", legalComments: "inline", absWorkingDir: root, platform: "node", target: "node22", banner: { js: nodeBanner }, outfile: "runner.mjs" });

// Zod and the MCP SDK ship as published ES modules for applications that have not installed them.
const vendored = ["zod", "@modelcontextprotocol/server", "@modelcontextprotocol/core"].map(name => join(root, "node_modules", name));
const packages = new Set(vendored);
for (const path of Object.keys(metafile.inputs)) {
  if (!path.includes("node_modules/")) continue;
  let directory = dirname(join(root, path));
  while (!existsSync(join(directory, "package.json"))) directory = dirname(directory);
  packages.add(directory);
}
const notices = [];
for (const directory of [...packages].sort()) {
  const pkg = JSON.parse(readFileSync(join(directory, "package.json"), "utf8"));
  const licensesIn = directory => readdirSync(directory).filter(f => /^(licen[sc]e|notice)(\.|$)/i.test(f));
  let licenseDirectory = directory;
  let licenses = licensesIn(directory);
  while (!licenses.length && licenseDirectory.includes("node_modules/")) { licenseDirectory = dirname(licenseDirectory); licenses = licensesIn(licenseDirectory); }
  if (!licenses.length) throw new Error(`Missing license notice for ${relative(root, directory)}`);
  notices.push(`${pkg.name ?? relative(root, directory)} ${pkg.version ?? ""}\n${licenses.sort().map(name => readFileSync(join(licenseDirectory, name), "utf8")).join("\n")}`);
}

const files = [
  ["runner.mjs", outputFiles[0].contents],
  ["check.mjs", join(root, "check.mjs")],
  ["THIRD-PARTY-NOTICES.txt", Buffer.from(notices.join("\n\n"))],
];
for (const directory of vendored) {
  for (const file of readdirSync(directory, { recursive: true })) {
    if (/(^|\/)(package\.json|[^/]*\.m?js|licen[sc]e[^/]*)$/i.test(file) && !file.startsWith("src/")) files.push([`vendor/${relative(root, directory)}/${file}`, join(directory, file)]);
  }
}
files.sort(([a], [b]) => a.localeCompare(b));

function writeArchive(fd, files) {
  const mtime = new Date(1980, 0, 1);
  const directory = [];
  let offset = 0;
  for (const [name, source] of files) {
    const data = typeof source === "string" ? readFileSync(source) : source;
    const zip = zipSync({ [name]: [data, { mtime }] }, { level: 9 });
    const entry = Buffer.from(zip.buffer, zip.byteOffset, zip.byteLength);

    // A one-file ZIP ends with a central directory record and a 22-byte footer.
    // Copy the record so the compressed entry can be released after writing it.
    const footerStart = entry.length - 22;
    const directoryStart = entry.readUInt32LE(footerStart + 16);
    const record = Buffer.from(entry.subarray(directoryStart, footerStart));
    record.writeUInt32LE(offset, 42); // Offset of the local file header.
    directory.push(record);
    writeFileSync(fd, entry.subarray(0, directoryStart));
    offset += directoryStart;
  }
  const records = Buffer.concat(directory);
  const footer = Buffer.alloc(22);
  footer.writeUInt32LE(0x06054b50, 0); // End of central directory signature.
  footer.writeUInt16LE(files.length, 8);
  footer.writeUInt16LE(files.length, 10);
  footer.writeUInt32LE(records.length, 12);
  footer.writeUInt32LE(offset, 16);
  writeFileSync(fd, records);
  writeFileSync(fd, footer);
}

const archive = join(destination, "cli-tooling-ts.zip");
const temporary = mkdtempSync(join(tmpdir(), "holon-tooling-"));
try {
  const pending = join(temporary, "archive.zip");
  const fd = openSync(pending, "w");
  try {
    writeArchive(fd, files);
  } finally {
    closeSync(fd);
  }
  mkdirSync(destination, { recursive: true });
  await pipeline(createReadStream(pending), createWriteStream(archive));
} finally {
  rmSync(temporary, { recursive: true, force: true });
}
console.log(relative(process.cwd(), archive));
