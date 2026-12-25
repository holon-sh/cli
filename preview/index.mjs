import { appendFileSync, readFileSync } from "node:fs";
import { execFile } from "node:child_process";
import { createInterface } from "node:readline";
import { promisify } from "node:util";

const changed = "The pull request has changed since this event.";
const { pull_request: pull, repository } = JSON.parse(readFileSync(process.env.GITHUB_EVENT_PATH, "utf8"));
const ref = process.env.GITHUB_ACTION_REF;
let last;

async function release() {
  if (!/^[0-9a-f]{40}$/.test(ref)) return /^v(\d.*)$/.exec(ref)?.[1] ?? "latest";
  const { stdout } = await promisify(execFile)("git", ["ls-remote", "--tags", "https://github.com/holon-sh/cli"]);
  const version = new RegExp(`^${ref}\trefs/tags/v(\\d.*)$`, "m").exec(stdout)?.[1];
  if (!version) throw new Error(`holon-sh/cli has no release at ${ref}. Pin the action to a release's commit.`);
  return version;
}

async function holon(args, progress) {
  const command = promisify(execFile)("npx", ["--yes", `holon-types@${await release()}`, ...args], { maxBuffer: Infinity });
  command.child.stdin.end();
  command.child.stderr.pipe(process.stderr);
  if (progress) createInterface({ input: command.child.stderr }).on("line", progress);
  return command.then(({ stdout }) => stdout);
}

async function cloud(name, args) {
  const issued = await fetch(`${process.env.ACTIONS_ID_TOKEN_REQUEST_URL}&audience=${encodeURIComponent("https://holon.tools")}`, {
    headers: { Authorization: `Bearer ${process.env.ACTIONS_ID_TOKEN_REQUEST_TOKEN}` },
  });
  if (!issued.ok) throw new Error("Grant the job id-token: write so Holon[bot] can show the preview.");
  const { value: token } = await issued.json();
  const response = await fetch(new URL("/mcp/cloud", process.env.INPUT_CLOUD), {
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json, text/event-stream" },
    body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "tools/call", params: { name, arguments: { token, ...args } } }),
  });
  const { result, error } = await response.json();
  if (error || result.isError) throw new Error(`Holon Cloud: ${error?.message ?? result.content[0].text}`);
  return (last = result.structuredContent);
}

const fail = (error) => { console.error(error.message); process.exitCode = 1; };
const report = (preview) => cloud("report_preview", { preview }).catch(fail);

async function main() {
  if (!pull) return cloud("expire_previews", {});
  if (pull.head.repo?.full_name !== process.env.GITHUB_REPOSITORY) return console.log("Pull requests from forks get no preview.");
  const pr = `-pr-${pull.number}-${pull.id}`;
  const named = (suffix) => repository.name.toLowerCase().replaceAll(/[^a-z0-9]+/g, "-").slice(0, 63 - suffix.length).replaceAll(/^-+|-+$/g, "") + suffix;
  const session = named(pr);
  const kept = pull.state === "closed";
  if (kept) {
    const answer = await report({ state: "closed" });
    if (answer?.delivery === "stale") return console.log(changed);
    await holon(["session", "delete", session]);
    if (answer?.delivery !== "kept") return;
  }
  const { sha } = pull.head;
  const apps = new Map();
  const update = (preview) => report({ sha, kept, apps: [...apps].map(([name, app]) => ({ name, ...app })), ...preview });
  let edits = Promise.resolve(), queued, done = false, failed;
  const progress = (line) => {
    if (line.startsWith("  ")) {
      if (failed) failed.output = [failed.output, line.slice(2)].filter(Boolean).join("\n").slice(-2000);
      return;
    }
    const [, name, building, seconds, failure, reason] = /^([a-z0-9-]+) (?:(building)|ready in ([\d.]+) s|(failed)(?:: (.*))?)$/.exec(line) ?? [];
    failed = failure && { state: "failed", reason: reason?.slice(0, 500) || undefined };
    if (!name) return;
    apps.set(name, building ? { state: "building" } : seconds ? { state: "ready", seconds: Math.round(seconds) } : failed);
    if (last?.delivery === "posted") queued ??= edits = edits.then(() => ((queued = undefined), done || update({ state: "building" })));
  };
  if ((await update({ state: "building" }))?.delivery === "stale") return console.log(changed);
  let dev;
  try {
    const [target, hours] = kept ? [named(`${pr}-merged`), 24] : [session, 168];
    dev = JSON.parse(await holon(["dev", ...process.env.INPUT_APPS.split(/\s+/).filter(Boolean), "--detach", "--json", "--session", target, "--ttl", `${hours}h`], progress).finally(() => ((done = true), edits)));
  } catch (error) {
    const lines = (error.stderr || error.message).trim().split("\n");
    const reason = lines.slice(lines.findLastIndex((line) => line.startsWith("holon: "))).join("\n");
    await update({ state: "failed", error: reason.slice(-4000) || "holon dev failed" });
    process.exitCode = 1;
    return;
  }
  const paths = new Map(dev.pages?.map(({ name, url }) => [name, new URL(url).pathname]));
  for (const [name, app] of apps) app.path = paths.get(name);
  await update({ state: "ready", origin: new URL(dev.endpoints[0].url).origin, expires: dev.expiresAt });
}

await main().catch(fail);
if (last?.delivery === "not_installed") {
  if (last.body) appendFileSync(process.env.GITHUB_STEP_SUMMARY, `${last.body}\n`);
  console.log("Install Holon[bot] to show the preview on the pull request: https://github.com/apps/holon-bot/installations/new");
}
