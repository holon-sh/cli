import { after, beforeEach, test } from "node:test";
import assert from "node:assert/strict";
import { subscribe } from "node:diagnostics_channel";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const dir = mkdtempSync(join(tmpdir(), "preview-"));
const write = (name, value) => writeFileSync(join(dir, name), typeof value === "string" ? value : JSON.stringify(value));
after(() => rmSync(dir, { recursive: true }));
function fakeHolon(dir, args) {
  const fs = require("node:fs"), file = (name) => `${dir}/${name}`, flag = (name) => args[args.indexOf(name) + 1];
  const read = (name) => fs.readFileSync(file(name), "utf8");
  fs.appendFileSync(file("calls"), args.join(" ") + "\n");
  const sessions = JSON.parse(read("sessions.json"));
  if (args[2] === "session" && sessions[args[4]]) sessions[args[4]] = "deleting";
  if (args[2] === "dev") {
    for (const [output, reports] of JSON.parse(read("progress"))) {
      fs.writeSync(2, output);
      // Go on once Holon Cloud has received that many reports. Without a limit, a report that never comes would hang the test.
      for (let tries = 0; tries < 3000 && Number(read("received")) < reports; tries++) Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 10);
    }
    const failure = read("fail");
    if (failure) { process.stderr.write(failure); process.exitCode = 1; return; }
    sessions[flag("--session")] = new Date(Date.parse("2026-12-17T18:03:00Z") + parseInt(flag("--ttl")) * 3600 * 1000).toISOString();
    process.stdout.write(JSON.stringify({ ...JSON.parse(read("session.json")), expiresAt: sessions[flag("--session")] }));
  }
  fs.writeFileSync(file("sessions.json"), JSON.stringify(sessions));
}
writeFileSync(join(dir, "npx"), `#!/usr/bin/env node\n(${fakeHolon})(${JSON.stringify(dir)}, process.argv.slice(2));\n`, { mode: 0o755 });
const released = "655ba7fbdefe58da7f6a6497dd01c2fba83ed3f3", unreleased = "e309dce766b8025c3f16352014a2575fa26d86b8";
write("tags", `${unreleased}\trefs/tags/pkg/oauthscope/v0.0.1\n${"0".repeat(40)}\trefs/tags/v0.0.1-dev.104\n${released}\trefs/tags/v0.0.1-dev.138\n`);
writeFileSync(join(dir, "git"), `#!/bin/sh\ncat ${dir}/tags\n`, { mode: 0o755 });
Object.assign(process.env, {
  PATH: `${dir}:${process.env.PATH}`, GITHUB_EVENT_PATH: join(dir, "event.json"), GITHUB_REPOSITORY: "acme/website",
  GITHUB_STEP_SUMMARY: join(dir, "summary"), ACTIONS_ID_TOKEN_REQUEST_URL: "https://token.test/request?api-version=2.0",
  ACTIONS_ID_TOKEN_REQUEST_TOKEN: "runner", INPUT_CLOUD: "https://cloud.test",
});

const session = {
  apps: [{ name: "website" }, { name: "docs" }, { name: "agent" }, { name: "github" }],
  endpoints: [{ name: "website", url: "https://preview.test/mcp/website" }],
  pages: [{ name: "website", url: "https://preview.test/" }, { name: "docs", url: "https://preview.test/docs/" }],
};
const started = "website building\ndocs building\nagent building\ngithub building\n";
const finished = "website ready in 38.2 s\ndocs ready in 40.0 s\nagent ready in 0.6 s\ngithub ready in 0.6 s\n";
const ready = {
  state: "ready", sha: "abc", kept: false, origin: "https://preview.test", expires: "2026-12-24T18:03:00.000Z",
  apps: [
    { name: "website", state: "ready", seconds: 38, path: "/" }, { name: "docs", state: "ready", seconds: 40, path: "/docs/" },
    { name: "agent", state: "ready", seconds: 1 }, { name: "github", state: "ready", seconds: 1 },
  ],
};

let cloud, holonExit, imports = 0;
// The action handles holon's exit before an immediate runs.
subscribe("child_process", ({ process: holon }) => { holonExit = new Promise((resolve) => holon.once("close", () => setImmediate(resolve))); });
beforeEach(() => {
  cloud = { received: 0, reports: [], sweeps: 0, answer: () => "posted" };
  write("received", "0"); write("session.json", session); write("sessions.json", "{}"); write("progress", [[started + finished, 0]]); write("fail", ""); write("summary", "");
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
  if (name === "expire_previews") { cloud.sweeps++; return Response.json({ result: { structuredContent: { delivery: "posted", body: "" } } }); }
  write("received", `${++cloud.received}`);
  const delivery = await cloud.answer(preview);
  cloud.reports.push(preview);
  if (delivery === "error") return Response.json({ result: { isError: true, content: [{ text: "Error executing tool report_preview: GitHub answered 502" }] } });
  return Response.json({ result: { structuredContent: { delivery, body: `${preview.state} body` } } });
};

async function act({ state = "open", sha = "abc", fork = "acme/website", ref = "main", apps = "", event = "pull_request", fail = false } = {}) {
  Object.assign(process.env, { GITHUB_ACTION_REF: ref, INPUT_APPS: apps });
  const pull = { number: 7, id: 123, state, head: { sha, repo: { full_name: fork } } };
  write("event.json", event === "pull_request" ? { repository: { name: "website" }, pull_request: pull } : { schedule: "0 6 * * *" });
  write("calls", "");
  process.exitCode = undefined;
  try {
    await import(`./index.mjs?${imports++}`);
    assert.equal(process.exitCode, fail ? 1 : undefined);
  } finally {
    process.exitCode = undefined;
  }
  return readFileSync(join(dir, "calls"), "utf8").split("\n").filter(Boolean);
}
const dev = "--yes holon-types@latest dev --detach --json --session website-pr-7-123 --ttl 168h";
const remove = "--yes holon-types@latest session delete website-pr-7-123";
const sessions = () => JSON.parse(readFileSync(join(dir, "sessions.json"), "utf8"));
const building = (...apps) => ({ state: "building", sha: "abc", kept: false, apps });

test("opened reports each app as it builds, then its page, the MCP endpoint and the expiry, with the job's token for Holon", async () => {
  write("progress", [[started, 2], [finished, 0]]);
  // Holon finishes while Holon Cloud still handles the report of the apps building, so no report of its last lines follows.
  cloud.answer = async ({ state, apps }) => { if (state === "building" && apps.length) await holonExit; return "posted"; };
  assert.deepEqual(await act(), [dev]);
  assert.deepEqual(cloud.reports, [building(), building(...session.apps.map(({ name }) => ({ name, state: "building" }))), ready]);
});

test("a ready preview reports only the apps this run built, and passes apps and a v tag to holon dev", async () => {
  const others = Array.from({ length: 368 }, (_, index) => ({ name: `app-${index}` }));
  const pages = [{ name: "app-0", url: "https://preview.test/app-0/" }, { name: "directory", url: "https://preview.test/directory/" }];
  write("session.json", { ...session, apps: [...others, { name: "directory" }], pages });
  write("progress", [["directory building\ndirectory ready in 10.2 s\n", 0]]);
  assert.deepEqual(await act({ apps: " directory  docs ", ref: "v0.0.1-dev.104" }), [dev.replace("latest dev", "0.0.1-dev.104 dev directory docs")]);
  assert.deepEqual(cloud.reports.at(-1).apps, [{ name: "directory", state: "ready", seconds: 10, path: "/directory/" }]);
});

test("a commit runs the release made from it, and a commit without a release builds nothing", async () => {
  assert.deepEqual(await act({ ref: released }), [dev.replace("latest", "0.0.1-dev.138")]);
  assert.deepEqual(await act({ ref: unreleased, fail: true }), []);
  assert.equal(cloud.reports.at(-1).error, `holon-sh/cli has no release at ${unreleased}. Pin the action to a release's commit.`);
});

test("a failed push reports each app's state as it changes, a failed app's output and holon's reason, and fails the job", async () => {
  const long = ["x".repeat(1500), "y".repeat(1500)];
  write("progress", [["website building\ndocs building\n", 2], [`docs failed: npm install: exit status 1\n  npm error 404\n  not found\nagent failed\n  ${long.join("\n  ")}\n`, 3]]);
  write("fail", "holon: an app did not start from its source\n");
  await act({ sha: "def", fail: true });
  const failed = [
    { name: "docs", state: "failed", reason: "npm install: exit status 1", output: "npm error 404\nnot found" },
    { name: "agent", state: "failed", output: long.join("\n").slice(-2000) },
  ];
  assert.deepEqual(cloud.reports, [
    ...[[], ["website", "docs"].map((name) => ({ name, state: "building" })), [{ name: "website", state: "building" }, ...failed]].map((apps) => ({ ...building(...apps), sha: "def" })),
    { state: "failed", sha: "def", kept: false, apps: [{ name: "website", state: "building" }, ...failed], error: "holon: an app did not start from its source" },
  ]);
  const refusal = "holon: acme.holon.tools does not trust subject repo:acme/website:pull_request; connect it at https://holon.tools/cloud/?connect=acme.holon.tools";
  write("progress", "[]"); write("fail", `${refusal}\n`);
  await act({ fail: true });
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
  assert.deepEqual(sessions(), { "website-pr-7-123": "deleting", "website-pr-7-123-merged": "2026-12-18T18:03:00.000Z" });
  assert.deepEqual(cloud.reports.at(-1), { ...ready, kept: true, expires: "2026-12-18T18:03:00.000Z" });
});

test("stale events and forks build nothing", async () => {
  assert.deepEqual(await act({ fork: "mallory/website" }), []);
  assert.deepEqual(cloud.reports, []);
  cloud.answer = () => "stale";
  assert.deepEqual(await act(), []);
  assert.deepEqual(await act({ state: "closed" }), []);
});

test("without Holon[bot] the job summary shows the preview and the log says where to install it", async (t) => {
  cloud.answer = () => "not_installed";
  const logged = [];
  t.mock.method(console, "log", (line) => logged.push(line));
  assert.deepEqual(await act(), [dev]);
  assert.deepEqual(cloud.reports.map(({ state }) => state), ["building", "ready"]);
  assert.equal(readFileSync(join(dir, "summary"), "utf8"), "ready body\n");
  assert.equal(logged.length, 1);
  assert.match(logged[0], /https:\/\/github\.com\/apps\/holon-bot\/installations\/new/);
});

test("when Holon Cloud fails, the preview is still built and the job fails", async () => {
  cloud.answer = () => "error";
  assert.deepEqual(await act({ fail: true }), [dev]);
});

test("a scheduled run asks Holon Cloud to expire old previews", async () => {
  assert.deepEqual(await act({ event: "schedule" }), []);
  assert.equal(cloud.sweeps, 1);
});
