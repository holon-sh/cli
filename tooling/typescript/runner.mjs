import { Client, StreamableHTTPClientTransport } from "@modelcontextprotocol/client";
import { readFileSync, realpathSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { checkImports, createSandbox, MissingPackage } from "./sandbox.mjs";

const anything = { "~standard": { version: 1, vendor: "holon", validate: value => ({ value }) } };
const exit = (stream, text, code) => new Promise(() => stream.write(text, () => process.exit(code)));
if (!process.permission || process.permission.has("fs.write")) await exit(process.stderr, "contract runner requires Node.js --permission without fs.write\n", 2);
Object.defineProperty(Error, "prepareStackTrace", { value: undefined, writable: false, configurable: false });
delete globalThis.fetch;
delete globalThis.WebSocket;
process.env.TZ = "UTC";
const args = process.argv.slice(2);
const signatures = args[0] === "--signatures" ? readFileSync(0, "utf8") : undefined;
const [rootArg, entry, extensions, clients, ...methods] = signatures ? args.slice(1) : args;
const root = resolve(rootArg);
if (extensions === "--imports") await exit(process.stdout, JSON.stringify(checkImports(root, entry)), 0);
const sandbox = createSandbox(root, join(dirname(realpathSync(process.argv[1])), "vendor", "node_modules"), JSON.parse(clients), methods.length === 0, signatures);
const cause = (error, fallback) => {
  const captured = sandbox.handlerError(), text = captured !== undefined && sandbox.diagnostic(captured);
  return text ? { error: captured, text } : { error, text: sandbox.diagnostic(error) || fallback };
};
let result;
try {
  const file = join(root, entry), exported = (await sandbox.import(file)).default;
  let handler = exported;
  if (typeof exported?.fetch !== "function") {
    if (typeof exported?.registerTool !== "function") throw new Error("make the default export an App of holon-sh, a createMcpHandler handler or an McpServer");
    const { createMcpHandler } = await sandbox.import(sandbox.resolve("@modelcontextprotocol/server", file));
    handler = createMcpHandler(async () => (await exported.close(), exported));
  }
  const client = new Client({ name: "holon-contract", version: "1" }, { capabilities: { elicitation: { form: {}, url: {} }, extensions: JSON.parse(extensions) }, versionNegotiation: { mode: "auto" } });
  try {
    await client.connect(new StreamableHTTPClientTransport(new URL("http://holon-contract/mcp"), { fetch: (url, init) => handler.fetch(new Request(url, init)) }));
    const lists = {};
    for (const method of methods) {
      sandbox.clearHandlerError();
      try {
        const pages = [];
        for (let cursor; !pages.length || cursor; cursor = pages.at(-1).nextCursor) pages.push(await client.request({ method, params: cursor ? { cursor } : {} }, anything));
        lists[method] = { pages };
      } catch (error) {
        lists[method] = { error: cause(error, `Failed to list ${method}`).text };
      }
    }
    result = {
      serverInfo: client.getServerVersion(),
      capabilities: client.getServerCapabilities() ?? {},
      lists,
      ...sandbox.packages(),
    };
  } finally {
    await client.close();
    await handler.close?.();
  }
} catch (error) {
  const { error: reported, text } = cause(error, "Contract extraction failed");
  result = { diagnostic: `${entry}: ${text}`, ...(reported instanceof MissingPackage && { missing: reported.cause }) };
}
if (result.diagnostic) await exit(process.stderr, `${result.diagnostic}\n${result.missing ? `${result.missing}\n` : ""}`, result.missing ? 3 : 2);
await exit(process.stdout, JSON.stringify(result), 0);
