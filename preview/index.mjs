import { readFileSync } from "node:fs";
import { execFile } from "node:child_process";
import { createInterface } from "node:readline";
import { promisify } from "node:util";

const marker = "<!-- holon-preview";
const ttl = 168;
const keptTtl = 24;
const { pull_request: pull, repository } = JSON.parse(readFileSync(process.env.GITHUB_EVENT_PATH, "utf8"));
const run = `${process.env.GITHUB_SERVER_URL}/${process.env.GITHUB_REPOSITORY}/actions/runs/${process.env.GITHUB_RUN_ID}`;
const version = /^v(\d.*)$/.exec(process.env.GITHUB_ACTION_REF)?.[1] ?? "latest";

function holon(args, progress = () => {}) {
  const command = promisify(execFile)("npx", ["--yes", `holon-types@${version}`, ...args], { maxBuffer: Infinity });
  command.child.stdin.end();
  command.child.stderr.pipe(process.stderr);
  createInterface({ input: command.child.stderr }).on("line", progress);
  return command.then(({ stdout }) => stdout);
}

async function github(method, path, body) {
  const response = await fetch(`${process.env.GITHUB_API_URL}/repos/${process.env.GITHUB_REPOSITORY}/${path}`, {
    method,
    headers: { Authorization: `Bearer ${process.env["INPUT_GITHUB-TOKEN"]}`, Accept: "application/vnd.github+json" },
    body: body && JSON.stringify(body),
  });
  if (!response.ok) throw Object.assign(new Error(`GitHub ${method} ${path}: ${response.status}`), { status: response.status });
  return response.json();
}

const deploy = (path, body) =>
  github("POST", path, body).catch((error) => {
    if (error.status !== 403) throw error;
    console.log("Grant the job deployments: write to show the preview as a GitHub deployment.");
    return {};
  });

const status = (id, state, url) => id && deploy(`deployments/${id}/statuses`, { state, environment_url: url, log_url: run, auto_inactive: false });
const ours = (comment) => comment.user.type === "Bot" && comment.body.startsWith(marker);
const edit = (comment, update) =>
  github("PATCH", `issues/comments/${comment.id}`, update).catch((error) => {
    if (error.status !== 403) throw error;
  });
const stateOf = (comment) => JSON.parse(new RegExp(`^${marker} (.*?) -->`).exec(comment.body)?.[1] ?? "{}");
const body = (state, headline, ...lines) => [`${marker} ${JSON.stringify(state)} -->`, `**Holon preview** · ${headline}`, ...lines].filter(Boolean).join("\n\n");
const time = (iso) => new Date(iso).toISOString().slice(0, 16).replace("T", " ") + " UTC";

async function* comments(path, query = "") {
  for (let page = 1, batch = []; page === 1 || batch.length === 100; page++) {
    batch = await github("GET", `${path}?${query}per_page=100&page=${page}`);
    yield* batch.filter(ours);
  }
}

async function sweep() {
  const since = new Date(Date.now() - 2 * ttl * 3600 * 1000).toISOString();
  for await (const comment of comments("issues/comments", `since=${since}&`)) {
    const { deployment, expires, ...state } = stateOf(comment);
    if (!(Date.parse(expires) < Date.now())) continue;
    await status(deployment, "inactive");
    await edit(comment, { body: body(state, `Expired at ${time(expires)} · [Re-run the job](${state.run}) to bring it back`) });
  }
}

async function main() {
  if (!pull) return sweep();
  if (pull.head.repo?.full_name !== process.env.GITHUB_REPOSITORY) return console.log("Pull requests from forks get no preview.");
  const current = await github("GET", `pulls/${pull.number}`);
  if (current.state !== pull.state || current.head.sha !== pull.head.sha) return console.log("The pull request has changed since this event.");
  const pr = `-pr-${pull.number}-${pull.id}`;
  const named = (suffix) => repository.name.toLowerCase().replaceAll(/[^a-z0-9]+/g, "-").slice(0, 63 - suffix.length).replaceAll(/^-+|-+$/g, "") + suffix;
  const session = named(pr);
  let comment;
  for await (const found of comments(`issues/${pull.number}/comments`)) comment = found;
  const state = comment ? stateOf(comment) : {};
  const write = async (...lines) => {
    const update = { body: body(state, ...lines) };
    comment = (comment && (await edit(comment, update))) ?? (await github("POST", `issues/${pull.number}/comments`, update));
  };
  const readyBeforeMerge = Date.parse(state.ready) < Date.parse(pull.merged_at);
  const kept = pull.merged && !readyBeforeMerge;
  if (pull.state === "closed" && !kept) {
    await holon(["session", "delete", session]);
    await status(state.deployment, "inactive");
    Object.assign(state, { deployment: undefined, expires: undefined });
    if (comment) await write("Deleted when the pull request closed");
    return;
  }
  const { sha } = pull.head;
  const { id } = await deploy("deployments", { ref: sha, environment: "Holon preview", transient_environment: true, auto_merge: false, required_contexts: [] });
  await status(state.deployment, "inactive");
  await status(id, "in_progress");
  Object.assign(state, { deployment: id, expires: undefined, run });
  const apps = new Map();
  const table = () => apps.size && ["| App | Status | Page |", "| --- | --- | --- |", ...[...apps].map(([name, { status, page = "" }]) => `| ${name} | ${status} | ${page} |`)].join("\n");
  const pending = () => write(`Building at ${sha} · [Log](${run})`, table());
  let edits = Promise.resolve();
  let queued;
  const progress = (line) => {
    const [, name, building, seconds, reason] = /^([\w-]+) (?:(building)|ready in ([\d.]+) s|failed(: .*)?)$/.exec(line) ?? [];
    if (!name) return;
    apps.set(name, { status: building ? "Building" : seconds ? `Ready in ${Math.round(seconds)} s` : `Failed${reason?.replaceAll("|", "\\|") ?? ""}` });
    queued ??= edits = edits.then(() => {
      queued = undefined;
      return pending();
    }).catch((error) => console.error(error.message));
  };
  await pending();
  let dev;
  try {
    if (kept) await holon(["session", "delete", session]);
    const [target, hours] = kept ? [named(`${pr}-merged`), keptTtl] : [session, ttl];
    dev = JSON.parse(await holon(["dev", ...process.env.INPUT_APPS.split(/\s+/).filter(Boolean), "--detach", "--json", "--session", target, "--ttl", `${hours}h`], progress).finally(() => edits));
  } catch (error) {
    const lines = (error.stderr || error.message).trim().split("\n");
    const reason = lines.slice(lines.findLastIndex((line) => line.startsWith("holon: "))).join("\n");
    for (const app of apps.values()) if (app.status === "Building") app.status = "Not updated";
    await status(id, "failure");
    await write(`Failed at ${sha} · [Log](${run})`, table(), "```\n" + reason + "\n```", ...[...reason.matchAll(/ at (https:\/\/\S+)/g)].map(([, url]) => url));
    process.exitCode = 1;
    return;
  }
  const origin = new URL(dev.endpoints[0].url).origin;
  const pages = await Promise.all(dev.apps.map(async ({ name, mount = `/${name}` }) => {
    const path = `${mount.replace(/\/$/, "")}/`;
    const response = await fetch(origin + path, { headers: { Accept: "text/html" }, redirect: "manual" });
    return response.status < 400 && path;
  }));
  dev.apps.forEach(({ name }, index) => apps.set(name, { status: "Ready", ...apps.get(name), page: pages[index] ? `[${pages[index]}](${origin}${pages[index]})` : "No page" }));
  state.ready ??= new Date().toISOString();
  state.expires = dev.expiresAt;
  const page = pages.find(Boolean);
  await status(id, "success", page && origin + page);
  await write(
    `Ready at ${sha} · [Log](${run})`,
    table(),
    `**MCP** \`${origin}/mcp\``,
    kept ? `Merged before its preview was ready, so it stays until ${time(state.expires)}.` : `Deleted when the pull request closes, or at ${time(state.expires)} unless a push renews it.`,
  );
}

await main().catch((error) => {
  console.error(error.message);
  process.exitCode = 1;
});
