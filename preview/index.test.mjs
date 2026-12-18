import { after, test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const dir = mkdtempSync(join(tmpdir(), "preview-"));
after(() => rmSync(dir, { recursive: true }));
const comments = Array.from({ length: 100 }, (_, id) => ({ id, body: "hi" }));
let current, writes;
globalThis.fetch = async (url, { method = "GET", headers, body }) => {
  const { origin, pathname, searchParams } = new URL(url);
  const reply = (status, json) => new Response(JSON.stringify(json), { status });
  if (origin !== "https://api.github.test") return new Response(null, { status: { "/": 200, "/docs/": 303, "/agent/": 405, "/github/": 200 }[pathname] ?? 404 });
  if (new Headers(headers).get("authorization") !== "Bearer token") return reply(401, {});
  const path = pathname.replace("/repos/acme/website/", "");
  if (method !== "GET") writes.push(`${method} ${path}`);
  const [page, size] = [searchParams.get("page"), searchParams.get("per_page")];
  if (path === "pulls/7") return reply(200, current);
  if (path === "issues/7/comments" && method === "GET") return reply(200, comments.slice((page - 1) * size, page * size));
  if (path === "issues/7/comments" && method === "POST") return reply(201, comments.push({ id: comments.length, body: JSON.parse(body).body }));
  const comment = comments.find(({ id }) => path === `issues/comments/${id}`);
  if (comment && method === "PATCH") return reply(200, Object.assign(comment, JSON.parse(body)));
  return reply(404, {});
};

const session = { apps: [{ name: "website", mount: "/", source: true }, { name: "docs", source: true }, { name: "agent", source: true }, { name: "github" }], endpoints: [{ url: "https://preview.test/mcp/website" }] };
writeFileSync(join(dir, "npx"), `#!/bin/sh\necho "$*" >> "${dir}/calls"\ncase "$*" in *" dev "*) echo '${JSON.stringify(session)}';; esac\n`, { mode: 0o755 });
Object.assign(process.env, { PATH: `${dir}:${process.env.PATH}`, GITHUB_EVENT_PATH: join(dir, "event.json"), GITHUB_REPOSITORY: "acme/website", GITHUB_API_URL: "https://api.github.test", "INPUT_GITHUB-TOKEN": "token" });

let runs = 0;
async function run({ state = "open", sha = "abc", fork = "acme/website", ref = "main", apps = "", now = { state, head: { sha } } } = {}) {
  [current, writes] = [now, []];
  Object.assign(process.env, { GITHUB_ACTION_REF: ref, INPUT_APPS: apps });
  writeFileSync(join(dir, "event.json"), JSON.stringify({ repository: { name: "website" }, pull_request: { number: 7, id: 123, state, head: { sha, repo: { full_name: fork } } } }));
  writeFileSync(join(dir, "calls"), "");
  await import(`./index.mjs?${runs++}`);
  assert.equal(process.exitCode, undefined);
  return [...readFileSync(join(dir, "calls"), "utf8").split("\n").filter(Boolean), ...writes];
}

const dev = "--yes holon-types@latest dev --detach --json --session website-pr-7-123 --ttl 168h";

test("opened creates one comment linking the pages that open", async () => {
  assert.deepEqual(await run(), [dev, "POST issues/7/comments"]);
  assert.deepEqual([...comments[100].body.matchAll(/\[(.+?)\]\((.+?)\)/g)].map(([, name, url]) => [name, url]), [["website", "https://preview.test/"], ["docs", "https://preview.test/docs/"]]);
});

test("a push edits that comment", async () => {
  assert.deepEqual(await run({ sha: "def" }), [dev, "PATCH issues/comments/100"]);
  assert.match(comments[100].body, /At def\./);
});

test("an event the pull request has moved past does nothing", async () => {
  assert.deepEqual(await run({ now: { state: "open", head: { sha: "def" } } }), []);
  assert.deepEqual(await run({ state: "closed", sha: "def", now: { state: "open", head: { sha: "def" } } }), []);
});

test("closed deletes the session and writes nothing", async () => {
  assert.deepEqual(await run({ state: "closed" }), ["--yes holon-types@latest session delete website-pr-7-123"]);
});

test("a fork does nothing", async () => {
  assert.deepEqual(await run({ fork: "mallory/website" }), []);
});

test("apps reach holon dev and a v tag picks that CLI", async () => {
  assert.deepEqual(await run({ apps: " website  docs ", ref: "v0.0.1-dev.104" }), [dev.replace("latest dev", "0.0.1-dev.104 dev website docs"), "PATCH issues/comments/100"]);
});
