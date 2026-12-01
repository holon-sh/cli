package typegen

import (
	"bytes"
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

// An OpenAPI document's response schemas type the results of the tools om serves for it.
func TestOpenAPIResponsesTypeResults(t *testing.T) {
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
