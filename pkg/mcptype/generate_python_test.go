package mcptype

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/mcpcontract"
)

// orderContract has a tool, a tool named like a Promise method, a resource and an event.
const orderContract = `{"tools": [
        {"name": "get_order", "inputSchema": {"type": "object", "additionalProperties": false,
            "properties": {"orderId": {"type": "string"}, "count": {"type": "integer"}}, "required": ["orderId"]},
         "outputSchema": {"type": "object", "properties": {"total": {"type": "number"}}, "required": ["total"]}},
        {"name": "then", "inputSchema": {"type": "object", "additionalProperties": false}}
    ], "resources": [{"uri": "orders://summary", "outputSchema": {"type": "object", "properties": {"total": {"type": "number"}}, "required": ["total"]}}],
    "events": [{"name": "order.shipped", "inputSchema": {"type": "object", "additionalProperties": false, "properties": {"orderId": {"type": "string"}}},
        "payloadSchema": {"type": "object", "properties": {"orderId": {"type": "string"}, "carrier": {"type": "string"}}, "required": ["orderId"]}}]}`

// pythonRuntime stands in for holon.client: like the runtime, it names each tool's method after the
// tool. Its methods return the tool's name.
const pythonRuntime = `from __future__ import annotations
from types import SimpleNamespace
from typing import Any, Generic, TypeVar
T = TypeVar("T")
class Binding: ...
class CallOptions: ...
class ToolCall: ...
class CompleteResult(Generic[T]): ...
class CreateTaskResult: ...
class DetailedTask: ...
class ToolResult(Generic[T]): ...
def _method(tool: str) -> Any:
    async def call() -> str:
        return tool
    return call
class _App:
    def __init__(self, contract: dict[str, Any]) -> None:
        self.tools = SimpleNamespace(**{tool["name"]: _method(tool["name"]) for tool in contract["tools"]})
class Apps:
    def __init__(self, identity: object, contracts: dict[str, Any], bindings: Any = None, *, own: str | None = None) -> None:
        self.identity, self.own = identity, own
        self._apps = {name: _App(contract) for name, contract in contracts.items() if bindings is None or name in bindings}
    def __getitem__(self, name: str) -> _App:
        return self._apps[name]
`

// A tool that is not named as an identifier has a method that is typed like any other and calls it,
// in a module that passes mypy and hands the runtime its identity and own app.
func TestPythonMethodsCallToolsNamedOtherwise(t *testing.T) {
	if plain, err := generate(t, `{"target": "python", "identity": {"name": "a", "version": "1"}, "app": "a"}`); err != nil || plain[PythonOwnTypes] != nil {
		t.Fatalf("a client without an own app: %v, with %s", err, plain[PythonOwnTypes])
	}
	python := "python3"
	if environment := os.Getenv("VIRTUAL_ENV"); environment != "" {
		python = filepath.Join(environment, "bin", "python")
	}
	if exec.CommandContext(t.Context(), python, "-c", "import mypy").Run() != nil {
		t.Skip("mypy is not installed")
	}
	identity := mcpcontract.Identity{Name: "a'b\"\\\n\r\t\x00\x1f\x7fé😀 ", Version: "1"}
	files, err := generate(t, `{"target": "python", "identity": {"name": "a'b\"\\\n\r\t\u0000\u001f\u007fé😀 ", "version": "1"}, "app": "checkout", "requires": {"orders": {"name": "orders", "version": "1.0.0"}},
		"own": "daily-digest", "own_tools": {"tools": [{"name": "status", "inputSchema": {"type": "object"}}]},
		"contracts": {"orders": `+orderContract+`, "with-hyphen": `+orderContract+`, "empty": {"tools": []}, "schemas": `+kitchenSink+`}}`)
	if err != nil {
		t.Fatal(err)
	}
	files = map[string][]byte{"holon/apps/__init__.py": files["__init__.py"], "holon/apps/_own.py": files[PythonOwnTypes], "holon/client.py": []byte(pythonRuntime), "holon/ext/files.py": []byte("class File: ...\n"), "mcp/types.py": []byte("class InputResponses: ...\n"), "holon/ext/events.py": []byte("from typing import Generic, TypeVar\nD = TypeVar(\"D\")\nclass Subscription(Generic[D]): ...\n")}
	files["typed.py"] = []byte(`from holon.apps import Inputs, Outputs, apps
async def use(request: Inputs.schemas.runtime_run) -> Outputs.schemas.runtime_run:
    await apps.schemas.tools.runtime_run(code=1)
    return await apps.schemas.tools.runtime_run(**request)
`)
	root := t.TempDir()
	testfiles.Write(t, root, files)
	run := func(args ...string) string {
		command := exec.CommandContext(t.Context(), python, args...)
		command.Dir = root
		output, _ := command.CombinedOutput()
		return string(output)
	}
	output := run("-m", "mypy", "--strict", "typed.py")
	if !strings.Contains(output, `typed.py:3: error: Argument "code" to "__call__"`) || !strings.Contains(output, "Found 1 error") {
		t.Errorf("mypy reported something other than the wrong argument:\n%s", output)
	}
	// A client created without a binding that has renamed methods is left alone.
	output = run("-c", `import asyncio, json; from holon.apps import apps, create_apps; create_apps({"orders": {}}); print(json.dumps({"identity": apps.identity, "own": apps.own, "called": asyncio.run(apps["schemas"].tools.runtime_run())}))`)
	var got struct {
		Identity    mcpcontract.Identity
		Own, Called string
	}
	if err := json.Unmarshal([]byte(output), &got); err != nil || got.Identity != identity || got.Own != "daily-digest" || got.Called != "runtime.run" {
		t.Fatalf("runtime received %s, %v; want identity %+v, own app daily-digest and a call of runtime.run", output, err, identity)
	}
}
