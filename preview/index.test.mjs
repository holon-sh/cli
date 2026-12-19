import { after, beforeEach, test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { isDeepStrictEqual } from "node:util";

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
    const failure = fs.readFileSync(file("fail"), "utf8");
    if (failure) {
      process.stderr.write(failure);
      process.exitCode = 1;
      return;
    }
    const name = flag("--session");
    const until = new Date(Date.parse("2026-12-17T18:03:00Z") + parseInt(flag("--ttl")) * 3600 * 1000).toISOString();
    sessions[name] = until;
    process.stdout.write(JSON.stringify({ ...JSON.parse(fs.readFileSync(file("session.json"), "utf8")), expiresAt: sessions[name] }));
  }
  fs.writeFileSync(file("sessions.json"), JSON.stringify(sessions));
}
writeFileSync(join(dir, "npx"), `#!/usr/bin/env node\n(${fakeHolon})(${JSON.stringify(dir)}, process.argv.slice(2));\n`, { mode: 0o755 });
Object.assign(process.env, {
  PATH: `${dir}:${process.env.PATH}`,
  GITHUB_EVENT_PATH: join(dir, "event.json"),
  GITHUB_REPOSITORY: "acme/website",
  GITHUB_STEP_SUMMARY: join(dir, "summary"),
  ACTIONS_ID_TOKEN_REQUEST_URL: "https://token.test/request?api-version=2.0",
  ACTIONS_ID_TOKEN_REQUEST_TOKEN: "runner",
  INPUT_CLOUD: "https://cloud.test",
});

const session = {
  apps: [{ name: "website" }, { name: "docs" }, { name: "agent" }, { name: "github" }],
  endpoints: [{ name: "website", url: "https://preview.test/mcp/website" }],
  pages: [{ name: "website", url: "https://preview.test/" }, { name: "docs", url: "https://preview.test/docs/" }],
};
const built = ["website building\ndocs building\nagent building\ngithub building\n", "website ready in 38.2 s\ndocs ready in 40.0 s\nagent ready in 0.6 s\ngithub ready in 0.6 s\n"];
const ready = {
  state: "ready",
  sha: "abc",
  kept: false,
  origin: "https://preview.test",
  expires: "2026-12-24T18:03:00.000Z",
  apps: [
    { name: "website", state: "ready", seconds: 38, path: "/" },
    { name: "docs", state: "ready", seconds: 40, path: "/docs/" },
    { name: "agent", state: "ready", seconds: 1 },
    { name: "github", state: "ready", seconds: 1 },
  ],
};

let cloud;
beforeEach(() => {
  cloud = { reports: [], sweeps: 0, delay: 0, answer: () => "posted" };
  writeFileSync(join(dir, "session.json"), JSON.stringify(session));
  writeFileSync(join(dir, "sessions.json"), "{}");
  writeFileSync(join(dir, "progress"), JSON.stringify(built));
  writeFileSync(join(dir, "fail"), "");
  writeFileSync(join(dir, "summary"), "");
});

globalThis.fetch = async (url, { headers, body } = {}) => {
  const { origin, pathname, searchParams } = new URL(url);
  if (origin === "https://token.test") {
    assert.equal(new Headers(headers).get("authorization"), "Bearer runner");
    assert.equal(searchParams.get("audience"), "https://holon.tools");
    return Response.json({ value: "job-token" });
  }
  assert.equal(`${origin}${pathname}`, "https://cloud.test/mcp/cloud");
  const { name, arguments: { token, preview } } = JSON.parse(body).params;
  assert.equal(token, "job-token");
  if (name === "expire_previews") {
    cloud.sweeps++;
    return Response.json({ result: { structuredContent: { delivery: "posted", body: "" } } });
  }
  await new Promise((resolve) => setTimeout(resolve, preview.state === "building" ? cloud.delay : 0));
  cloud.reports.push(preview);
  const delivery = cloud.answer(preview);
  if (delivery === "error") return Response.json({ result: { isError: true, content: [{ text: "Error executing tool report_preview: GitHub answered 502" }] } });
  return Response.json({ result: { structuredContent: { delivery, body: `${preview.state} body` } } });
};

let imports = 0;
async function act({ state = "open", sha = "abc", fork = "acme/website", ref = "main", apps = "", event = "pull_request" } = {}) {
  Object.assign(process.env, { GITHUB_ACTION_REF: ref, INPUT_APPS: apps });
  const pull = { number: 7, id: 123, state, head: { sha, repo: { full_name: fork } } };
  writeFileSync(join(dir, "event.json"), JSON.stringify(event === "pull_request" ? { repository: { name: "website" }, pull_request: pull } : { schedule: "0 6 * * *" }));
  writeFileSync(join(dir, "calls"), "");
  process.exitCode = undefined;
  await import(`./index.mjs?${imports++}`);
  return readFileSync(join(dir, "calls"), "utf8").split("\n").filter(Boolean);
}
const dev = "--yes holon-types@latest dev --detach --json --session website-pr-7-123 --ttl 168h";
const remove = "--yes holon-types@latest session delete website-pr-7-123";
const sessions = () => JSON.parse(readFileSync(join(dir, "sessions.json"), "utf8"));
const reported = (expected) => cloud.reports.some((report) => isDeepStrictEqual(report, expected));
const building = (...apps) => ({ state: "building", sha: "abc", kept: false, apps });

test("opened reports each app as it builds, then its page, the MCP endpoint and the expiry, with the job's token for Holon", async () => {
  cloud.delay = 100;
  assert.deepEqual(await act(), [dev]);
  await new Promise((resolve) => setTimeout(resolve, 3 * cloud.delay));
  assert.equal(process.exitCode, undefined);
  assert.deepEqual(cloud.reports[0], building());
  assert.ok(reported(building(...session.apps.map(({ name }) => ({ name, state: "building" })))));
  assert.deepEqual(cloud.reports.at(-1), ready);
  assert.equal(cloud.reports.length, 3);
});

test("a ready preview reports only the apps this run built, not the installation's other apps", async () => {
  const others = Array.from({ length: 368 }, (_, index) => ({ name: `app-${index}` }));
  const pages = [{ name: "app-0", url: "https://preview.test/app-0/" }, { name: "directory", url: "https://preview.test/directory/" }];
  writeFileSync(join(dir, "session.json"), JSON.stringify({ ...session, apps: [...others, { name: "directory" }], pages }));
  writeFileSync(join(dir, "progress"), JSON.stringify(["directory building\n", "directory ready in 10.2 s\n"]));
  await act({ apps: "directory" });
  assert.equal(process.exitCode, undefined);
  assert.deepEqual(cloud.reports.at(-1).apps, [{ name: "directory", state: "ready", seconds: 10, path: "/directory/" }]);
});

test("a failed push reports each app's state as it changes, a failed app's output and holon's reason, and fails the job", async () => {
  const long = ["x".repeat(1500), "y".repeat(1500)];
  writeFileSync(join(dir, "progress"), JSON.stringify(["website building\ndocs building\n", `docs failed: npm install: exit status 1\n  npm error 404\n  not found\nagent failed\n  ${long.join("\n  ")}\n`]));
  writeFileSync(join(dir, "fail"), "holon: an app did not start from its source\n");
  await act({ sha: "def" });
  assert.equal(process.exitCode, 1);
  process.exitCode = undefined;
  const failed = [
    { name: "docs", state: "failed", reason: "npm install: exit status 1", output: "npm error 404\nnot found" },
    { name: "agent", state: "failed", output: long.join("\n").slice(-2000) },
  ];
  assert.ok(reported({ ...building({ name: "website", state: "building" }, ...failed), sha: "def" }));
  assert.deepEqual(cloud.reports.at(-1), { state: "failed", sha: "def", kept: false, apps: [{ name: "website", state: "building" }, ...failed], error: "holon: an app did not start from its source" });
});

test("a refused first run reports the link that connects the repository", async () => {
  const refusal = "holon: acme.holon.tools does not trust subject repo:acme/website:pull_request; connect it at https://holon.tools/cloud/?connect=acme.holon.tools";
  writeFileSync(join(dir, "progress"), "[]");
  writeFileSync(join(dir, "fail"), `${refusal}\n`);
  await act();
  process.exitCode = undefined;
  assert.deepEqual(cloud.reports.at(-1), { state: "failed", sha: "abc", kept: false, apps: [], error: refusal });
});

test("closing deletes the preview after Holon Cloud records it", async () => {
  assert.deepEqual(await act({ state: "closed" }), [remove]);
  assert.deepEqual(cloud.reports, [{ state: "closed" }]);
});

test("a pull request Holon Cloud keeps, merged while its first preview was building, gets a preview of its own for 24 hours", async () => {
  await act();
  assert.deepEqual(sessions(), { "website-pr-7-123": "2026-12-24T18:03:00.000Z" });
  cloud.reports = [];
  cloud.answer = ({ state }) => (state === "closed" ? "kept" : "posted");
  await act({ state: "closed" });
  assert.equal(process.exitCode, undefined);
  assert.deepEqual(sessions(), { "website-pr-7-123": "deleting", "website-pr-7-123-merged": "2026-12-18T18:03:00.000Z" });
  assert.deepEqual(cloud.reports.at(-1), { ...ready, kept: true, expires: "2026-12-18T18:03:00.000Z" });
});

test("an event the pull request has moved past builds nothing", async () => {
  cloud.answer = () => "stale";
  assert.deepEqual(await act(), []);
  assert.deepEqual(await act({ state: "closed" }), []);
});

test("without Holon[bot] the job summary shows the preview and the log says where to install it", async () => {
  cloud.answer = () => "not_installed";
  const logged = [];
  const log = console.log;
  console.log = (line) => logged.push(line);
  try {
    assert.deepEqual(await act(), [dev]);
  } finally {
    console.log = log;
  }
  assert.equal(process.exitCode, undefined);
  assert.deepEqual(cloud.reports.map(({ state }) => state), ["building", "ready"]);
  assert.equal(readFileSync(join(dir, "summary"), "utf8"), "ready body\n");
  assert.deepEqual(logged, ["Install Holon[bot] to show the preview on the pull request: https://github.com/apps/holon-bot/installations/new"]);
});

test("when Holon Cloud fails, the preview is still built and the job fails", async () => {
  cloud.answer = () => "error";
  assert.deepEqual(await act(), [dev]);
  assert.equal(process.exitCode, 1);
  process.exitCode = undefined;
});

test("a scheduled run asks Holon Cloud to expire old previews", async () => {
  assert.deepEqual(await act({ event: "schedule" }), []);
  assert.equal(cloud.sweeps, 1);
});

test("a fork does nothing", async () => {
  assert.deepEqual(await act({ fork: "mallory/website" }), []);
  assert.deepEqual(cloud.reports, []);
});

test("apps reach holon dev and a v tag picks that CLI", async () => {
  assert.deepEqual(await act({ apps: " website  docs ", ref: "v0.0.1-dev.104" }), [dev.replace("latest dev", "0.0.1-dev.104 dev website docs")]);
});
