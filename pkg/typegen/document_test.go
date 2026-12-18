package typegen

import (
	"strings"
	"testing"
)

func TestParseDocument(t *testing.T) {
	const object, pinned = `{"type":"object"}`, `"identity":{"name":"a","version":"1"}`
	schema := func(lists string) string { return `{` + pinned + `,"schema":{` + lists + `}}` }
	requires := func(alias, digest string) string {
		return `{` + pinned + `,"requires":{"` + alias + `":"` + digest + `"}}`
	}
	tool := `{"name":"get","inputSchema":` + object + `}`
	for _, test := range []struct {
		name, document string
		valid          bool
	}{
		{"an identity alone", `{` + pinned + `}`, true},
		{"a dependency", requires("orders", "sha256:"+strings.Repeat("a", 64)), true},
		{"a tool, a resource and an event of one name", schema(`"tools":[` + tool + `],"resources":[{"uri":"get","outputSchema":{}}],"events":[{"name":"get","inputSchema":` + object + `,"payloadSchema":{}}]`), true},
		{"no name", `{"identity":{"name":"","version":"1"}}`, false},
		{"no version", `{"identity":{"name":"a"}}`, false},
		{"an unknown member", `{` + pinned + `,"extra":1}`, false},
		{"an unnamed dependency", requires("", "sha256:"+strings.Repeat("a", 64)), false},
		{"a dependency by tag", requires("orders", "orders:latest"), false},
		{"a dependency by another digest", requires("orders", "sha512:"+strings.Repeat("a", 128)), false},
		{"a tool whose input is not an object", schema(`"tools":[{"name":"get","inputSchema":{"type":"string"}}]`), false},
		{"a tool twice", schema(`"tools":[` + tool + `,` + tool + `]`), false},
		{"a resource without a schema", schema(`"resources":[{"uri":"orders://a"}]`), false},
	} {
		if document, err := ParseDocument([]byte(test.document)); (err == nil) != test.valid {
			t.Errorf("%s: %v", test.name, err)
		} else if err == nil && string(document.Data) != test.document {
			t.Errorf("%s: kept %s", test.name, document.Data)
		}
	}
}

func TestLocalDependencyDocumentsAreComplete(t *testing.T) {
	checkout, extract := checkoutConsumer(t, TargetPy)
	path := checkout.Sources[0].Server.(Path)
	orders := Consumer{Name: "orders", Dir: path.Dir, Server: path, Targets: []string{TargetPy}, Sources: []Source{{Alias: "inventory", Server: document(t, ordersMetadata())}}}
	prepared, err := Prepare(t.Context(), []Consumer{checkout, orders}, Options{Run: extract})
	if err != nil {
		t.Fatal(err)
	}
	reference := prepared.Metadata()["checkout"].Requires["orders"]
	document := prepared.Documents()[reference]
	if document == nil || len(document.Requires) != 1 || document.Requires["inventory"] == "" {
		t.Fatalf("provider's own dependencies lost: %+v", document)
	}
	own, err := NewDocument(prepared.Metadata()["orders"])
	if err != nil || own.Digest != reference {
		t.Fatalf("consumer did not pin provider's published document: %v", err)
	}
	orders.Sources = []Source{{Server: Path{Dir: checkout.Dir}}}
	if _, err := Prepare(t.Context(), []Consumer{checkout, orders}, Options{Run: extract}); err == nil {
		t.Fatal("Prepare accepted a cyclic document graph")
	}
}
