package typegen

import "testing"

func TestParseDocument(t *testing.T) {
	for _, invalid := range []string{
		`{"version":1,"identity":{"name":"a","version":"1"},"contract":{"tools":[]}}`,
		`{"schema":{"tools":[]}}`,
		`{"identity":{"name":"a","version":"1"},"requires":{"orders":"sha256:abc"}}`,
		`{"identity":{"name":"a","version":"1"},"schema":{"tools":[{"name":"get","inputSchema":{"type":"string"}}]}}`,
		`{"identity":{"name":"a","version":"1"},"schema":{"tools":[{"name":"get","inputSchema":null}]}}`,
		`{"identity":{"name":"a","version":"1"},"schema":{"tools":[{"name":"get\n","inputSchema":{"type":"object"}}]}}`,
	} {
		if _, err := ParseDocument([]byte(invalid)); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}
	// A schema's text can hold half an emoji, as JSON.stringify writes a description a JavaScript server
	// sliced through one.
	data := `{"identity":{"name":"a","version":"1"},"schema":{"tools":[{"name":"get","inputSchema":{"type":"object","description":"\ud83d"}}]}}`
	if _, err := ParseDocument([]byte(data)); err != nil {
		t.Fatal(err)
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
