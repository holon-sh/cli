package typegen

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/mcpcontract"
)

// fileInfo is a recursive entry holding an owner. Tools walk and stat both define it, in their inputs
// and their outputs.
const fileInfo = `"FileInfo":{"type":"object","additionalProperties":false,"required":["name"],"properties":{"name":{"type":"string"},"owner":{"$ref":"#/$defs/Owner"},"children":{"type":"array","items":{"$ref":"#/$defs/FileInfo"}}}},
	"Owner":{"type":"object","additionalProperties":false,"required":["login"],"properties":{"login":{"type":"string"}}}`

// A compiler that rejects any of recursiveSchema's odd entries rejects the whole generated client:
// Knot and Tangle reach themselves through nothing that can be declared, and Wrap only reaches a
// type that does. The rest of Pair needs its own spelling in TypeScript, Spiral merges with itself,
// which Python can only do by inlining, and Ring requires itself, which a Go struct cannot hold by
// value. Chain only names Link, so Link is the type declared.
const recursiveSchema = `{"type":"object","additionalProperties":false,"required":["root"],"properties":{
	"root":{"$ref":"#/$defs/FileInfo"},
	"tree":{"$ref":"#/$defs/Tree"},
	"rows":{"$ref":"#/$defs/Rows"},
	"index":{"$ref":"#/$defs/Index"},
	"left":{"$ref":"#/$defs/Left"},
	"wrapped":{"allOf":[{"$ref":"#/$defs/FileInfo"}]},
	"optional":{"anyOf":[{"$ref":"#/$defs/FileInfo"},{"type":"null"}]},
	"extended":{"allOf":[{"$ref":"#/$defs/FileInfo"},{"type":"object","properties":{"size":{"type":"integer"}}}]},
	"pair":{"$ref":"#/$defs/Pair"},
	"knot":{"$ref":"#/$defs/Wrap"},
	"tangle":{"$ref":"#/$defs/TangleA"},
	"spiral":{"$ref":"#/$defs/Spiral"},
	"ring":{"$ref":"#/$defs/Ring"},
	"chain":{"$ref":"#/$defs/Chain"},
	"self":{"$ref":"#"}},
"$defs":{` + fileInfo + `,
	"Tree":{"anyOf":[{"type":"string"},{"type":"array","items":{"$ref":"#/$defs/Tree"}}]},
	"Rows":{"type":"array","items":{"$ref":"#/$defs/Rows"}},
	"Index":{"type":"object","additionalProperties":{"$ref":"#/$defs/Index"}},
	"Left":{"type":"object","additionalProperties":false,"required":["right"],"properties":{"right":{"$ref":"#/$defs/Right"}}},
	"Right":{"type":"object","additionalProperties":false,"properties":{"left":{"$ref":"#/$defs/Left"}}},
	"Pair":{"type":"array","prefixItems":[{"type":"string"}],"items":{"$ref":"#/$defs/Pair"}},
	"Wrap":{"anyOf":[{"$ref":"#/$defs/Knot"}]},
	"Knot":{"anyOf":[{"$ref":"#/$defs/Knot"},{"type":"string"}]},
	"TangleA":{"anyOf":[{"type":"object","properties":{"x":{"$ref":"#/$defs/TangleB"}}},{"$ref":"#/$defs/TangleB"}]},
	"TangleB":{"anyOf":[{"$ref":"#/$defs/TangleA"},{"type":"object","properties":{"y":{"$ref":"#/$defs/TangleB"}}}]},
	"Spiral":{"type":"object","additionalProperties":false,"properties":{"next":{"allOf":[{"$ref":"#/$defs/Spiral"},{"type":"object","properties":{"extra":{"type":"string"}}}]}}},
	"Ring":{"type":"object","additionalProperties":false,"required":["next"],"properties":{"next":{"$ref":"#/$defs/Ring"}}},
	"Chain":{"$ref":"#/$defs/Link"},
	"Link":{"type":"object","additionalProperties":false,"properties":{"chain":{"$ref":"#/$defs/Chain"},"next":{"$ref":"#/$defs/Link"}}}}}`

// statInput does not declare additional properties, which closes an input that names its fields.
// Two of its objects are open: one names a field and allows others, and one names none.
const statInput = `{"type":"object","properties":{"file":{"$ref":"#/$defs/FileInfo"},
	"open":{"type":"object","properties":{"state":{"type":"string"}},"additionalProperties":true},"free":{"type":"object"}},"$defs":{` + fileInfo + `}}`

// openFileInfo has the common shape of a recursive output: its objects name fields without declaring
// additionalProperties, and render as closed ones do.
const openFileInfo = `"$defs":{"FileInfo":{"type":"object","required":["name"],"properties":{"name":{"type":"string"},"children":{"type":"array","items":{"$ref":"#/$defs/FileInfo"}}}}}`

// openFileTree is openFileInfo's FileInfo as a whole output.
const openFileTree = `{"$ref":"#/$defs/FileInfo",` + openFileInfo + `}`

const editsSchema = `{"type":"object","required":["edits"],"properties":{"edits":{"type":"array","items":{
	"oneOf":[{"$ref":"#/$defs/Updated"},{"$ref":"#/$defs/Removed"}],
	"discriminator":{"propertyName":"op","mapping":{"cell.updated":"#/$defs/Updated","cell.removed":"#/$defs/Removed"}}}}},
"$defs":{
	"Updated":{"type":"object","required":["id","code"],"properties":{"op":{"const":"cell.updated","default":"cell.updated","type":"string"},"id":{"type":"string"},"code":{"type":"string"}}},
	"Removed":{"type":"object","required":["id"],"properties":{"op":{"const":"cell.removed","default":"cell.removed","type":"string"},"id":{"type":"string"}}}}}`

const pets = `openapi: 3.1.1
info: {title: Pets, version: '1'}
servers: [{url: 'https://pets.example.test'}]
paths:
  /pets:
    get:
      operationId: listPets
      responses:
        '200': {description: ok, content: {application/json: {schema: {type: array, items: {$ref: '#/components/schemas/Pet'}}}}}
  /pets/{id}:
    get:
      operationId: getPet
      parameters: [{name: id, in: path, required: true, schema: {type: string}}]
      responses:
        '200': {description: ok, content: {application/json: {schema: {$ref: '#/components/schemas/Pet'}}}}
components:
  schemas:
    Pet: {type: object, required: [name], properties: {name: {type: string}, owner: {type: [string, 'null']}, toy: {allOf: [{$ref: '#/components/schemas/Toy'}], description: A reference with a description}}}
    Toy: {type: object, properties: {name: {type: string}}}
`

// generateClients writes app's clients for orders and its event, for scheduler, for the OpenAPI
// document pets, and for files: recursiveSchema as tool walk, statInput as tool stat, openFileInfo
// as tool list and as two resources, and as tool nest a keyword input that is a map of itself, which
// Python cannot unpack as a TypedDict. The resources share their FileInfo as walk and stat share
// theirs, so the two declarations would take the same name. With an entry, app has its own server.
func generateClients(t *testing.T, app, target, entry string) {
	t.Helper()
	orders := ordersMetadata()
	orders.Schema.Events = []mcpcontract.Event{{Name: "cells.edited",
		Input:   json.RawMessage(`{"type":"object","properties":{"notebook":{"type":"string"}},"required":["notebook"],"additionalProperties":false}`),
		Payload: json.RawMessage(editsSchema)}}
	scheduler := &mcpcontract.Metadata{Identity: mcpcontract.Identity{Name: "example.com/scheduler", Version: "1.0.0"},
		Schema: &mcpcontract.Contract{Tools: []mcpcontract.Tool{
			{Name: "schedule", Input: json.RawMessage(`{"type":"object","required":["plan"],"properties":{"plan":{"type":"object"}}}`)},
		}}}
	files := &mcpcontract.Metadata{
		Identity: mcpcontract.Identity{Name: "example.com/files", Version: "1.0.0"},
		Schema: &mcpcontract.Contract{
			Tools: []mcpcontract.Tool{
				{Name: "walk", Input: json.RawMessage(recursiveSchema), Output: json.RawMessage(recursiveSchema)},
				{Name: "stat", Input: json.RawMessage(statInput), Output: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["file"],"properties":{"file":{"$ref":"#/$defs/FileInfo"}},"$defs":{` + fileInfo + `}}`)},
				{Name: "list", Input: json.RawMessage(`{"type":"object","additionalProperties":false}`), Output: json.RawMessage(`{"type":"object","required":["files"],"properties":{"files":{"type":"array","items":{"$ref":"#/$defs/FileInfo"}}},` + openFileInfo + `}`)},
				{Name: "nest", Input: json.RawMessage(`{"type":"object","additionalProperties":{"anyOf":[{"$ref":"#"},{"type":"null"}]}}`)},
			},
			Resources: []mcpcontract.Resource{
				{URI: "files://root", Output: json.RawMessage(openFileTree)},
				{URI: "files://home", Output: json.RawMessage(openFileTree)},
			},
		},
	}
	put(t, app, "pets.yaml", pets)
	c := Consumer{Name: "caller", Dir: app, Targets: []string{target}, Sources: []Source{
		{Server: document(t, orders)}, {Server: document(t, scheduler)}, {Server: document(t, files)}, {Alias: "pets", Server: OpenAPI(filepath.Join(app, "pets.yaml"))},
	}}
	var options Options
	if entry != "" {
		put(t, app, "server/"+entry, "")
		put(t, app, "server/server.json", string(mustJSON(t, map[string]any{"name": "example.com/caller", "version": "1.0.0", "description": "Caller"})))
		c.Server = Path{Dir: filepath.Join(app, "server", entry)}
		options.Run = fakeRun(map[string]any{"example.com/caller": listing(mcpcontract.Tool{Name: "status", Input: json.RawMessage(`{"type":"object","additionalProperties":false}`)})})
	}
	if err := Generate(t.Context(), []Consumer{c}, options); err != nil {
		t.Fatal(err)
	}
}

// check runs holon types check on app.
func check(t *testing.T, app string) (string, error) {
	var output bytes.Buffer
	c, _ := AppConsumer("app", app)
	err := Check(t.Context(), *c, Options{Stdout: &output, Stderr: &output})
	return output.String(), err
}

// mustReject fails unless holon types check rejects app, reporting every expected diagnostic.
func mustReject(t *testing.T, app string, diagnostics ...string) {
	t.Helper()
	output, err := check(t, app)
	if err == nil || !strings.Contains(err.Error(), "does not type-check") {
		t.Fatalf("accepted wrong uses: %v\n%s", err, output)
	}
	for _, diagnostic := range diagnostics {
		if !strings.Contains(output, diagnostic) {
			t.Errorf("rejected without %q: %v\n%s", diagnostic, err, output)
		}
	}
}

// An app's events are subscribed to by name, with their arguments checked and their data typed, as a
// tool's input and output are. A union narrows on the field that tells its members apart, here in a
// list and in the shape Pydantic writes for a discriminated union whose literal has a default.
// TypeScript clients take holon-sh's own binding type: a plain fetch binds, and a binding's fields
// are still checked. An OpenAPI document's response schemas type the results of the tools om serves
// for it.
func TestGeneratedClientsTypeTheirCallers(t *testing.T) {
	t.Run("typescript", func(t *testing.T) {
		t.Parallel()
		need(t, "typescript")
		app := t.TempDir()
		put(t, app, "package.json", `{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`)
		// Unlike the runner's own flags, these check the generated declarations themselves, and
		// that a project publishing declarations can export an inferred recursive type, a resource's too.
		put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true,"declaration":true,"skipLibCheck":false,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext"},"include":["src"]}`)
		modules, _ := filepath.Abs("../../tooling/typescript/node_modules")
		if err := os.Symlink(modules, filepath.Join(app, "node_modules")); err != nil {
			t.Fatal(err)
		}
		generateClients(t, app, TargetTS, "")
		testfiles.Write(t, app, map[string]string{
			"src/events.ts": `import { apps, type EndpointBinding } from "#holon-sh";
for await (const { data } of await apps.orders.ext.events.subscribe("cells.edited", { notebook: "1" })) {
  for (const edit of data.edits) {
    if (edit.op === "cell.updated") { const code: string = edit.code; }
    else { const id: string = edit.id; }
  }
}
const binding: EndpointBinding = { endpoint: "mcp:", fetch };
`,
			"src/pets.ts": `import { apps } from "#holon-sh";
const pet = await apps.pets.tools.getPet({ id: "1" });
export const name: string = pet.name;
export const owner: string | null | undefined = pet.owner;
export const names: string[] = (await apps.pets.tools.listPets({})).map(pet => pet.name);
`,
			"src/files.ts": `import type { Inputs, Outputs, OutputTypes, Resources } from "../generated/holon-sh/index.mjs";
type Walk = Outputs["files"]["walk"];
declare const walk: Walk;
declare const stat: Outputs["files"]["stat"];
declare const listed: Outputs["files"]["list"];
declare const resource: Resources["files"]["files://root"];
declare const summary: Omit<OutputTypes["files"]["list"]["FileInfo"], "children">;
export const name: string = walk.root.children![0]!.children![0]!.name;
export const read: string = resource.children![0]!.children![0]!.name;
export const login: string = stat.file.children![0]!.owner!.login;
export const inferred = [walk.root, listed.files];
export const exported = resource;
export const indexed: NonNullable<Walk["root"]["children"]>[number]["name"] = "a";
export const named: OutputTypes["files"]["walk"]["FileInfo"] = walk.root;
export const wrapped: string = walk.wrapped!.children![0]!.name;
export const optional: string | undefined = walk.optional?.children?.[0]?.name;
export const extended: number | undefined = walk.extended!.size;
export const tree: Walk["tree"] = ["leaf", ["leaf", ["leaf"]]];
export const rows: Walk["rows"] = [[[]]];
export const index: Walk["index"] = { a: { b: {} } };
export const mutual: Walk["left"] = { right: { left: { right: {} } } };
export const pair: Walk["pair"] = ["a", ["b", ["c"]]];
export const self: string = walk.self!.self!.root.name;
export const summarized: string = summary.name;
export const input: Inputs["files"]["walk"] = { root: { name: "a", children: [{ name: "b", children: [{ name: "c" }] }] } };
export const open: Inputs["files"]["stat"] = { file: { name: "a", owner: { login: "b" } }, open: { other: 1 }, free: { other: 1 } };
`})
		if output, err := check(t, app); err != nil {
			t.Fatalf("check: %v\n%s", err, output)
		}
		generateClients(t, app, TargetTS, "server.ts")
		put(t, app, "src/prepare.ts", `import { apps, type ToolCall } from "#holon-sh";
const lookup: ToolCall = apps.orders.tools.lookup.prepare({ id: "1" });
await apps.scheduler.tools.schedule({ plan: { do: [{ lookup }, { status: apps.caller.tools.status.prepare({}) }] } });
apps.scheduler.tools.schedule.prepare({ plan: {} });
`)
		if output, err := check(t, app); err != nil {
			t.Fatalf("check: %v\n%s", err, output)
		}
		testfiles.Write(t, app, map[string]string{
			"src/events.ts": `import { apps, createApps } from "#holon-sh";
export const misnamed = apps.orders.ext.events.subscribe("cells.edit", { notebook: "1" });
export const misargued = apps.orders.ext.events.subscribe("cells.edited", { notbook: "1" });
for await (const { data } of await apps.orders.ext.events.subscribe("cells.edited", { notebook: "1" })) data.edits[0]!.code;
export const misspelled = createApps({ orders: { endpoint: "mcp:", fetsh: fetch } });
`,
			"src/prepare.ts": `import { apps } from "#holon-sh";
apps.orders.tools.lookup.prepare({ id: 1 });
apps.orders.tools.lookup.prepare({ ide: "1" });
apps.orders.tools.lokup.prepare({ id: "1" });
await apps.caller.tools.status({});
`,
			"src/pets.ts": `import { apps } from "#holon-sh";
export const name = (await apps.pets.tools.getPet({ id: "1" })).nmae;
`,
			"src/files.ts": `import type { Inputs, InputTypes, Outputs } from "../generated/holon-sh/index.mjs";
type Walk = Outputs["files"]["walk"];
declare const walk: Walk;
declare const stat: Outputs["files"]["stat"];
declare const listed: Outputs["files"]["list"];
export const nam = walk.root.children![0]!.children![0]!.nam;
export const nme = walk.self!.self!.root.children![0]!.children![0]!.nme;
export const rihgt = walk.left!.right.left!.right.left!.rihgt;
export const lgin = stat.file.children![0]!.owner!.lgin;
export const open = listed.files[0]!.children![0]!.children![0]!.name satisfies 1;
export const extra: Outputs["files"]["list"] = { files: [], other: true };
export const pair: Walk["pair"] = ["a", ["b", [1]]];
export const input: Inputs["files"]["walk"] = { root: { name: "a", children: [{ name: "b", children: [{ nma: "c" }] }] } };
export const top: Inputs["files"]["stat"] = { fil: { name: "a" } };
export const owner: InputTypes["files"]["stat"]["Owner"] = { lgn: "a" };
`})
		mustReject(t, app, `"cells.edit"`, "'notbook' does not exist", "Property 'code' does not exist", "'fetsh' does not exist",
			"src/prepare.ts(2,", "src/prepare.ts(3,", "src/prepare.ts(4,", "src/prepare.ts(5,", "Property 'nmae' does not exist",
			"Property 'nam' does not exist", "Property 'nme' does not exist", "Property 'rihgt' does not exist", "Property 'lgin' does not exist",
			"does not satisfy the expected type", "'other' does not exist", "src/files.ts(12,", "'nma' does not exist", "'fil' does not exist", "'lgn' does not exist")
	})
	t.Run("python", func(t *testing.T) {
		t.Parallel()
		app := t.TempDir()
		venv, _ := filepath.Abs("../../tooling/python/.venv")
		if os.Symlink(venv, filepath.Join(app, ".venv")) != nil || exec.CommandContext(t.Context(), pythonEnvironment(app), "-c", "import mypy").Run() != nil {
			t.Skip("mypy is not installed in tooling/python/.venv")
		}
		put(t, app, "pyproject.toml", "[project]\nname = \"caller\"\nversion = \"1\"\ndependencies = [\"holon-sh\"]\n")
		generateClients(t, app, TargetPy, "")
		testfiles.Write(t, app, map[string]string{
			"events.py": `from holon.apps import apps
async def use() -> None:
    async with apps.orders.ext.events.subscribe("cells.edited", {"notebook": "1"}) as changes:
        async for event in changes:
            for edit in event.data["edits"]:
                if edit["op"] == "cell.updated":
                    code: str = edit["code"]
                else:
                    id: str = edit["id"]
`,
			"tasks.py": `from holon.apps import apps
async def use() -> None:
    started = await apps.orders.start_task("lookup", {"timeout": 1}, id="1")
    if started.result_type == "task":
        task = await apps.orders.get_task(started.task_id, timeout=1)
        if task.status == "input_required":
            await apps.orders.update_task(task.task_id, {}, timeout=1)
        await apps.orders.cancel_task(task.task_id, timeout=1)
    elif started.result_type == "complete" and not started.is_error:
        total: float = started.structured_content["total"]
`,
			"pets.py": `from holon.apps import apps
async def use() -> None:
    name: str = (await apps.pets.tools.getPet(id="1"))["name"]
    names: list[str] = [pet["name"] for pet in await apps.pets.tools.listPets()]
`,
			"files.py": `from holon.apps import Outputs, OutputTypes, apps
async def use(walk: Outputs.files.walk, stat: Outputs.files.stat, listed: Outputs.files.list, named: OutputTypes.files.walk.FileInfo) -> None:
    name: str = walk["root"]["children"][0]["children"][0]["name"]
    login: str = stat["file"]["children"][0]["owner"]["login"]
    open_name: str = listed["files"][0]["children"][0]["children"][0]["name"]
    named_name: str = named["children"][0]["name"]
    wrapped: str = walk["wrapped"]["children"][0]["name"]
    optional = walk["optional"]
    optional_name: str = optional["children"][0]["name"] if optional else ""
    size: int = walk["extended"]["size"]
    tree: Outputs.files.walk = {"root": {"name": "a"}, "tree": ["leaf", ["leaf", ["leaf"]]], "rows": [[[]]], "index": {"a": {"b": {}}}, "left": {"right": {"left": {"right": {}}}}}
    self_name: str = walk["self"]["self"]["root"]["name"]
    await apps.files.tools.walk(root={"name": "a", "children": [{"name": "b", "children": [{"name": "c"}]}]})
    await apps.files.tools.stat(file={"name": "a", "owner": {"login": "b"}}, open={"other": 1}, free={"other": 1})
    await apps.files.tools.nest(a={"b": None})
`})
		if output, err := check(t, app); err != nil {
			t.Fatalf("check: %v\n%s", err, output)
		}
		// mypy reads the module without running it, but Python evaluates most of its types on import,
		// and a caller's annotations too unless it postpones them.
		load := exec.CommandContext(t.Context(), pythonEnvironment(app), "-c", "import holon.apps as a; a.Outputs.files.walk | None; a.OutputTypes.files.walk.Tree | None; a.OutputTypes.files.walk.Chain | None")
		load.Dir = app
		if output, err := load.CombinedOutput(); err != nil {
			t.Fatalf("generated module failed to import: %v\n%s", err, output)
		}
		generateClients(t, app, TargetPy, "server.py")
		put(t, app, "prepare.py", `from holon.apps import ToolCall, apps
async def use() -> None:
    lookup: ToolCall = apps.orders.tools.lookup.prepare(id="1")
    await apps.scheduler.tools.schedule(plan={"do": [{"lookup": lookup}, {"status": apps.caller.tools.status.prepare()}]})
    apps.scheduler.tools.schedule.prepare(plan={})
`)
		if output, err := check(t, app); err != nil {
			t.Fatalf("check: %v\n%s", err, output)
		}
		testfiles.Write(t, app, map[string]string{
			"events.py": `from holon.apps import apps
async def use() -> None:
    apps.orders.ext.events.subscribe("cells.edit", {"notebook": "1"})
    apps.orders.ext.events.subscribe("cells.edited", {"notbook": "1"})
    async with apps.orders.ext.events.subscribe("cells.edited", {"notebook": "1"}) as changes:
        async for event in changes:
            event.data["edits"][0]["code"]
`,
			"tasks.py": `from holon.apps import apps
async def use() -> None:
    await apps.orders.start_task("lookup", id=1)
    await apps.orders.get_task(1)
    await apps.orders.update_task("task")
    await apps.orders.cancel_task("task", 1)
`,
			"prepare.py": `from holon.apps import apps
async def use() -> None:
    apps.orders.tools.lookup.prepare(id=1)
    apps.orders.tools.lookup.prepare(ide="1")
    apps.orders.tools.lokup.prepare(id="1")
    await apps.caller.tools.status()
    await apps.orders.tools.lookup.prepare(id="1")
`,
			"pets.py": `from holon.apps import apps
async def use() -> None:
    (await apps.pets.tools.getPet(id="1"))["nmae"]
`,
			"files.py": `from holon.apps import Outputs, apps
async def use(walk: Outputs.files.walk, stat: Outputs.files.stat, listed: Outputs.files.list) -> None:
    walk["root"]["children"][0]["children"][0]["nam"]
    listed["files"][0]["children"][0]["children"][0]["nme"]
    walk["left"]["right"]["left"]["right"]["rihgt"]
    stat["file"]["children"][0]["owner"]["lgin"]
    await apps.files.tools.walk(root={"name": "a", "children": [{"name": "b", "children": [{"nma": "c"}]}]})
    await apps.files.tools.stat(fil={"name": "a"})
    await apps.files.tools.nest(a=1)
`})
		mustReject(t, app, `Literal['cells.edit']`, `Extra key "notbook"`, `has no key "code"`,
			`Argument "id" to "start_task"`, `Argument 1 to "get_task"`, `Missing positional argument "input_responses"`, `Too many positional arguments for "cancel_task"`,
			"prepare.py:3:", "prepare.py:4:", "prepare.py:5:", "prepare.py:6:", "prepare.py:7:", `has no key "nmae"`,
			`has no key "nam"`, `has no key "nme"`, `has no key "rihgt"`, `has no key "lgin"`, `"nma"`, `Unexpected keyword argument "fil"`, `Argument "a" to "__call__"`)
	})
	t.Run("go", func(t *testing.T) {
		t.Parallel()
		app := t.TempDir()
		put(t, app, "go.mod", "module example.com/caller\n\ngo 1.27.0\n")
		generateClients(t, app, TargetGo, "")
		if document, err := ResolveDocument(t.Context(), Source{Server: OpenAPI(filepath.Join(app, "pets.yaml"))}, Options{}); err != nil || len(document.Schema.Tools) != 2 {
			t.Fatalf("contract of an OpenAPI document = %+v, %v", document, err)
		}
		put(t, app, "holon/use_test.go", `package holon

import (
	"encoding/json"
	"testing"
)

func TestDecodesResults(t *testing.T) {
	var pets PetsListPetsOutput
	if err := json.Unmarshal([]byte(`+"`"+`[{"name": "Rex", "toy": {"name": "ball"}}]`+"`"+`), &pets); err != nil || pets[0].Name != "Rex" || *pets[0].Toy.Name != "ball" {
		t.Fatalf("pets = %+v, %v", pets, err)
	}
}

func TestDecodesEveryDepth(t *testing.T) {
	var walk FilesWalkOutput
	data := `+"`"+`{"root": {"name": "a", "children": [{"name": "b", "children": [{"name": "c", "owner": {"login": "x"}}]}]},
		"tree": ["leaf", ["leaf", ["leaf"]]], "rows": [[[]]], "index": {"a": {"b": {}}},
		"left": {"right": {"left": {"right": {}}}}, "wrapped": {"name": "d"}}`+"`"+`
	if err := json.Unmarshal([]byte(data), &walk); err != nil {
		t.Fatal(err)
	}
	if file := (*(*walk.Root.Children)[0].Children)[0]; file.Name != "c" || file.Owner.Login != "x" {
		t.Fatalf("file = %+v", file)
	}
	if walk.Left.Right.Left.Right.Left != nil || len((*walk.Rows)[0]) != 1 || (*walk.Index)["a"]["b"] == nil || walk.Wrapped.Name != "d" {
		t.Fatalf("decoded %+v", walk)
	}
	var listed FilesListOutput
	if err := json.Unmarshal([]byte(`+"`"+`{"files": [{"name": "a", "children": [{"name": "b"}]}]}`+"`"+`), &listed); err != nil {
		t.Fatal(err)
	}
	if name := (*listed.Files[0].Children)[0].Name; name != "b" {
		t.Fatalf("name = %q", name)
	}
	// Unions decode as raw JSON, as they do when not recursive, and so does their exported name.
	var tree FilesOutputTree
	if err := json.Unmarshal(walk.Tree, &tree); err != nil || string(tree) != `+"`"+`["leaf", ["leaf", ["leaf"]]]`+"`"+` {
		t.Fatalf("tree = %s, %v", tree, err)
	}
	var named FilesOutputFileInfo = *walk.Root
	var input FilesWalkInput
	var inputRoot *FilesInputFileInfo = input.Root
	var self *FilesWalkOutput = walk.Self
	// Go types are nominal, so these compile only if walk and stat share their types.
	_, _, _ = FilesStatOutput{File: &named}, FilesStatInput{File: inputRoot}, self
}
`)
		// holon types check leaves Go to the compiler. Only clients.go needs the SDK. Go has no
		// dynamic member access, so reading Name at depth also proves a misspelling would not compile.
		compile := exec.CommandContext(t.Context(), "go", "test", "holon/types.go", "holon/use_test.go")
		compile.Dir = app
		if output, err := compile.CombinedOutput(); err != nil {
			t.Fatalf("generated types do not compile and decode: %v\n%s", err, output)
		}
	})
}
