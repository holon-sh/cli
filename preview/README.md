# Holon preview

Every pull request gets its own Holon development session, linked from one comment that each push updates. Closing the pull request deletes the session; pull requests from forks get none.

Name the installation in `holon.yaml`:

```yaml
origin: acme.holonlabs.io
```

Add `.github/workflows/preview.yml`:

```yaml
name: Preview
on:
  pull_request:
    types: [opened, synchronize, reopened, closed]
permissions:
  contents: read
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

The job signs in with the token GitHub gives it, so the workflow stores no secret. Until the repository is connected to the project, the job fails with a link that connects it; an owner of the project follows it and re-runs the job.

To preview only some apps, list them, separated by spaces: `with: {apps: website}`. `@main` runs the latest CLI. A release tag such as `@v0.0.1-dev.104` runs the CLI of that release.
