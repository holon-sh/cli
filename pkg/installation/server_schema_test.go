package installation

import (
	"bytes"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestServerJSONSchema(t *testing.T) {
	generated, err := ServerJSONSchema()
	if err != nil {
		t.Fatal(err)
	}
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(generated))
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("server", document); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("server")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		holon string
		valid bool
	}{
		{`"requires":{"orders":{"name":"io.github.acme/orders","version":"1.0.0"}},"egress":[{"host":"{API_HOST}","ports":[443]}]`, true},
		{`"requires":{"orders":{"name":"io.github.acme/orders","version":"1.0.0","mayAct":true}}`, true},
		{`"requires":{"orders":{"name":"io.github.acme/orders"}}`, false},
		{`"requires":{"orders":{"url":"https://orders.example/mcp"}}`, true},
		{`"requires":{"orders":{"mayAct":true}}`, true},
		{`"requires":{"orders":{}}`, true},
		{`"requires":null`, true},
		{`"requires":{},"egress":null`, false},
		{`"requires":{},"unknown":true`, false},
		{`"requires":{},"reach":"person"`, true},
		{`"requires":{},"reach":"everyone"`, false},
		{`"requires":{},"wellKnown":["oauth-protected-resource"]`, true},
		{`"requires":{},"wellKnown":["oauth-protected-resource/mcp"]`, false},
	} {
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(`{"name":"io.github.acme/app","version":"1.0.0","packages":[],"_meta":{"other.publisher":{"custom":true},` +
			`"io.modelcontextprotocol.registry/publisher-provided":{"other.extension":{},"sh.holon":{` + test.holon + `}}}}`))
		if err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(value); (err == nil) != test.valid {
			t.Errorf("%s: valid=%t: %v", test.holon, test.valid, err)
		}
	}
}
