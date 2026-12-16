import { after, test } from "node:test";
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { chmodSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";

const dir = mkdtempSync(join(tmpdir(), "preview-"));
const comments = Array.from({ length: 100 }, (_, i) => ({ id: i, user: { login: "dependabot[bot]" }, body: "hi" }));
let current;
const server = createServer((request, response) => {
  let data = "";
  request.on("data", (chunk) => (data += chunk)).on("end", () => {
    const url = new URL(request.url, "http://localhost");
    const reply = (status, body) => response.writeHead(status, { "content-type": "application/json" }).end(JSON.stringify(body));
    if (!url.pathname.startsWith("/repos/")) return response.writeHead({ "/": 200, "/docs/": 303, "/agent/": 405 }[url.pathname] ?? 404).end();
    if (request.headers.authorization !== "Bearer token") return reply(401, {});
    if (url.pathname === "/repos/acme/website/pulls/7") return reply(200, current);
    if (url.pathname === "/repos/acme/website/issues/7/comments" && request.method === "GET") {
      const size = Number(url.searchParams.get("per_page"));
      return reply(200, comments.slice((url.searchParams.get("page") - 1) * size, url.searchParams.get("page") * size));
    }
    if (url.pathname === "/repos/acme/website/issues/7/comments" && request.method === "POST") {
      comments.push({ id: 1000 + comments.length, user: { login: "acme-deployer" }, body: JSON.parse(data).body });
      return reply(201, {});
    }
    const comment = comments.find(({ id }) => url.pathname === `/repos/acme/website/issues/comments/${id}`);
    if (comment && request.method === "PATCH") return reply(200, Object.assign(comment, { body: JSON.parse(data).body }));
    reply(404, {});
  });
});
await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
const origin = `http://127.0.0.1:${server.address().port}`;
after(() => {
  server.close();
  rmSync(dir, { recursive: true });
});

const app = (name, fields) => ({ name, access: {}, ...fields });
writeFileSync(join(dir, "session.json"), JSON.stringify({
  apps: [app("website", { mount: "/", source: true }), app("docs", { source: true }), app("agent", { source: true }), app("github", { inherited: true })],
  endpoints: ["website", "docs", "agent", "github"].map((name) => ({ name, url: `${origin}/mcp/${name}` })),
}));
writeFileSync(join(dir, "npx"), `#!/bin/sh\necho "$*" >> "${dir}/calls"\ncase "$*" in *" dev "*) cat "${dir}/session.json";; esac\n`);
chmodSync(join(dir, "npx"), 0o755);

async function run({ state = "open", sha = "abc", fork = "acme/website", ref = "main", apps = "", now = { state, head: { sha } } } = {}) {
  current = now;
  writeFileSync(join(dir, "event.json"), JSON.stringify({ repository: { name: "website" }, pull_request: { number: 7, id: 123, state, head: { sha, repo: { full_name: fork } } } }));
  writeFileSync(join(dir, "calls"), "");
  await promisify(execFile)(process.execPath, [fileURLToPath(new URL("index.mjs", import.meta.url))], {
    env: {
      PATH: `${dir}:${process.env.PATH}`, GITHUB_EVENT_PATH: join(dir, "event.json"), GITHUB_REPOSITORY: "acme/website",
      GITHUB_API_URL: origin, GITHUB_ACTION_REF: ref, INPUT_APPS: apps, "INPUT_GITHUB-TOKEN": "token",
    },
  });
  return readFileSync(join(dir, "calls"), "utf8");
}

const previews = () => comments.filter(({ body }) => body.startsWith("<!-- holon-preview -->"));

test("opened creates one comment linking the pages that open", async () => {
  assert.equal(await run(), "--yes holon-types@latest dev --detach --json --session website-pr-7-123 --ttl 168h\n");
  assert.equal(previews().length, 1);
  assert.deepEqual([...previews()[0].body.matchAll(/\[(.+?)\]\((.+?)\)/g)].map(([, name, url]) => [name, url]), [["website", `${origin}/`], ["docs", `${origin}/docs/`]]);
});

test("a push edits that comment", async () => {
  const [comment] = previews();
  await run({ sha: "def" });
  assert.deepEqual(previews().map(({ id }) => id), [comment.id]);
  assert.match(comment.body, /At def\./);
});

test("an event the pull request has moved past does nothing", async () => {
  const before = JSON.stringify(comments);
  assert.equal(await run({ sha: "abc", now: { state: "open", head: { sha: "def" } } }), "");
  assert.equal(await run({ state: "closed", sha: "def", now: { state: "open", head: { sha: "def" } } }), "");
  assert.equal(JSON.stringify(comments), before);
});

test("closed deletes the session and writes nothing", async () => {
  const before = JSON.stringify(comments);
  assert.equal(await run({ state: "closed" }), "--yes holon-types@latest session delete website-pr-7-123\n");
  assert.equal(JSON.stringify(comments), before);
});

test("a fork does nothing", async () => {
  const before = JSON.stringify(comments);
  assert.equal(await run({ fork: "mallory/website" }), "");
  assert.equal(JSON.stringify(comments), before);
});

test("apps reach holon dev and a v tag picks that CLI", async () => {
  assert.equal(await run({ apps: " website  docs ", ref: "v0.0.1-dev.104" }), "--yes holon-types@0.0.1-dev.104 dev website docs --detach --json --session website-pr-7-123 --ttl 168h\n");
});
