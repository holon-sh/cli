package typegen

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/mcpregistry"
)

func TestResolveDocumentFindsServerSources(t *testing.T) {
	need(t, "python")
	root := t.TempDir()
	writeProvider(t, filepath.Join(root, "nested"), "orders", pythonProvider)
	must(t, os.Mkdir(filepath.Join(root, "nested/src"), 0o755))
	must(t, os.Rename(filepath.Join(root, "nested/server.py"), filepath.Join(root, "nested/src/server.py")))
	writeProvider(t, filepath.Join(root, "both"), "both", pythonProvider)
	put(t, root, "both/server.ts", "export default {};\n")
	put(t, root, "none/package.json", "{}")
	put(t, root, "nested/src/main.py", pythonProvider)
	for _, path := range []string{"nested/src/server.py", "both", "none", "nested/src/main.py", "missing"} {
		document, err := ResolveDocument(t.Context(), Source{Server: Path{Dir: filepath.Join(root, path)}}, Options{})
		if path != "nested/src/server.py" {
			if err == nil {
				t.Errorf("%s: resolved a path without exactly one server entry", path)
			}
			continue
		}
		if err != nil || document.Schema == nil || len(document.Schema.Tools) != 1 || document.Schema.Tools[0].Name != "read" {
			t.Errorf("%s: contract = %+v, %v", path, document, err)
		}
	}
}

func TestDeclaredTargetsFollowSDKDependencies(t *testing.T) {
	for _, test := range []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"unrelated frontend", map[string]string{"package.json": `{"devDependencies":{"vite":"*"}}`, "server.py": ""}, nil},
		{"python with frontend", map[string]string{"package.json": `{}`, "pyproject.toml": `[project]
dependencies = ["holon-sh @ https://example.com/sdk.tar.gz"]`}, []string{TargetPy}},
		{"all", map[string]string{"package.json": `{"devDependencies":{"holon-sh":"*","holon-ui":"*"}}`, "requirements.txt": "holon-sh==1.0.0"}, []string{TargetTS, TargetUI, TargetPy}},
		{"go", map[string]string{"go.mod": "module app\nrequire (\n github.com/holon-sh/sdk-go v0.0.1\n)\n"}, []string{TargetGo}},
		{"poetry dev", map[string]string{"pyproject.toml": "[tool.poetry.dev-dependencies]\nholon_sh = \"*\"\n"}, []string{TargetPy}},
		{"pdm dev", map[string]string{"pyproject.toml": "[tool.pdm.dev-dependencies]\nlint = [\"holon-sh\"]\n"}, []string{TargetPy}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			testfiles.Write(t, dir, test.files)
			got, err := DeclaredTargets(dir)
			if !slices.Equal(got, test.want) || err != nil {
				t.Fatalf("targets = %v, %v; want %v", got, err, test.want)
			}
		})
	}
	dir := t.TempDir()
	put(t, dir, "pyproject.toml", "[project\n")
	if _, err := DeclaredTargets(dir); err == nil {
		t.Fatalf("malformed pyproject.toml: %v, want its parse error", err)
	}
}

// Install maps a project's clients in package.json as a package manager edits it: one member added,
// in the file's layout, and a mapping the project already has kept.
func TestAddImportKeepsPackageJSONAsWritten(t *testing.T) {
	const entry = `"#holon-sh": "./generated/holon-sh/index.mjs"`
	for _, c := range []struct{ in, out string }{
		{"{\n  \"name\": \"a\",\n  \"files\": [\"dist\"]\n}\n", "{\n  \"name\": \"a\",\n  \"files\": [\"dist\"],\n  \"imports\": {\n    " + entry + "\n  }\n}\n"},
		{"{\r\n\t\"imports\": {\r\n\t\t\"#lib\": \"./lib.js\"\r\n\t}\r\n}", "{\r\n\t\"imports\": {\r\n\t\t\"#lib\": \"./lib.js\",\r\n\t\t" + entry + "\r\n\t}\r\n}"},
		{`{"imports":{"#holon-sh":{"browser":"./x.mjs"}}}`, ""},
	} {
		out, err := AddPackageMember([]byte(c.in), "imports", "#holon-sh", "./generated/holon-sh/index.mjs")
		if err != nil || string(out) != c.out {
			t.Errorf("AddPackageMember(%q) = %q, %v; want %q", c.in, out, err, c.out)
		}
	}
}

func TestParseSource(t *testing.T) {
	cwd, _ := os.Getwd()
	for _, test := range []struct {
		arg  string
		want Source
	}{
		{arg: "orders=../orders/server.py", want: Source{Alias: "orders", Server: Path{Dir: filepath.Join(cwd, "../orders/server.py")}}},
		{arg: "https://registry.modelcontextprotocol.io/v0.1/servers/io.github.upstash%2Fcontext7/versions/4.4.4", want: Source{Server: Registry{Name: "io.github.upstash/context7", Version: "4.4.4", Registry: "https://registry.modelcontextprotocol.io"}}},
		{arg: "docs=https://registry.example/v0/servers/example.com%2Fdocs/versions/1.0.0", want: Source{Alias: "docs", Server: Registry{Name: "example.com/docs", Version: "1.0.0", Registry: "https://registry.example"}}},
		{arg: "https://huggingface.co/mcp", want: Source{Server: Endpoint("https://huggingface.co/mcp")}},
		{arg: "pets=./pets.yml", want: Source{Alias: "pets", Server: OpenAPI(filepath.Join(cwd, "pets.yml"))}},
		{arg: "https://api.example.test/openapi.json", want: Source{Server: Endpoint("https://api.example.test/openapi.json")}},
	} {
		got, err := ParseSource(test.arg)
		if err != nil || !reflect.DeepEqual(got, test.want) {
			t.Errorf("ParseSource(%q) = %+v, %v; want %+v", test.arg, got, err, test.want)
		}
	}
	for _, arg := range []string{"orders=", "https://registry.example/v0/servers/example.com%2Forders/versions/latest", "https://user:secret@x.example/mcp"} {
		if _, err := ParseSource(arg); err == nil {
			t.Errorf("ParseSource(%q) accepted an invalid source", arg)
		}
	}
}

func TestRequiredSources(t *testing.T) {
	const descriptor = `{"name":"example.com/checkout","version":"1.0.0","description":"Checkout"`
	const metadata = `,"_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":`
	for _, test := range []struct {
		name, data string
		want       map[string]Source
	}{
		{
			"registry references and urls",
			descriptor + metadata + `{"requires":{"orders":{"name":"example.com/orders","version":"1.0.0"},"docs":{"name":"example.com/documentation","version":"4.4.4","registry":"https://registry.example"},"chat":{"url":"https://mcp.example/mcp"}}}}}}`,
			map[string]Source{
				"chat":   {Alias: "chat", Server: Endpoint("https://mcp.example/mcp")},
				"docs":   {Alias: "docs", Server: Registry{Name: "example.com/documentation", Version: "4.4.4", Registry: "https://registry.example"}},
				"orders": {Alias: "orders", Server: Registry{Name: "example.com/orders", Version: "1.0.0"}},
			},
		},
		{"invalid descriptor", `{"name":"checkout","version":"1.0.0","description":"Checkout"}`, nil},
		{"invalid alias", descriptor + metadata + `{"requires":{"Orders":{"name":"example.com/orders","version":"1.0.0"}}}}}}`, nil},
		{"unknown requires member", descriptor + metadata + `{"requires":{"docs":{"url":"https://mcp.example/mcp","header":[]}}}}}}`, nil},
		{"a url with a version", descriptor + metadata + `{"requires":{"docs":{"url":"https://mcp.example/mcp","version":"1.0.0"}}}}}}`, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			put(t, root, "server.json", test.data)
			requires, err := Requires(root)
			if test.want == nil {
				if err == nil {
					t.Fatalf("Requires accepted %s", test.data)
				}
				return
			}
			got := map[string]Source{}
			for alias, requirement := range requires {
				got[alias], err = RequiredSource(alias, requirement, Path{})
				must(t, err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("required sources = %#v, %v; want %#v", got, err, test.want)
			}
		})
	}
	if _, err := RequiredSource("docs", mcpregistry.Requirement{}, Path{}); err == nil {
		t.Fatal("RequiredSource accepted a requirement with no server")
	}
}

func TestAppConsumerFindsTheOwnServer(t *testing.T) {
	const node = `import { McpServer } from "@modelcontextprotocol/server";`
	for _, test := range []struct {
		name  string
		files map[string]string
		want  string
		fails bool
	}{
		{"a web server beside an MCP server and a page", map[string]string{"server.js": "export default {};", "src/page.ts": node, "server/server.ts": node}, "server", false},
		{"a compiled binary named server", map[string]string{"server": ""}, "", false},
		{"two servers", map[string]string{"server.py": pythonProvider, "server/server.py": pythonProvider}, "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			testfiles.Write(t, dir, test.files)
			c, err := AppConsumer("app", dir)
			if (err != nil) != test.fails {
				t.Fatalf("AppConsumer error = %v, want failure %t", err, test.fails)
			}
			var got string
			if c != nil {
				got, _ = filepath.Rel(dir, c.Server.Dir)
			}
			if got != test.want {
				t.Fatalf("own server = %q, want %q", got, test.want)
			}
		})
	}
}

func TestGenerateInstallsADeclaredRuntime(t *testing.T) {
	t.Setenv("VIRTUAL_ENV", "")
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	stand := func(dir, first, last string) {
		steps, err := projectRecipe(dir)
		must(t, err)
		for i, command := range steps.Install {
			script := "#!/bin/sh\n"
			if i == 0 {
				script += first + "\n"
			}
			if i == len(steps.Install)-1 {
				script += last + "\n"
			}
			put(t, bin, command[0], script)
			must(t, os.Chmod(filepath.Join(bin, command[0]), 0o755))
		}
	}
	c, extract := checkoutConsumer(t, TargetTS)
	python, page, elsewhere := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{python, page, elsewhere} {
		put(t, dir, "pyproject.toml", "[project]\nname = \"app\"\nversion = \"1\"\nrequires-python = \">=3.12\"\ndependencies = [\"holon-sh\"]\n")
		put(t, dir, "uv.lock", "version = 1\nrequires-python = \">=3.12\"\n")
	}
	put(t, page, "package.json", `{"packageManager":"pnpm@11.25.0","dependencies":{"holon-ui":"^0.0.1"}}`)
	put(t, page, ".venv/.gitignore", "*")
	must(t, os.MkdirAll(filepath.Join(page, ".venv", "bin"), 0o755))
	must(t, os.Symlink("/usr/bin/env", filepath.Join(page, ".venv", "bin", "python")))
	for _, test := range []struct {
		installed string
		consumer  Consumer
	}{
		{"node_modules/holon-sh/package.json", c},
		{".venv/bin/python", Consumer{Name: "app", Dir: python, Targets: []string{TargetPy}}},
		{"node_modules/holon-ui/package.json", Consumer{Name: "page", Dir: page, Targets: []string{TargetUI}}},
	} {
		stand(test.consumer.Dir, "mkdir -p "+filepath.Dir(test.installed), "touch "+test.installed)
		var output bytes.Buffer
		if err := Generate(t.Context(), []Consumer{test.consumer}, Options{Stdout: &output, Stderr: &output, Run: extract}); err != nil || !clientutil.IsFile(filepath.Join(test.consumer.Dir, test.installed)) {
			t.Fatalf("%s: generate: %v\n%s", test.installed, err, &output)
		}
		stand(test.consumer.Dir, "exit 17", "exit 17")
		if err := Generate(t.Context(), []Consumer{test.consumer}, Options{Run: extract}); err != nil {
			t.Fatalf("%s: installed runtime was reinstalled: %v", test.installed, err)
		}
	}
	stand(elsewhere, "", "")
	if err := Generate(t.Context(), []Consumer{{Name: "app", Dir: elsewhere, Targets: []string{TargetPy}}}, Options{Run: extract}); err != nil {
		t.Fatalf("an environment kept outside the project: %v", err)
	}
}
