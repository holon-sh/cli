import { after, beforeEach, test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const dir = mkdtempSync(join(tmpdir(), "preview-"));
after(() => rmSync(dir, { recursive: true }));
function fakeHolon(dir, args) {
  const fs = require("node:fs");
  const file = (name) => `${dir}/${name}`;
  const flag = (name) => args[args.indexOf(name) + 1];
  fs.appendFileSync(file("calls"), args.join(" ") + "\n");
  const sessions = JSON.parse(fs.readFileSync(file("sessions.json"), "utf8"));
  if (args[2] === "session" && sessions[args[4]]) sessions[args[4]] = "deleting";
  if (args[2] === "dev") {
    JSON.parse(fs.readFileSync(file("progress"), "utf8")).forEach((chunk, index) => {
      if (index) Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 50);
      fs.writeSync(2, chunk);
    });
    const failure = sessions[flag("--session")] === "deleting" ? "holon: execution cannot be updated\n" : fs.readFileSync(file("fail"), "utf8");
    if (failure) {
      process.stderr.write(failure);
      process.exitCode = 1;
      return;
    }
    const name = flag("--session");
    const until = new Date(Date.parse("2026-12-17T18:03:00Z") + parseInt(flag("--ttl")) * 3600 * 1000).toISOString();
    if (!(sessions[name] > until)) sessions[name] = until;
    process.stdout.write(JSON.stringify({ ...JSON.parse(fs.readFileSync(file("session.json"), "utf8")), expiresAt: sessions[name] }));
  }
  fs.writeFileSync(file("sessions.json"), JSON.stringify(sessions));
}
writeFileSync(join(dir, "npx"), `#!/usr/bin/env node\n(${fakeHolon})(${JSON.stringify(dir)}, process.argv.slice(2));\n`, { mode: 0o755 });
Object.assign(process.env, { PATH: `${dir}:${process.env.PATH}`, GITHUB_EVENT_PATH: join(dir, "event.json"), GITHUB_REPOSITORY: "acme/website", GITHUB_API_URL: "https://api.github.test", GITHUB_SERVER_URL: "https://github.test", GITHUB_RUN_ID: "9", "INPUT_GITHUB-TOKEN": "token" });

const log = "https://github.test/acme/website/actions/runs/9";
const session = {
  apps: [{ name: "website", mount: "/" }, { name: "docs" }, { name: "agent" }, { name: "github" }],
  endpoints: [{ name: "website", url: "https://preview.test/mcp/website" }],
};
const table = (...rows) => ["| App | Status | Page |", "| --- | --- | --- |", ...rows.map((row) => `| ${row.join(" | ")} |`)].join("\n");
const ready = [
  table(["website", "Ready in 38 s", "[/](https://preview.test/)"], ["docs", "Ready in 40 s", "[/docs/](https://preview.test/docs/)"], ["agent", "Ready in 1 s", "No page"], ["github", "Ready in 1 s", "No page"]),
  "**MCP** `https://preview.test/mcp`",
].join("\n\n");

let gh;
beforeEach(() => {
  gh = { pull: { state: "open", head: { sha: "abc" } }, comments: [], deployments: [], writes: 0, denied: false, delay: 0 };
  for (let id = 0; id < 100; id++) gh.comments.push({ id, issue: 7, user: { type: "User" }, body: "hi", bodies: [], updated_at: "2026-12-01T00:00:00Z" });
  writeFileSync(join(dir, "session.json"), JSON.stringify(session));
  writeFileSync(join(dir, "sessions.json"), "{}");
  writeFileSync(join(dir, "progress"), JSON.stringify(["website building\ndocs building\nagent building\ngithub building\n", "website ready in 38.2 s\ndocs ready in 40.0 s\nagent ready in 0.6 s\ngithub ready in 0.6 s\n"]));
  writeFileSync(join(dir, "fail"), "");
});

globalThis.fetch = async (url, { method = "GET", headers, body }) => {
  const { origin, pathname, searchParams } = new URL(url);
  if (origin === "https://preview.test") return new Response(null, { status: { "/": 200, "/docs/": 303, "/agent/": 405 }[pathname] ?? 404 });
  if (new Headers(headers).get("authorization") !== "Bearer token") return Response.json({}, { status: 401 });
  const path = pathname.replace("/repos/acme/website/", "");
  const input = body && JSON.parse(body);
  const page = (list) => Response.json(list.slice((searchParams.get("page") - 1) * 100, searchParams.get("page") * 100));
  if (method !== "GET") gh.writes++;
  if (path === "pulls/7") return Response.json(gh.pull);
  if (path === "issues/7/comments" && method === "GET") return page(gh.comments.filter((comment) => comment.issue === 7));
  if (path === "issues/7/comments") {
    gh.comments.push({ id: gh.comments.length, issue: 7, user: { type: "Bot" }, body: input.body, bodies: [input.body] });
    return Response.json(gh.comments.at(-1), { status: 201 });
  }
  if (path === "issues/comments") return page(gh.comments.filter((comment) => comment.updated_at >= searchParams.get("since")));
  const comment = gh.comments.find(({ id }) => path === `issues/comments/${id}`);
  if (comment?.foreign) return Response.json({}, { status: 403 });
  if (comment) await new Promise((resolve) => setTimeout(resolve, gh.delay));
  if (comment) return Response.json(Object.assign(comment, input, { bodies: [...comment.bodies, input.body] }));
  if (gh.denied && path.startsWith("deployments")) return Response.json({}, { status: 403 });
  if (path === "deployments") {
    gh.deployments.push({ id: 500 + gh.deployments.length, statuses: [], ...input });
    return Response.json(gh.deployments.at(-1), { status: 201 });
  }
  const deployment = gh.deployments.find(({ id }) => path === `deployments/${id}/statuses`);
  if (deployment) return Response.json(deployment.statuses.push(input), { status: 201 });
  return Response.json({}, { status: 404 });
};

let imports = 0;
async function act({ state = "open", sha = "abc", fork = "acme/website", ref = "main", apps = "", merged_at = null, event = "pull_request" } = {}) {
  Object.assign(process.env, { GITHUB_ACTION_REF: ref, INPUT_APPS: apps });
  const pull = { number: 7, id: 123, state, merged: Boolean(merged_at), merged_at, head: { sha, repo: { full_name: fork } } };
  writeFileSync(join(dir, "event.json"), JSON.stringify(event === "pull_request" ? { repository: { name: "website" }, pull_request: pull } : { schedule: "0 6 * * *" }));
  writeFileSync(join(dir, "calls"), "");
  process.exitCode = undefined;
  await import(`./index.mjs?${imports++}`);
  return readFileSync(join(dir, "calls"), "utf8").split("\n").filter(Boolean);
}
const dev = "--yes holon-types@latest dev --detach --json --session website-pr-7-123 --ttl 168h";
const remove = "--yes holon-types@latest session delete website-pr-7-123";
const preview = () => gh.comments.filter((comment) => comment.user.type === "Bot");
const sessions = () => JSON.parse(readFileSync(join(dir, "sessions.json"), "utf8"));
const states = (deployment) => deployment.statuses.map(({ state }) => state);
const shown = (body) => body.slice(body.indexOf(" -->\n\n") + 6);
const headline = (verb, sha) => `**Holon preview** · ${verb} at ${sha} · [Log](${log})`;
const readyAt = (sha) => `${headline("Ready", sha)}\n\n${ready}\n\n`;

test("opened lists each app as it builds, then each app's page, the MCP endpoint and the expiry, and deploys", async () => {
  gh.delay = 100;
  assert.deepEqual(await act(), [dev]);
  await new Promise((resolve) => setTimeout(resolve, 3 * gh.delay));
  assert.equal(process.exitCode, undefined);
  const [comment] = preview();
  assert.equal(shown(comment.bodies[0]), headline("Building", "abc"));
  assert.ok(comment.bodies.map(shown).includes(`${headline("Building", "abc")}\n\n${table(...session.apps.map(({ name }) => [name, "Building", ""]))}`));
  assert.ok(comment.bodies.length <= 4);
  assert.equal(shown(comment.body), readyAt("abc") + "Deleted when the pull request closes, or at 2026-12-24 18:03 UTC unless a push renews it.");
  assert.deepEqual(gh.deployments.map(({ ref, environment, required_contexts }) => ({ ref, environment, required_contexts })), [{ ref: "abc", environment: "Holon preview", required_contexts: [] }]);
  assert.deepEqual(gh.deployments[0].statuses.map(({ state, environment_url, log_url }) => [state, environment_url, log_url]), [["in_progress", undefined, log], ["success", "https://preview.test/", log]]);
});

test("a push edits the same comment and retires the previous deployment", async () => {
  await act();
  gh.pull.head.sha = "def";
  await act({ sha: "def" });
  assert.equal(preview().length, 1);
  assert.ok(shown(preview()[0].body).startsWith(readyAt("def")));
  assert.deepEqual(gh.deployments.map(states), [["in_progress", "success", "inactive"], ["in_progress", "success"]]);
});

test("a failed push shows each app's state as it changes and the reason instead of the old links, and fails the job", async () => {
  await act();
  gh.pull.head.sha = "def";
  writeFileSync(join(dir, "progress"), JSON.stringify(["website building\ndocs building\n", "docs failed: npm install | exit status 1\n"]));
  writeFileSync(join(dir, "fail"), "holon: an app did not start from its source\n");
  await act({ sha: "def" });
  assert.equal(process.exitCode, 1);
  process.exitCode = undefined;
  const failed = ["docs", "Failed: npm install \\| exit status 1", ""];
  assert.ok(preview()[0].bodies.map(shown).includes(`${headline("Building", "def")}\n\n${table(["website", "Building", ""], failed)}`));
  assert.equal(shown(preview()[0].body), `${headline("Failed", "def")}\n\n${table(["website", "Not updated", ""], failed)}\n\n\`\`\`\nholon: an app did not start from its source\n\`\`\``);
  assert.deepEqual(states(gh.deployments[1]), ["in_progress", "failure"]);
});

test("a refused first run links the page that connects the repository", async () => {
  const refusal = "holon: acme.holon.tools does not trust subject repo:acme/website:pull_request from https://token.actions.githubusercontent.com; connect it at https://holon.tools/cloud/?connect=acme.holon.tools&subject=repo";
  writeFileSync(join(dir, "progress"), "[]");
  writeFileSync(join(dir, "fail"), refusal + "\n");
  await act();
  process.exitCode = undefined;
  assert.equal(shown(preview()[0].body), `${headline("Failed", "abc")}\n\n\`\`\`\n${refusal}\n\`\`\`\n\nhttps://holon.tools/cloud/?connect=acme.holon.tools&subject=repo`);
});

test("a comment the token cannot edit stays, and the job keeps editing one of its own", async () => {
  const foreign = { id: 300, issue: 7, user: { type: "Bot" }, foreign: true, bodies: [], body: `<!-- holon-preview ${JSON.stringify({ ready: "2026-12-01T00:00:00Z", deployment: 500 })} -->\n\nold` };
  gh.comments.push(foreign);
  gh.deployments.push({ id: 500, statuses: [] });
  await act();
  gh.pull.head.sha = "def";
  await act({ sha: "def" });
  assert.ok(foreign.body.endsWith("old"));
  assert.equal(preview().length, 2);
  assert.ok(shown(preview()[1].body).startsWith(readyAt("def")));
  assert.deepEqual(gh.deployments.map(states), [["inactive"], ["in_progress", "success", "inactive"], ["in_progress", "success"]]);
});

test("closing after the preview was ready deletes it, retires the deployment and drops the links", async () => {
  await act();
  gh.pull = { state: "closed", head: { sha: "abc" } };
  assert.deepEqual(await act({ state: "closed", merged_at: new Date(Date.now() + 1000).toISOString() }), [remove]);
  assert.equal(shown(preview()[0].body), "**Holon preview** · Deleted when the pull request closed");
  assert.deepEqual(states(gh.deployments[0]), ["in_progress", "success", "inactive"]);
});

test("a pull request merged before its first run gets a preview that stays for 24 hours", async () => {
  gh.pull = { state: "closed", head: { sha: "abc" } };
  await act({ state: "closed", merged_at: "2026-12-17T10:00:00Z" });
  assert.deepEqual(sessions(), { "website-pr-7-123-merged": "2026-12-18T18:03:00.000Z" });
  assert.equal(shown(preview()[0].body), readyAt("abc") + "Merged before its preview was ready, so it stays until 2026-12-18 18:03 UTC.");
  assert.deepEqual(states(gh.deployments[0]), ["in_progress", "success"]);
});

test("a pull request merged while its first preview was building keeps it for 24 hours, not the 7 days that build gave it", async () => {
  await act();
  assert.deepEqual(sessions(), { "website-pr-7-123": "2026-12-24T18:03:00.000Z" });
  gh.pull = { state: "closed", head: { sha: "abc" } };
  await act({ state: "closed", merged_at: "2026-12-17T10:00:00Z" });
  assert.equal(process.exitCode, undefined);
  assert.deepEqual(sessions(), { "website-pr-7-123": "deleting", "website-pr-7-123-merged": "2026-12-18T18:03:00.000Z" });
  assert.ok(shown(preview()[0].body).endsWith("Merged before its preview was ready, so it stays until 2026-12-18 18:03 UTC."));
});

test("a pull request closed unmerged before its preview was ready gets no comment", async () => {
  gh.pull = { state: "closed", head: { sha: "abc" } };
  assert.deepEqual(await act({ state: "closed" }), [remove]);
  assert.equal(gh.writes, 0);
});

test("without deployments: write the comment still shows the preview", async () => {
  gh.denied = true;
  await act();
  assert.equal(process.exitCode, undefined);
  assert.ok(shown(preview()[0].body).startsWith(readyAt("abc")));
});

test("a scheduled run marks expired previews and leaves the rest alone", async () => {
  const at = (state) => `<!-- holon-preview ${JSON.stringify(state)} -->\n\nlinks`;
  const recent = new Date().toISOString();
  gh.deployments.push({ id: 500, statuses: [] }, { id: 501, statuses: [] });
  gh.comments.push(
    { id: 200, issue: 7, user: { type: "Bot" }, bodies: [], updated_at: recent, body: at({ ready: recent, run: log, deployment: 500, expires: "2026-01-01T00:00:00Z" }) },
    { id: 201, issue: 8, user: { type: "Bot" }, bodies: [], updated_at: recent, body: at({ ready: recent, run: log, deployment: 501, expires: "2999-01-01T00:00:00Z" }) },
    { id: 202, issue: 9, user: { type: "User" }, bodies: [], updated_at: recent, body: at({ deployment: 501, expires: "2026-01-01T00:00:00Z" }) },
    { id: 203, issue: 10, user: { type: "Bot" }, foreign: true, bodies: [], updated_at: recent, body: at({ expires: "2026-01-01T00:00:00Z" }) },
  );
  assert.deepEqual(await act({ event: "schedule" }), []);
  assert.equal(process.exitCode, undefined);
  const [expired, live, forged] = gh.comments.slice(-4).map(({ body }) => body);
  assert.equal(shown(expired), `**Holon preview** · Expired at 2026-01-01 00:00 UTC · [Re-run the job](${log}) to bring it back`);
  assert.ok(live.includes("links") && forged.includes("links"));
  assert.deepEqual(gh.deployments.map(states), [["inactive"], []]);
});

for (const [name, options, current] of [
  ["an event the pull request has moved past does nothing", {}, { state: "open", head: { sha: "def" } }],
  ["a closed event for a reopened pull request does nothing", { state: "closed", sha: "def" }, { state: "open", head: { sha: "def" } }],
  ["an opened event for a pull request already merged does nothing", {}, { state: "closed", head: { sha: "abc" } }],
  ["a fork does nothing", { fork: "mallory/website" }, undefined],
]) {
  test(name, async () => {
    gh.pull = current ?? gh.pull;
    assert.deepEqual(await act(options), []);
    assert.equal(gh.writes, 0);
  });
}

test("apps reach holon dev and a v tag picks that CLI", async () => {
  assert.deepEqual(await act({ apps: " website  docs ", ref: "v0.0.1-dev.104" }), [dev.replace("latest dev", "0.0.1-dev.104 dev website docs")]);
});
