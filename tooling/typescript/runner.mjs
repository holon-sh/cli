import { Client, StreamableHTTPClientTransport } from "@modelcontextprotocol/client";
import { existsSync, readFileSync, realpathSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { derive, moduleText } from "./functions.mjs";
import { createSandbox, MissingPackage } from "./sandbox.mjs";

const anything = { "~standard": { version: 1, vendor: "holon", validate: value => ({ value }) } };
process.env.TZ = "UTC";
const [rootArg, entry, extensions, clients, ...methods] = process.argv.slice(2);
const root = resolve(rootArg);
const provided = JSON.parse(clients), fresh = {};
let result, functions;
try {
  // An application that gives its functions to defineApp has their signatures read from their types first, and is
  // evaluated with those, whatever an earlier run left in its generated clients.
  functions = await derive(root, entry);
  const index = Object.keys(provided).find(path => path.endsWith("/index.mjs"));
  if (functions && index) {
    const reexport = 'export { defineApp, addFunctions } from "./functions.mjs";\n';
    const written = join(root, index), text = existsSync(written) ? readFileSync(written, "utf8") : provided[index];
    fresh[join(dirname(index), "functions.mjs")] = moduleText(functions);
    if (!text.includes(reexport)) fresh[index] = text + reexport;
  }
  const sandbox = createSandbox(root, join(dirname(realpathSync(process.argv[1])), "vendor", "node_modules"), provided, fresh);
  result = await catalog(sandbox);
} catch (error) {
  result = { diagnostic: `${entry}: ${error?.message ?? error}` };
}

async function catalog(sandbox) {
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
    result = { serverInfo: client.getServerVersion(), capabilities: client.getServerCapabilities() ?? {}, lists, ...(functions && { functions }) };
  } finally {
    await client.close();
    await handler.close?.();
  }
 } catch (error) {
  result = { diagnostic: `${entry}: ${sandbox.diagnostic(error)}`, ...(error instanceof MissingPackage && { missing: error.cause }) };
 }
 return result;
}
if (result.diagnostic) process.stderr.write(`${result.diagnostic}\n${result.missing ? `${result.missing}\n` : ""}`, () => process.exit(result.missing ? 3 : 2));
else process.stdout.write(JSON.stringify(result), () => process.exit(0));
