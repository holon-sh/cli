# holon

[![CI](https://github.com/holon-sh/cli/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/holon-sh/cli/actions/workflows/ci.yml)
[![Docs](https://img.shields.io/badge/docs-holonlabs.ai-blue)](https://holonlabs.ai/docs/)
[![Go](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go)](https://go.dev/doc/install)
[![Apache 2.0 License](https://img.shields.io/badge/license-Apache--2.0-green)](LICENSE)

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

An app names the apps it calls where it is made. This example uses the public [Hugging Face](https://huggingface.co/docs/hub/en/hf-mcp-server) MCP server.

```python
app = App("com.example/foo", version="0.1.0", description="Example Foo", requires={"huggingface": {"url": "https://huggingface.co/mcp"}})
```

```ts
const app = new App({ name: "com.example/foo", version: "0.1.0", description: "Example Foo", requires: { huggingface: { url: "https://huggingface.co/mcp" } } });
```

```go
app := holon.NewApp(holon.AppConfig{
	Name: "com.example/foo", Version: "0.1.0", Description: "Example Foo",
	Requires: map[string]holon.Requirement{"huggingface": {URL: "https://huggingface.co/mcp"}},
})
```

Its settings, egress and icons go there too.

Write `Requires` and `Bindings` of a Go app with literals, or with constants of the same package. The app does not compile without the clients of those apps, so `holon` first reads the two from its source.

An app made with another MCP SDK declares the same in a [`server.json`](https://modelcontextprotocol.io/registry/quickstart#step-4-create-server-json) in its folder: its settings as the `environmentVariables` of its package, and the rest under `sh.holon` in the [publisher-provided metadata](https://modelcontextprotocol.io/registry/faq#can-i-add-custom-metadata-when-publishing).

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

Or it serves all this itself: its settings and the members of `sh.holon` in the capability extension `sh.holon/app`, and the rest in MCP's `serverInfo`. An app that has a `server.json` and serves the extension too is refused, so that a limit in one of them is never lost.

### Types

`holon types check` generates the typed clients and type-checks the calls to them. `holon types generate` only generates, for your editor. While `holon dev` runs, it keeps the clients current instead.

It also refuses a function that can reach a call that does more than the function declares: a read calls only reads, and a function that is not destructive calls none that may be, in the project or in another app. A function counts as doing what its code names, through the project's own functions, variables and fields. A variable or a field counts as all that the project assigns to it, except what an awaited call returned (in Go, a call that returns an error). A method of an interface of the project counts as those of each type that fits it, and one of a class as those that override it.

The check doesn't see a function that an object or a closure got to run later, a tool that is called by its name in a string, or the cancelling of a task. It skips tools without annotations. The SDKs don't stop such a call either.

```sh
holon types check
```

Or name a server yourself. If the app requires one with that name, `-s` takes its place.

```sh
holon types check -s huggingface=https://huggingface.co/mcp
```

To read what an app declares, `holon` starts it without its environment and secrets. So connect to other services when a function runs, not before. `holon types` and `holon check` start it on your machine, with the dependencies that you installed. They check a Python app with mypy, which they run with [uv](https://docs.astral.sh/uv/). `holon dev` and `holon deploy` have the installation start it, so they need only the CLI.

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
// error TS2741: Property 'repo_ids' is missing in type '{}' but required in type '{ config?: string | undefined; limit?: number | undefined; offset?: number | undefined; operations?: ("dataset_preview" | "dataset_structure" | "overview")[] | undefined; repo_ids: ...; repo_type?: "dataset" | ... 2 more ... | undefined; split?: string | undefined; }'.

await apps.huggingface.hub_search({ query: "llama" });
// error TS2339: Property 'hub_search' does not exist on type 'Huggingface'.
```

</details>

### Tasks, events and watches

An app's function has more than a plain call when its declaration says so. A task can be started and inspected later, a read can be watched, and an event can be subscribed to from a saved cursor. The generated types follow the declaration, so anything else is a type error.

<details open>
<summary><h4>Python</h4></summary>

```python
from holon.apps import apps

run = await apps.reports.export_orders.start(store="sf")
report = await run.result()
await apps.reports.export_orders.task(run.id).cancel()

async for orders in apps.shop.orders.watch(store="sf"):
    print(orders)

since = await apps.shop.order_placed.now(store="sf")
async for event in apps.shop.order_placed.subscribe(store="sf", since=since):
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

for await (const orders of apps.shop.orders.watch({ store: "sf" })) console.log(orders);

const since = await apps.shop.orderPlaced.now({ store: "sf" });
for await (const { data } of apps.shop.orderPlaced.subscribe({ store: "sf" }, { since })) console.log(data.sku);

await apps.shop.placeOrder.start({ sku: "mug" });
// error TS2339: Property 'start' does not exist on type 'Tool<{ sku: string; }, { id: number; }>'.
```

</details>

### Development Servers

Let's say you have a server that you're still developing, and it's not in any [MCP Registry](https://modelcontextprotocol.io/registry/about) yet.

```python
# bar/app.py
from mcp.server import MCPServer

server = MCPServer("com.example/bar", version="0.1.0", description="Example Bar")


@server.tool()
def greet(name: str) -> str:
    return f"hello {name}"
```

Pass its entry file with `-s`.

```sh
holon types check foo -s bar/app.py
```

<details open>
<summary><h4>Python</h4></summary>

```python
from holon.apps import apps

greeting = await apps.bar.greet(name="world")
greeting.upper()

await apps.bar.greet(name=1)
# error: Argument "name" to "greet" of "Bar" has incompatible type "int"; expected "str"  [arg-type]

await apps.bar.hello(name="world")
# error: "bar" has no attribute "hello"  [attr-defined]

greeting.text
# error: "str" has no attribute "text"  [attr-defined]
```

</details>

<details open>
<summary><h4>TypeScript</h4></summary>

```ts
import { apps } from "#holon-sh";

const greeting = await apps.bar.greet({ name: "world" });
greeting.toUpperCase();

await apps.bar.greet({ name: 1 });
// error TS2322: Type 'number' is not assignable to type 'string'.

await apps.bar.hello({ name: "world" });
// error TS2339: Property 'hello' does not exist on type 'Bar'.

greeting.text;
// error TS2339: Property 'text' does not exist on type 'string'.
```

</details>

## Reference

See the [CLI reference](https://holonlabs.ai/docs/#cli-reference).
