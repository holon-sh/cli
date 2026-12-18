# Holon preview

Every pull request gets its own Holon development session. One comment, edited in place, says whether it is building, ready or failed, with the run's log and the commit it serves. Its table lists every app as it builds, then whether it is ready or why it failed, and the path of its page. A ready preview also shows its MCP endpoint. GitHub also shows it as a deployment to the `Holon preview` environment, with a link to its page.

Closing the pull request deletes the session, unless the pull request merged before its preview was ready: that preview stays for 24 hours, so the change can still be reviewed. Any other preview expires 7 days after its last push. Pull requests from forks get none.

Name the installation in `holon.yaml`:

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
  deployments: write
  id-token: write
  pull-requests: write
concurrency: preview-${{ github.event.number }}
jobs:
  preview:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: holon-sh/cli/preview@main
```

The job signs in with the token GitHub gives it, so the workflow stores no secret. The daily run takes the links out of the comments of previews that expired. Without `deployments: write`, the job keeps the comment and skips the deployment. Until the repository is connected to the project, the job fails with a link that connects it; an owner of the project follows it and re-runs the job.

To comment as your repository's own GitHub App instead of `github-actions`, pass a token from `actions/create-github-app-token` to `github-token`, with pull requests and deployments write.

To preview only some apps, list them, separated by spaces: `with: {apps: website}`. `@main` runs the latest CLI. A release tag such as `@v0.0.1-dev.104` runs the CLI of that release.
