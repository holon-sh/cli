package installation

import (
	"strings"
	"testing"
	"time"
)

// An application written as functions is not read on this machine by holon dev, so what dev sends it must still let
// it start: generated clients that offer defineApp, and no signatures, which the application then reads itself.
func TestDevSendsAFunctionsAppClientsItCanStartWith(t *testing.T) {
	files := map[string]string{
		manifestFileName: alphaManifest + "- name: orders\n  path: ./orders\n",
		"orders/server.ts": `import { defineApp } from "#holon-sh";
/** Greet someone by name. */
function greet({ name }: { name: string }): { result: string } { return { result: name }; }
export default defineApp({ name: "com.example/orders", version: "0.1.0", description: "The orders app" }, { greet });
`,
		// The fixture's control plane names the running application's contract after this file.
		"orders/tools.py":      "first",
		"orders/tsconfig.json": "{}",
		"orders/package.json":  `{"private":true,"type":"module","dependencies":{"holon-sh":"0.0.1","typescript":"^7.1.2"}}`,
		"orders/.gitignore":    "node_modules/\ndist/\ngenerated/\n",
	}
	withReload(t, true, []map[string]string{files}, func(t *testing.T, f *reloadFixture) {
		// The clients follow the application's first start, with the next thing dev sends.
		f.harness.files.save(t, f.root, map[string]string{"orders/server.ts": strings.ReplaceAll(files["orders/server.ts"], "{ name: string }", "{ name: string; loud?: boolean }")})
		var index, functions string
		for deadline := time.Now().Add(20 * time.Second); index == "" && time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			for _, reload := range f.reloadRequests() {
				if reload.App != "orders" {
					continue
				}
				sent := overlayEntries(t, reload.body)
				if text, ok := sent["generated/holon-sh/index.mjs"]; ok {
					index, functions = string(text), string(sent["generated/holon-sh/functions.mjs"])
				}
			}
		}
		if !strings.Contains(index, `export { defineApp, addFunctions } from "./functions.mjs";`) {
			t.Errorf("the clients sent do not offer defineApp:\n%s", index)
		}
		if !strings.Contains(functions, "current(import.meta.url, null)") {
			t.Errorf("the clients sent do not leave the application to read its own functions:\n%s", functions)
		}
	})
}
