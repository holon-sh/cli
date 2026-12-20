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

// run returns stdout on success or the error's text on an expected failure.
func run(t *testing.T, wantErr bool, args ...string) string {
	t.Helper()
	var output bytes.Buffer
	command := NewCommand("test", func(context.Context, string) (string, error) { return "signed-in", nil })
	command.SetArgs(args)
	command.SetIn(strings.NewReader(""))
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	err := command.Execute()
	if (err != nil) != wantErr {
		t.Fatalf("%v = %v, want error=%t", args, err, wantErr)
	}
	if err != nil {
		return err.Error()
	}
	return output.String()
}

func TestProjectRunsForEachApp(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":        "apps:\n- {name: view, path: view}\n- {name: orders, path: orders}\n- {name: site, path: site}\n",
		"view/package.json": `{"dependencies":{"holon-sh":"^0.0.1"}}`, "view/node_modules/holon-sh/package.json": `{"name":"holon-sh"}`,
		"view/server.json": `{"name":"example.com/view","version":"1.0.0","description":"View"` + requiresOrders,
		"orders/server.py": pythonServer, "orders/server.json": ordersDescriptor,
		"site/index.html": "<p>no runtime and no MCP server</p>",
	})
	view := filepath.Join(root, "view")

	// check reaches the app's clients, not the project root, which declares no runtime of its own. It only
	// reads, so it runs while holon dev holds the clients' lock.
	release, err := typegen.AcquireLocks([]typegen.Consumer{{Dir: view}})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := run(t, true, "types", "check"); !strings.Contains(err, filepath.Join(view, "generated/holon-sh")) {
		t.Fatalf("types check = %q, want error naming %s", err, filepath.Join(view, "generated/holon-sh"))
	}
	run(t, true, "types", "generate", "-s", "x")
}

func TestUsageErrors(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	run(t, true, "check", "missing-dir")
	run(t, true, "types", "generate", "--contract", "a", "-s", "b")
	run(t, true, "types", "generate", "-o", "contract.json")
	testfiles.Write(t, root, map[string]string{"package.json": `{"dependencies":{"holon-sh":"^0.0.1"}}`})
	run(t, true, "check")
	testfiles.Write(t, root, map[string]string{
		"node_modules/holon-sh/package.json": `{"name":"holon-sh"}`,
		"server.json":                        `{"name":"example.com/checkout","version":"1.0.0","description":"Checkout"` + requiresOrders,
	})
	if err := run(t, true, "types", "generate"); !strings.Contains(err, "127.0.0.1:1") {
		t.Fatalf("types generate = %q, want registry fetch error", err)
	}
}

// requiresOrders ends a server.json that requires an orders server from an unreachable registry.
const requiresOrders = `,"_meta":{"io.modelcontextprotocol.registry/publisher-provided":{"sh.holon":{"requires":{"orders":{"name":"example.com/orders","version":"1.0.0","registry":"https://127.0.0.1:1"}}}}}}`

const ordersDescriptor = `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`

const pythonServer = "from mcp.server import MCPServer\nserver = MCPServer('provider')\n@server.tool()\ndef read(id: str) -> str:\n    return id\n"

func TestInitRefusals(t *testing.T) {
	for _, args := range [][]string{
		{"orders"},
		{"orders", "--lang", "rb"},
		{"_", "--lang", "py"},
		{"orders", "--lang", "py", "--name", "Order Desk"},
		{"orders", "--lang", "py", "--name", "io.github.acme/" + strings.Repeat("a", 200)},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Chdir(t.TempDir())
			run(t, true, append([]string{"init"}, args...)...)
			if files, err := os.ReadDir("."); err != nil || len(files) != 0 {
				t.Fatalf("init wrote files: %v, %v", files, err)
			}
		})
	}
}

func TestOnlyCheckReadsTheOwnServersTools(t *testing.T) {
	dir := t.TempDir()
	testfiles.Write(t, dir, map[string]string{"holon.yaml": "apps:\n- {name: orders, path: orders}\n", "orders/server.json": ordersDescriptor, "orders/server.py": pythonServer})
	const finding = "orders: read: "
	if output := run(t, false, "types", "check", dir); strings.Contains(output, finding) {
		t.Errorf("types check printed %q", output)
	}
	if output := run(t, false, "check", dir); !strings.Contains(output, finding) {
		t.Errorf("check printed %q, want findings in read", output)
	}
}

func TestContractOfAPathSource(t *testing.T) {
	dir := t.TempDir()
	testfiles.Write(t, dir, map[string]string{"server.json": ordersDescriptor, "server.py": pythonServer})
	output := run(t, false, "types", "generate", "--contract", filepath.Join(dir, "server.py"))
	var metadata typegen.Metadata
	if err := json.Unmarshal([]byte(output), &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.Identity.Name != "example.com/orders" || metadata.Schema == nil || len(metadata.Schema.Tools) != 1 || metadata.Schema.Tools[0].Name != "read" {
		t.Fatalf("provider contract = %s", output)
	}
	// -o commits the same document beside server.json, where it is checked against the server.
	committed := filepath.Join(dir, typegen.ContractFile)
	if printed := run(t, false, "types", "generate", "--contract", dir, "-o", committed); printed != "" {
		t.Fatalf("-o also printed %s", printed)
	}
	if data, err := os.ReadFile(committed); err != nil || string(data) != output {
		t.Fatalf("committed contract = %s, %v", data, err)
	}
}
