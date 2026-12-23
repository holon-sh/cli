import { Client, StreamableHTTPClientTransport } from "@modelcontextprotocol/client";
import { readFileSync, realpathSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { checkImports, createSandbox, MissingPackage } from "./sandbox.mjs";

const anything = { "~standard": { version: 1, vendor: "holon", validate: value => ({ value }) } };
if (!process.permission || process.permission.has("fs.write")) {
  await new Promise(done => process.stderr.write("contract runner requires Node.js --permission without fs.write\n", done));
  process.exit(2);
}
Object.defineProperty(Error, "prepareStackTrace", { value: undefined, writable: false, configurable: false });
delete globalThis.fetch;
delete globalThis.WebSocket;
process.env.TZ = "UTC";
const argv = process.argv.slice(2);
let signatures, clientsFile, freshClients = false;
while (argv[0]?.startsWith("--")) {
  const flag = argv.shift();
  if (flag.startsWith("--signatures=")) signatures = readFileSync(flag.slice("--signatures=".length), "utf8");
  else if (flag.startsWith("--clients-file=")) clientsFile = flag.slice("--clients-file=".length);
  else if (flag === "--fresh-clients") freshClients = true;
  else break;
}
const [rootArg, entry, extensions, clientsArg, ...methods] = argv;
const root = resolve(rootArg);
if (extensions === "--imports") {
  await new Promise(done => process.stdout.write(JSON.stringify(checkImports(root, entry)), done));
  process.exit(0);
}
const parsedClients = JSON.parse(clientsFile ? readFileSync(clientsFile, "utf8") : clientsArg);
const sandbox = createSandbox(root, join(dirname(realpathSync(process.argv[1])), "vendor", "node_modules"), parsedClients, { signatures, freshClients });
const cause = (error, fallback) => {
  const captured = sandbox.handlerError(), text = captured !== undefined && sandbox.diagnostic(captured);
  return text ? { error: captured, text } : { error, text: sandbox.diagnostic(error) || fallback };
};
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
      sandbox.clearHandlerError();
      try {
        const pages = [];
        for (let cursor; !pages.length || cursor; cursor = pages.at(-1).nextCursor) pages.push(await client.request({ method, params: cursor ? { cursor } : {} }, anything));
        lists[method] = { pages };
      } catch (error) {
        lists[method] = { error: cause(error, `Failed to list ${method}`).text };
      }
    }
    const vendored = sandbox.vendored(), undeclared = sandbox.undeclared();
    result = {
      serverInfo: client.getServerVersion(),
      capabilities: client.getServerCapabilities() ?? {},
      lists,
      ...(vendored.length && { vendored }),
      ...(undeclared.length && { undeclared }),
    };
  } finally {
    await client.close();
    await handler.close?.();
  }
} catch (error) {
  const { error: reported, text } = cause(error, "Contract extraction failed");
  const missing = reported instanceof MissingPackage
    ? reported.cause
    : reported?.name === "MissingTypeScript"
      ? "typescript"
      : undefined;
  result = { diagnostic: `${entry}: ${text}`, ...(missing && { missing }) };
}
if (result.diagnostic) process.stderr.write(`${result.diagnostic}\n${result.missing ? `${result.missing}\n` : ""}`, () => process.exit(result.missing ? 3 : 2));
else process.stdout.write(JSON.stringify(result), () => process.exit(0));
