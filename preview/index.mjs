import { readFileSync } from "node:fs";
import { execFileSync } from "node:child_process";

const marker = "<!-- holon-preview -->";
const { pull_request: pull, repository } = JSON.parse(readFileSync(process.env.GITHUB_EVENT_PATH, "utf8"));
const suffix = `-pr-${pull.number}-${pull.id}`;
const session = repository.name.toLowerCase().replaceAll(/[^a-z0-9]+/g, "-").slice(0, 63 - suffix.length).replaceAll(/^-+|-+$/g, "") + suffix;
const version = /^v(\d.*)$/.exec(process.env.GITHUB_ACTION_REF)?.[1] ?? "latest";

function holon(...args) {
  return execFileSync("npx", ["--yes", `holon-types@${version}`, ...args], { stdio: ["ignore", "pipe", "inherit"], encoding: "utf8" });
}

async function github(method, path, body) {
  const response = await fetch(`${process.env.GITHUB_API_URL}/repos/${process.env.GITHUB_REPOSITORY}/${path}`, {
    method,
    headers: { Authorization: `Bearer ${process.env["INPUT_GITHUB-TOKEN"]}`, Accept: "application/vnd.github+json" },
    body: body && JSON.stringify(body),
  });
  if (!response.ok) throw new Error(`GitHub ${method} ${path}: ${response.status}`);
  return response.json();
}

async function main() {
  if (pull.head.repo?.full_name !== process.env.GITHUB_REPOSITORY) return console.log("Pull requests from forks get no preview.");
  const current = await github("GET", `pulls/${pull.number}`);
  if (current.state !== pull.state || current.head.sha !== pull.head.sha) return console.log("The pull request has changed since this event.");
  if (pull.state === "closed") return holon("session", "delete", session);
  const selected = process.env.INPUT_APPS.split(/\s+/).filter(Boolean);
  const { apps, endpoints } = JSON.parse(holon("dev", ...selected, "--detach", "--json", "--session", session, "--ttl", "168h"));
  const origin = new URL(endpoints[0].url).origin;
  const pages = [];
  for (const app of apps.filter((app) => app.source)) {
    const url = `${origin}${(app.mount ?? `/${app.name}`).replace(/\/$/, "")}/`;
    const response = await fetch(url, { headers: { Accept: "text/html" }, redirect: "manual" });
    if (response.status < 400) pages.push(`- [${app.name}](${url})`);
  }
  const body = [marker, "### Holon preview", pages.join("\n"), `At ${pull.head.sha}. Updated on every push and removed when the pull request closes.`].join("\n\n");
  let mine;
  for (let page = 1, batch = []; !mine && (page === 1 || batch.length === 100); page++) {
    batch = await github("GET", `issues/${pull.number}/comments?per_page=100&page=${page}`);
    mine = batch.find((comment) => comment.body.startsWith(marker));
  }
  await (mine ? github("PATCH", `issues/comments/${mine.id}`, { body }) : github("POST", `issues/${pull.number}/comments`, { body }));
}

main().catch((error) => {
  console.error(error.message);
  process.exitCode = 1;
});
