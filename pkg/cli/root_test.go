package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/typegen"
)

// run returns stdout on success or the expected error's text on failure.
func run(t *testing.T, wantErr string, args ...string) string {
	t.Helper()
	var output bytes.Buffer
	command := NewCommand("test", func(context.Context, string) (string, error) { return "signed-in", nil })
	command.SetArgs(args)
	command.SetIn(strings.NewReader(""))
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	err := command.Execute()
	if wantErr != "" {
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("%v = %v, want %q", args, err, wantErr)
		}
		return err.Error()
	}
	if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	return output.String()
}

func writeCLIFile(t *testing.T, root, name, content string) {
	t.Helper()
	testfiles.Write(t, root, map[string]string{name: content})
}

func TestProjectRunsForEachApp(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	writeCLIFile(t, root, "holon.yaml", `apps:
  - {name: view, path: view}
  - {name: orders, path: orders}
  - {name: site, path: site}
`)
	view := filepath.Join(root, "view")
	writeCLIFile(t, view, "package.json", `{"dependencies":{"holon-sh":"^0.0.1"}}`)
	writeCLIFile(t, view, "node_modules/holon-sh/package.json", `{"name":"holon-sh"}`)
	requires := `"orders":{"name":"example.com/orders","version":"1.0.0"},"search":{"name":"example.com/search","version":"1.0.0"}`
	writeCLIFile(t, view, "server.json", `{"name":"example.com/view","version":"1.0.0","description":"View","_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{`+requires+`}}}}}`)
	writeCLIFile(t, root, "orders/server.py", pythonServer)
	writeCLIFile(t, root, "orders/server.json", `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`)
	writeCLIFile(t, root, "site/index.html", "<p>no runtime and no MCP server</p>")

	// check reaches the app's clients, not the project root, which declares no runtime of its own. It only
	// reads, so it runs while holon dev holds the clients' lock.
	release, err := typegen.AcquireLocks([]typegen.Consumer{{Dir: view}})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	run(t, filepath.Join(view, "generated/holon-sh")+" has no generated clients; run holon types generate", "types", "check")
	run(t, "-s names one app's dependencies; pass that app's DIR", "types", "generate", "-s", "x")
}

func TestUsageErrors(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	run(t, "is not a directory", "check", "missing-dir")
	run(t, "takes one SERVER and nothing else", "types", "generate", "--contract", "a", "-s", "b")
	run(t, "--output writes a --contract document", "types", "generate", "-o", "contract.json")
	writeCLIFile(t, root, "package.json", `{"dependencies":{"holon-sh":"^0.0.1"}}`)
	run(t, "holon-sh is not installed", "check")
	writeCLIFile(t, root, "node_modules/holon-sh/package.json", `{"name":"holon-sh"}`)
	writeCLIFile(t, root, "server.json", `{"name":"example.com/checkout","version":"1.0.0","description":"Checkout"`+requiresOrders)
	run(t, "example.com/orders@1.0.0", "types", "generate")
}

// requiresOrders ends a server.json that requires an orders server from an unreachable registry.
const requiresOrders = `,"_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"orders":{"name":"example.com/orders","version":"1.0.0","registry":"https://127.0.0.1:1"}}}}}}`

const pythonServer = "from mcp.server import MCPServer\nserver = MCPServer('provider')\n@server.tool()\ndef read(id: str) -> str:\n    return id\n"

func TestInitRefusals(t *testing.T) {
	for _, test := range []struct {
		args []string
		err  string
	}{
		{[]string{"orders"}, "--lang is required"},
		{[]string{"orders", "--lang", "rb"}, "use go, py or ts"},
		{[]string{"_", "--lang", "py"}, "cannot name an app"},
		{[]string{"orders", "--lang", "py", "--name", "Order Desk"}, "is not an MCP server name"},
		{[]string{"orders", "--lang", "py", "--name", "io.github.acme/" + strings.Repeat("a", 200)}, "is not an MCP server name"},
	} {
		t.Run(strings.Join(test.args, " "), func(t *testing.T) {
			t.Chdir(t.TempDir())
			run(t, test.err, append([]string{"init"}, test.args...)...)
			if files, err := os.ReadDir("."); err != nil || len(files) != 0 {
				t.Fatalf("init wrote files: %v, %v", files, err)
			}
		})
	}
}

func TestOnlyCheckReadsTheOwnServersTools(t *testing.T) {
	dir := t.TempDir()
	writeCLIFile(t, dir, "holon.yaml", "apps:\n  - {name: orders, path: orders}\n")
	writeCLIFile(t, dir, "orders/server.json", `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`)
	writeCLIFile(t, dir, "orders/server.py", pythonServer)
	const finding = "orders: read: "
	if output := run(t, "", "types", "check", dir); strings.Contains(output, finding) {
		t.Errorf("types check printed %q", output)
	}
	if output := run(t, "", "check", dir); !strings.Contains(output, finding) {
		t.Errorf("check printed %q, want findings in read", output)
	}
}

func TestContractOfAPathSource(t *testing.T) {
	dir := t.TempDir()
	writeCLIFile(t, dir, "server.json", `{"name":"example.com/provider","version":"1.0.0","description":"Provider"}`)
	writeCLIFile(t, dir, "server.py", pythonServer)
	output := run(t, "", "types", "generate", "--contract", filepath.Join(dir, "server.py"))
	var metadata typegen.Metadata
	if err := json.Unmarshal([]byte(output), &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.Identity.Name != "example.com/provider" || metadata.Schema == nil || len(metadata.Schema.Tools) != 1 || metadata.Schema.Tools[0].Name != "read" {
		t.Fatalf("provider contract = %s", output)
	}
	// -o commits the same document beside server.json, where it is checked against the server.
	committed := filepath.Join(dir, typegen.ContractFile)
	if printed := run(t, "", "types", "generate", "--contract", dir, "-o", committed); printed != "" {
		t.Fatalf("-o also printed %s", printed)
	}
	if data, err := os.ReadFile(committed); err != nil || string(data) != output {
		t.Fatalf("committed contract = %s, %v", data, err)
	}
}
