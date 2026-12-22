import { Client, StreamableHTTPClientTransport } from "@modelcontextprotocol/client";
import { existsSync, readFileSync, realpathSync } from "node:fs";
import { createRequire } from "node:module";
import { dirname, join, resolve } from "node:path";
import { pathToFileURL } from "node:url";
import { createSandbox, MissingPackage } from "./sandbox.mjs";

const anything = { "~standard": { version: 1, vendor: "holon", validate: value => ({ value }) } };
process.env.TZ = "UTC";
const [rootArg, entry, extensions, clients, ...methods] = process.argv.slice(2);
const root = resolve(rootArg);
// An application that gives functions to its SDK's defineApp has their signatures read from their types, by that SDK
// and with the application's own TypeScript, when it is evaluated. An application that calls no such thing reads nothing.
const reader = signatureReader(root);
const read = reader && (await import(pathToFileURL(reader).href)).derive;
const sandbox = createSandbox(root, join(dirname(realpathSync(process.argv[1])), "vendor", "node_modules"), JSON.parse(clients), read);

// The module of the application's SDK that reads signatures, where its SDK has one.
function signatureReader(root) {
  for (const directory of createRequire(join(root, "package.json")).resolve.paths("holon-sh") ?? []) {
    const manifest = join(directory, "holon-sh", "package.json");
    if (!existsSync(manifest)) continue;
    const target = JSON.parse(readFileSync(manifest, "utf8")).exports?.["./signatures"]?.import;
    return target && join(directory, "holon-sh", target);
  }
}

let result;
try {
  const file = join(root, entry), exported = (await sandbox.import(file)).default;
  let handler = exported;
  if (typeof exported?.fetch !== "function") {
    if (typeof exported?.registerTool !== "function") throw new Error("the default export is neither a createMcpHandler handler nor an McpServer");
    const { createMcpHandler } = await sandbox.import(sandbox.resolve("@modelcontextprotocol/server", file));
    handler = createMcpHandler(async () => (await exported.close(), exported));
  }
  const client = new Client({ name: "holon-contract", version: "1" }, { capabilities: { extensions: JSON.parse(extensions) }, versionNegotiation: { mode: "auto" } });
  try {
    await client.connect(new StreamableHTTPClientTransport(new URL("http://holon-contract/mcp"), { fetch: (url, init) => handler.fetch(new Request(url, init)) }));
    const lists = {};
    for (const method of methods) {
      try {
        const pages = [];
        for (let cursor; !pages.length || cursor; cursor = pages.at(-1).nextCursor) pages.push(await client.request({ method, params: cursor ? { cursor } : {} }, anything));
        lists[method] = { pages };
      } catch (error) {
        lists[method] = { error: sandbox.diagnostic(error) };
      }
    }
    result = { serverInfo: client.getServerVersion(), capabilities: client.getServerCapabilities() ?? {}, lists };
  } finally {
    await client.close();
    await handler.close?.();
  }
} catch (error) {
  // Without a TypeScript to read them with, a contract the application committed can still stand in.
  result = { diagnostic: `${entry}: ${sandbox.diagnostic(error)}`, ...(error instanceof MissingPackage && { missing: error.cause }), ...(error?.name === "MissingTypeScript" && { missing: "typescript" }) };
}
if (result.diagnostic) process.stderr.write(`${result.diagnostic}\n${result.missing ? `${result.missing}\n` : ""}`, () => process.exit(result.missing ? 3 : 2));
else process.stdout.write(JSON.stringify(result), () => process.exit(0));
