package typegen

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// check runs holon types check on app.
func check(t *testing.T, app string) (string, error) {
	var output bytes.Buffer
	c, _ := AppConsumer("app", app)
	err := Check(t.Context(), *c, Options{Stdout: &output, Stderr: &output})
	return output.String(), err
}

func mustReject(t *testing.T, app, diagnostic string) {
	t.Helper()
	output, err := check(t, app)
	if err == nil || !strings.Contains(err.Error(), "does not type-check") {
		t.Fatalf("accepted wrong uses: %v\n%s", err, output)
	}
	if !strings.Contains(output, diagnostic) {
		t.Errorf("rejected without %q: %v\n%s", diagnostic, err, output)
	}
}

// typeScriptApp checks generated clients against the installed SDK and compiler.
func typeScriptApp(t *testing.T) string {
	t.Helper()
	needNode(t)
	app := t.TempDir()
	put(t, app, "package.json", `{"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`)
	put(t, app, "tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":false,"allowJs":true,"target":"ES2023","module":"NodeNext","moduleResolution":"NodeNext","allowImportingTsExtensions":true}}`)
	modules, err := filepath.Abs("../../tooling/typescript/node_modules")
	if err == nil {
		err = os.Symlink(modules, filepath.Join(app, "node_modules"))
	}
	if err != nil {
		t.Fatal(err)
	}
	return app
}

// pythonApp checks generated clients against the installed SDK and mypy.
func pythonApp(t *testing.T) string {
	t.Helper()
	app := t.TempDir()
	venv, err := filepath.Abs("../../tooling/python/.venv")
	if err == nil {
		err = os.Symlink(venv, filepath.Join(app, ".venv"))
	}
	if err != nil || exec.CommandContext(t.Context(), pythonEnvironment(app), "-c", "import mypy").Run() != nil {
		t.Skip("mypy is not installed in tooling/python/.venv")
	}
	put(t, app, "pyproject.toml", "[project]\nname = \"caller\"\nversion = \"1\"\ndependencies = [\"holon-sh\"]\n")
	return app
}

// An OpenAPI document's response schemas type the results of the tools om serves for it.
func TestOpenAPIResponsesTypeResults(t *testing.T) {
	const pets = `openapi: 3.1.1
info: {title: Pets, version: '1'}
servers: [{url: 'https://pets.example.test'}]
paths:
  /pets/{id}:
    get:
      operationId: getPet
      parameters: [{name: id, in: path, required: true, schema: {type: string}}]
      responses:
        '200': {description: ok, content: {application/json: {schema: {$ref: '#/components/schemas/Pet'}}}}
components:
  schemas:
    Pet: {type: object, required: [name], properties: {name: {type: string}}}
`
	generate := func(t *testing.T, app, target string) {
		t.Helper()
		put(t, app, "pets.yaml", pets)
		source, err := ParseSource("pets=" + filepath.Join(app, "pets.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if err := Generate(t.Context(), []Consumer{{Name: "caller", Dir: app, Targets: []string{target}, Sources: []Source{source}}}, Options{}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("typescript", func(t *testing.T) {
		t.Parallel()
		app := typeScriptApp(t)
		generate(t, app, TargetTS)
		put(t, app, "src/index.ts", `import { apps } from "#holon-sh";
const pet = await apps.pets.tools.getPet({ id: "1" });
export const name: string = pet.name;
`)
		if output, err := check(t, app); err != nil {
			t.Fatalf("check: %v\n%s", err, output)
		}
		put(t, app, "src/index.ts", `import { apps } from "#holon-sh";
export const name = (await apps.pets.tools.getPet({ id: "1" })).nmae;
`)
		mustReject(t, app, "Property 'nmae' does not exist")
	})
	t.Run("python", func(t *testing.T) {
		t.Parallel()
		app := pythonApp(t)
		generate(t, app, TargetPy)
		put(t, app, "main.py", `from holon.apps import apps
async def use() -> None:
    name: str = (await apps.pets.tools.getPet(id="1"))["name"]
`)
		if output, err := check(t, app); err != nil {
			t.Fatalf("check: %v\n%s", err, output)
		}
		put(t, app, "main.py", `from holon.apps import apps
async def use() -> None:
    (await apps.pets.tools.getPet(id="1"))["nmae"]
`)
		mustReject(t, app, `has no key "nmae"`)
	})
}
