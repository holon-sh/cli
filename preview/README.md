# Holon preview

Every pull request gets its own Holon development session. Holon[bot] keeps one comment on the pull request, edited in place, that says whether it is building, ready or failed, with the run's log and the commit it serves. Its table lists each app the run builds, not the installation's other apps, then whether it is ready or why it failed, and the path of its page. Under the table, an app whose install or build failed shows the last lines of its output. A ready preview also shows its MCP endpoint. Holon[bot] also shows it as a deployment to the `Holon Preview` environment, with a link to its page, and as a `Holon Preview` status on the commit, with a link to the run's log.

Closing the pull request deletes the session, unless the pull request merged before its preview was ready: that preview stays for 24 hours, so the change can still be reviewed. Any other preview expires 7 days after its last push. Pull requests from forks get none.

[Install Holon[bot]](https://github.com/apps/holon-bot/installations/new) on the repository, and name the installation in `holon.yaml`:

```yaml
origin: acme.holon.tools
```

Add `.github/workflows/preview.yml`:

```yaml
name: Preview
on:
  pull_request:
    types: [opened, synchronize, reopened, closed]
  schedule:
    - cron: "0 6 * * *"
permissions:
  contents: read
  id-token: write
concurrency: preview-${{ github.event.number }}
jobs:
  preview:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: actions/setup-node@v7
        with:
          node-version: 24
      - uses: holon-sh/cli/preview@main
        with:
          install: npm ci
```

`holon dev` starts each app in the job, without its settings, to read what it declares. So the job needs the toolchains and the installed dependencies of the apps. The workflow above is for a TypeScript app that installs with npm. Before the Action, set up the versions that your apps use:

- Go: [`actions/setup-go`](https://github.com/actions/setup-go). A Go app needs no `install`.
- Python: [`astral-sh/setup-uv`](https://github.com/astral-sh/setup-uv), with `install: uv sync --locked`.
- TypeScript: [`actions/setup-node`](https://github.com/actions/setup-node) with Node.js 22 or later, and pnpm if the app uses it.

`install` is a Bash command that runs at the root of the repository. For apps in several folders, give it several lines, such as `npm ci --prefix web` and `uv sync --locked --project api`. The Action runs it only when it builds a preview, and if it fails, the comment shows its output.

The job signs in with the token GitHub gives it, so the workflow stores no secret. The same token tells Holon Cloud which repository and pull request the job is for, and Holon Cloud posts the comment, deployment and status as Holon[bot]. The daily run takes the links out of the comments of previews that expired. Without Holon[bot] on the repository, the preview is still built, the job's summary shows the comment instead, and closing the pull request always deletes the preview. Until the repository is connected to the project, the job fails with a link that connects it; an owner of the project follows it and re-runs the job.

To preview only some apps, list them, separated by spaces: `with: {apps: website}`. `@main` runs the latest CLI. A release tag such as `@v0.0.1-dev.104` runs the CLI of that release.
