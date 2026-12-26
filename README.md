# holon

[![CI](https://github.com/holon-sh/cli/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/holon-sh/cli/actions/workflows/ci.yml)
[![Docs](https://img.shields.io/badge/docs-holonlabs.ai-blue)](https://holonlabs.ai/docs/)
[![Go](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go)](https://go.dev/doc/install)
[![Apache 2.0 License](https://img.shields.io/badge/license-Apache--2.0-green)](LICENSE)
[![Discord](https://img.shields.io/badge/Discord-join-5865F2?logo=discord&logoColor=white)](https://discord.gg/jXExyBdy)

`holon` is a framework for [type-safe](https://holonlabs.ai/docs/#types) [MCP servers](https://modelcontextprotocol.io/docs/learn/server-concepts).

## Install

```sh
curl -fsSL https://holonlabs.ai/install.sh | sh
```

## Example

### Create an app

```sh
holon init foo --lang go  # go
holon init foo --lang py  # python
holon init foo --lang ts  # typescript
```

### Dependencies

Declare dependencies under `sh.holon.requires` in a [`server.json`](https://modelcontextprotocol.io/registry/quickstart#step-4-create-server-json) beside the server ([publisher-provided metadata](https://modelcontextprotocol.io/registry/faq#can-i-add-custom-metadata-when-publishing)). This example uses the public [Hugging Face](https://huggingface.co/docs/hub/en/hf-mcp-server) MCP server.

```json
{
  "name": "com.example/foo",
  "version": "0.1.0",
  "description": "Example Foo",
  "_meta": {
    "io.modelcontextprotocol.registry/publisher-provided": {
      "sh.holon": {
        "requires": {
          "huggingface": { "url": "https://huggingface.co/mcp" }
        }
      }
    }
  }
}
```

### Types

Generate the typed clients, then type-check the calls to them. `holon types check` only reads, so it also runs beside `holon dev`, which keeps the clients current.

```sh
holon types generate
holon types check
```

Or name the servers yourself. Any `-s` replaces the whole `requires` list, so `server.json` is not needed.

```sh
holon types generate -s huggingface=https://huggingface.co/mcp
```

Call the server. A wrong tool name or argument is a type error.

<details open>
<summary><h4>Python</h4></summary>

```python
from holon.apps import apps

await apps.huggingface.hub_repo_details(repo_ids=["openai/gpt-oss-120b"])

await apps.huggingface.hub_repo_details(repo_ids="openai/gpt-oss-120b")
# error: Argument "repo_ids" to "hub_repo_details" of "Huggingface" has incompatible type "str"; expected "list[str]"  [arg-type]

await apps.huggingface.hub_repo_details()
# error: Missing named argument "repo_ids" for "hub_repo_details" of "Huggingface"  [call-arg]

await apps.huggingface.hub_search(query="llama")
# error: "huggingface" has no attribute "hub_search"  [attr-defined]
```

</details>

<details open>
<summary><h4>TypeScript</h4></summary>

```ts
import { apps } from "#holon-sh";

await apps.huggingface.hub_repo_details({ repo_ids: ["openai/gpt-oss-120b"] });

await apps.huggingface.hub_repo_details({ repo_ids: "openai/gpt-oss-120b" });
// error TS2322: Type 'string' is not assignable to type 'string[]'.

await apps.huggingface.hub_repo_details({});
// error TS2741: Property 'repo_ids' is missing in type '{}' but required in type 'MembersWithFiles<{ config?: string | undefined; limit?: number | undefined; offset?: number | undefined; operations?: ("dataset_preview" | "dataset_structure" | "overview")[] | undefined; repo_ids: ...; repo_type?: "dataset" | ... 2 more ... | undefined; split?: string | undefined; }>'.

await apps.huggingface.hub_search({ query: "llama" });
// error TS2339: Property 'hub_search' does not exist on type 'AppClient<{ inputs: Inputs; outputs: Omit<Outputs, "hub_repo_details">; returns: {}; resources: Outputs; subscriptions: Inputs; occurrences: Outputs; }>'.
```

</details>

### Tasks, events and watches

An app's function has more than a plain call when its declaration says so. A function declared with `task: true` can be started and collected later, a read can be watched, and a read with `now` is an event to subscribe to. The generated types follow the declaration, so anything else is a type error.

<details open>
<summary><h4>Python</h4></summary>

```python
from holon.apps import apps
from holon.client import start, subscribe, task, watch

run = await start(apps.reports.export_orders, store="sf")
report = await run.result()
await task(apps.reports.export_orders, run.id).cancel()

async for orders in watch(apps.shop.orders, store="sf"):
    print(orders["orders"])

async for event in await subscribe(apps.shop.order_placed, store="sf"):
    print(event.data["sku"])
```

</details>

<details open>
<summary><h4>TypeScript</h4></summary>

```ts
import { apps } from "#holon-sh";

const run = await apps.reports.exportOrders.start({ store: "sf" });
const report = await run.result();
await apps.reports.exportOrders.task(run.id).cancel();

for await (const { orders } of apps.shop.orders.watch({ store: "sf" })) console.log(orders);

for await (const { data } of await apps.shop.events.subscribe("orderPlaced", { store: "sf" })) console.log(data.sku);

await apps.shop.placeOrder.start({ sku: "mug" });
// error TS2339: Property 'start' does not exist on type '((input: MembersWithFiles<{ sku: string; }, File>, options?: ToolCallOptions | undefined) => Promise<{ id: number; }>) & Preparable<...>'.
```

</details>

### Development Servers

Let's say you have a server that you're still developing, and it's not in any [MCP Registry](https://modelcontextprotocol.io/registry/about) yet.

```python
# bar/server.py
from mcp.server import MCPServer

server = MCPServer("com.example/bar", version="0.1.0", description="Example Bar")


@server.tool()
def greet(name: str) -> str:
    return f"hello {name}"
```

Pass its entry file with `-s`.

```sh
holon types generate foo -s bar/server.py
holon types check foo
```

<details open>
<summary><h4>Python</h4></summary>

```python
from holon.apps import apps

greeting = await apps.bar.greet(name="world")
greeting["result"]

await apps.bar.greet(name=1)
# error: Argument "name" to "greet" of "Bar" has incompatible type "int"; expected "str"  [arg-type]

await apps.bar.hello(name="world")
# error: "bar" has no attribute "hello"  [attr-defined]

greeting["text"]
# error: TypedDict "GreetOutput" has no key "text"  [typeddict-item]
```

</details>

<details open>
<summary><h4>TypeScript</h4></summary>

```ts
import { apps } from "#holon-sh";

const greeting = await apps.bar.greet({ name: "world" });
greeting.result;

await apps.bar.greet({ name: 1 });
// error TS2322: Type 'number' is not assignable to type 'string'.

await apps.bar.hello({ name: "world" });
// error TS2339: Property 'hello' does not exist on type 'AppClient<{ inputs: Inputs; outputs: Outputs; returns: {}; resources: {}; subscriptions: {}; occurrences: {}; }>'.

greeting.text;
// error TS2339: Property 'text' does not exist on type '{ result: string; }'.
```

</details>

## Pull Request Previews

`holon preview` gives each pull request its own development session. [Install Holon[bot]](https://github.com/apps/holon-bot/installations/new) on the repository to show it in one comment and a GitHub deployment, name the installation as `origin` in `holon.yaml`, and add `.github/workflows/preview.yml`:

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
      - run: npx --yes holon-types preview
```

This runs the latest CLI. To pin it, name a release: `holon-types@VERSION`.

The job signs in with the token GitHub gives it, so the workflow stores no secret. Until the repository is connected to the project, the job fails with a link that connects it. Closing the pull request deletes the session, unless it merged before its preview was ready: that preview stays for 24 hours. Any other preview expires 7 days after its last push, and the daily run takes its links out of the comment. Pull requests from forks get none.

## Community

Ask questions and share what you're building on the [Holon Discord](https://discord.gg/jXExyBdy).

## Reference

See the [CLI reference](https://holonlabs.ai/docs/#cli-reference).
