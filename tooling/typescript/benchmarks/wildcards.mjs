// From the repository root: node tooling/typescript/benchmarks/wildcards.mjs <baseline-ref>
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const [baseline, selectionOnly] = process.argv.slice(2);
assert.ok(baseline && (!selectionOnly || selectionOnly === "--selection-only"),
  "Pass a baseline Git ref and optionally --selection-only");
const tooling = fileURLToPath(new URL("../", import.meta.url));
const sandboxPath = "tooling/typescript/sandbox.mjs";
const temporary = realpathSync(mkdtempSync(join(tooling, ".wildcards-")));
const samples = 7;
const batches = 300;
const lookups = [
  ["feature/exact", "./exact.mjs"],
  ["feature/item.js", "./feature/item.js.mjs"],
  ["feature/nested/item", "./nested/item.mjs"],
  ["other/item", "./other/item.mjs"],
  ["unmapped", undefined],
];

try {
  const sources = [
    ["baseline", execFileSync("git", ["show", baseline + ":" + sandboxPath], { encoding: "utf8" })],
    ["change", readFileSync(join(tooling, "sandbox.mjs"), "utf8")],
  ];
  const versions = [];
  for (const [name, source] of sources) {
    const directory = join(temporary, name);
    mkdirSync(directory);
    for (const file of ["extract.mjs", "runner.mjs"]) copyFileSync(join(tooling, file), join(directory, file));
    const sandbox = join(directory, "sandbox.mjs");
    writeFileSync(sandbox, source + "\nexport { mapTarget };\n");
    const { mapTarget } = await import(pathToFileURL(sandbox).href);
    versions.push({ name, mapTarget });
  }

  for (const size of [16, 256, 2048]) {
    const app = join(temporary, String(size));
    const pkg = join(app, "node_modules", "fixture");
    mkdirSync(pkg, { recursive: true });
    symlinkSync(join(tooling, "node_modules/@modelcontextprotocol"), join(app, "node_modules/@modelcontextprotocol"), "junction");
    const maps = [["./", packageMap("./", size)], ["#", packageMap("#", size)]];
    writeFileSync(join(pkg, "package.json"), JSON.stringify({ name: "fixture", exports: maps[0][1] }));
    writeFileSync(join(app, "package.json"), JSON.stringify({ imports: maps[1][1] }));

    const imports = [];
    const values = [];
    for (const root of [pkg, app]) {
      for (const [specifier, target] of lookups.filter(([, target]) => target)) {
        const file = join(root, target);
        mkdirSync(dirname(file), { recursive: true });
        const value = values.length;
        writeFileSync(file, "export default " + value);
        imports.push(`import value${value} from "${root === pkg ? "fixture/" : "#"}${specifier}";`);
        values.push(`value${value}`);
      }
    }
    writeFileSync(join(app, "server.mjs"), `
import { McpServer, createMcpHandler } from "@modelcontextprotocol/server";
${imports.join("\n")}
export default createMcpHandler(() => {
  const server = new McpServer({ name: "wildcards", version: "1" });
  server.registerTool("report", { description: JSON.stringify([${values}]) }, () => ({ content: [] }));
  return server;
});`);
    const expected = JSON.stringify(values.map((_, index) => index));

    const measurements = versions.map(({ name, mapTarget }) => {
      function resolveMaps() {
        for (const [prefix, map] of maps) {
          for (const [specifier, target] of lookups) {
            if (mapTarget(map, prefix + specifier, ["import", "node"]) !== target) {
              throw new Error(`Unexpected target for ${prefix}${specifier}`);
            }
          }
        }
      }

      const comparisons = countSortComparisons(resolveMaps);
      for (let i = 0; i < batches; i++) resolveMaps();
      return { name, resolveMaps, comparisons, selection: [], extraction: [] };
    });

    for (let sample = 0; sample < samples; sample++) {
      const order = sample % 2 === 0 ? measurements : [...measurements].reverse();
      for (const measurement of order) {
        const cpuStart = process.cpuUsage();
        for (let i = 0; i < batches; i++) measurement.resolveMaps();
        const { user, system } = process.cpuUsage(cpuStart);
        measurement.selection.push((user + system) / batches);

        if (selectionOnly) continue;
        const start = performance.now();
        const result = execFileSync(process.execPath, [
          "--experimental-vm-modules", "--no-warnings", join(temporary, measurement.name, "runner.mjs"),
          "contract", app, "server.mjs", "{}", "tools/list",
        ], { encoding: "utf8" });
        measurement.extraction.push(performance.now() - start);
        const [{ tools }] = JSON.parse(result).lists["tools/list"].pages;
        assert.deepEqual(tools.map(({ name, description }) => [name, description]), [["report", expected]]);
      }
    }

    for (const { name, comparisons, selection, extraction } of measurements) {
      const cold = extraction.length ? `, ${summary(extraction)} ms per cold extraction` : "";
      console.log(`${size} keys/map, ${name}, ${comparisons} sort comparisons per batch, ` +
        `${summary(selection)} CPU μs per 10 lookups${cold}`);
    }
  }
} finally {
  rmSync(temporary, { recursive: true, force: true });
}

function packageMap(prefix, size) {
  const entries = [
    ["other/*", "./other/*.mjs"],
    ["feature/*", [null, { import: "./feature/*.mjs" }]],
    ["feature/*.js", "./wrong/*.mjs"],
    ["feature/nested/*", "./nested/*.mjs"],
    ["feature/exact", "./exact.mjs"],
  ];
  for (let i = entries.length; i < size; i++) {
    const branch = "segment/".repeat((i * 7) % 11);
    entries.push([`${branch}unused${i}${i % 4 === 0 ? "" : "/*"}`, "./wrong.mjs"]);
  }
  return Object.fromEntries(entries.map(([key, target]) => [prefix + key, target]));
}

function countSortComparisons(run) {
  const sort = Array.prototype.sort;
  let comparisons = 0;
  Array.prototype.sort = function (compare) {
    return sort.call(this, (a, b) => { comparisons++; return compare(a, b); });
  };
  try {
    run();
    return comparisons;
  } finally {
    Array.prototype.sort = sort;
  }
}

function summary(values) {
  const sorted = [...values].sort((a, b) => a - b);
  const [median, min, max] = [sorted[(sorted.length - 1) / 2], sorted[0], sorted.at(-1)];
  return `${median.toFixed(1)} [${min.toFixed(1)}, ${max.toFixed(1)}]`;
}
