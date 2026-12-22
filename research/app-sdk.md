# App SDK study: what this branch changes in the CLI

This branch is one of three that hold a research prototype: a way to write Holon apps as plain functions over the MCP
SDKs. It is not ready to merge. The whole record of the study, written for someone assessing it, is in the folder
`research/app-sdk/` on the same branch (`claude/dreamy-cori-yvq3mn`) of `holon-sh/sdk-ts`: the intent, the interface,
the history, what was checked, what is open, and every reviewer report. Start with its `README.md`.

## What changed here

| File | Change |
|---|---|
| `tooling/typescript/runner.mjs` | Loads the reader of function signatures from the app's own SDK, where its SDK has one (`holon-sh/signatures`), and reports a missing TypeScript the way a missing package is reported. |
| `tooling/typescript/sandbox.mjs` | Leaves that reader on the `import.meta` of each of the app's files, since the app is evaluated here without a file system. |
| `pkg/tooling/cli-tooling-ts.zip` | Rebuilt from the two files above. |
| `pkg/scaffold/scaffold.go` | The TypeScript scaffold asks for TypeScript `^7.1.2`. |
| `pkg/typegen/source.go` | A Python entry that imports `holon` is recognised as a server. |

That is 27 changed lines of tooling. The generator and the generated clients are as they are on `main`: an earlier
version of the prototype generated a module for functions and scanned an app's source for an import, and both were
removed after review showed the scan could break an app written with the MCP SDK alone.

## What an app written with the MCP SDK sees

Nothing. The reader is called only when an app calls `defineApp` or `addFunctions` from `holon-sh/app`. A raw scaffold
app's contract from this branch is byte-identical to the one from `main`.

## What was run

`go test ./pkg/typegen/ ./pkg/installation/ ./pkg/scaffold/ ./pkg/cli/` and the `tooling/typescript` tests pass. No
test in this repository exercises a functions app: the tooling's own tests run on TypeScript 5.9, which cannot read
types the way the SDK's reader does. That path was checked with the built binary on the example apps in the sdk-ts
folder. `holon dev` and `holon deploy` were not run.

## Found in this repository and not fixed

- `holon init --lang ts` writes an app that fails `holon types generate`: the template calls `page.serve(server)`,
  which no longer exists.
- `holon check` crashes on a TypeScript 7 app that has a hook and a `tsconfig.json`, because the extra type check uses
  the pre-7 compiler API.
- The TypeScript tooling and its tests run on TypeScript 5.9.
- The contract sandbox can be escaped during `holon types generate`. Its own comment says it is not a security
  boundary.

The sdk-ts folder's `STATUS.md` has the full list.
