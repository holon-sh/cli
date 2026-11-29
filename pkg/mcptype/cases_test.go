package mcptype

import (
	"encoding/json"
	"testing"
)

func generate(t *testing.T, input string) (map[string][]byte, error) {
	var request GenerateRequest
	if err := json.Unmarshal([]byte(input), &request); err != nil {
		t.Fatal(err)
	}
	return Generate(t.Context(), request)
}

const kitchenSink = `{
  "tools": [
    {"name": "kitchen-sink", "inputSchema": {"type": "object", "additionalProperties": false, "required": ["literals"],
      "properties": {
        "openTuple": {"type": "array", "items": [{"type": "boolean"}], "additionalItems": {"type": "number"}},
        "literals": {"enum": ["a", 1, 2.5, -3, true, null, [1], {"k": "v"}, 1.0, 1e21, -0]},
        "constString": {"const": "it's \"quoted\"\n"},
        "allConflict": {"allOf": [{"type": "object", "properties": {"a": {"type": "string"}}}, {"type": "object", "properties": {"a": {"type": "integer"}}}]},
        "allNonObject": {"allOf": [{"type": "string"}, {"type": "object"}]},
        "emptyAll": {"allOf": []},
        "emptyAny": {"anyOf": []},
        "mapOf": {"type": "object", "additionalProperties": {"type": "string"}},
        "cycle": {"$ref": "#/$defs/Node"},
        "pointerEscape": {"$ref": "#/$defs/a~1b~0c"},
        "arrayRef": {"$ref": "#/$defs/list/prefixItems/0"},
        "rootRef": {"$ref": "#"},
        "falseSchema": false,
        "plainArray": {"type": "array"},
        "files": {"type": "array", "items": {"type": "object", "x-mcp-file": {"accept": ["image/png"], "maxSize": 1048576}, "required": ["id", "mimeType", "size"],
          "properties": {"id": {"type": "string"}, "name": {"type": "string"}, "mimeType": {"type": "string"}, "size": {"type": "integer"}, "data": {"type": "string"}}}}
      },
      "$defs": {
        "Node": {"type": "object", "properties": {"next": {"$ref": "#/$defs/Node"}, "value": {"type": "integer"}}, "required": ["value"], "additionalProperties": false},
        "a/b~c": {"type": "integer"},
        "list": {"type": "array", "prefixItems": [{"type": "string"}]}
      }
    }},
    {"name": "weird-keys", "inputSchema": {"type": "object", "additionalProperties": false, "properties": {"x\"quote": {"type": "string"}, "ünïcode": {"type": "integer"}, "-": {"type": "boolean"}, "": {"type": "null"}}, "required": [""]},
     "outputSchema": {"type": "object", "additionalProperties": false, "properties": {"tab\tname": {"type": "string"}, "nl\nname": {"type": "string"}, "a.b": {"type": "string"}}, "required": ["tab\tname"]}},
    {"name": "class", "inputSchema": {"type": "object", "properties": {"opt": {"type": "object", "additionalProperties": false, "properties": {"n": {"type": "number"}}}}, "additionalProperties": false}, "outputSchema": {"type": "array", "items": {"$ref": "#/items"}}},
    {"name": "get-order", "inputSchema": {"type": "object", "properties": {"id": {"type": "string"}}, "additionalProperties": false, "required": ["id"]}},
    {"name": "get_order", "inputSchema": {"type": "object", "properties": {"id": {"type": "string"}}, "additionalProperties": false, "required": ["id"]}},
    {"name": "runtime.run", "inputSchema": {"type": "object", "properties": {"code": {"type": "string"}}, "additionalProperties": false, "required": ["code"]}, "outputSchema": {"type": "object", "properties": {"stdout": {"type": "string"}}, "additionalProperties": false, "required": ["stdout"]}},
    {"name": "order.list", "inputSchema": {"type": "object"}},
    {"name": "order/list", "inputSchema": {"type": "object"}},
    {"name": "_hidden", "inputSchema": {"type": "object"}},
    {"name": "123", "inputSchema": {"type": "object"}},
    {"name": "-", "inputSchema": {"type": "object"}}
  ]
}`

func TestGenerateRejectsInvalidRequests(t *testing.T) {
	for _, test := range []struct{ name, patch string }{
		{"go-module-missing", `"target": "go", "go_module": ""`},
		{"app-newline", `"app": "marker\nimport os"`},
		{"binding-empty", `"contracts": {"": {"tools": []}}`},
		{"bad-target", `"target": "wasm"`},
		{"identity-empty", `"identity": {"name": "", "version": "1"}`},
		{"duplicate-tool", `"contracts": {"x": {"tools": [{"name":"read", "inputSchema":{"type":"object"}}, {"name":"read", "inputSchema":{"type":"object"}}]}}`},
		{"output-null", `"contracts": {"x": {"tools": [{"name":"read", "inputSchema":{"type":"object"}, "outputSchema":null}]}}`},
		{"duplicate-event", `"contracts": {"x": {"tools": [], "events": [{"name":"e", "inputSchema":{"type":"object"}, "payloadSchema":{}}, {"name":"e", "inputSchema":{"type":"object"}, "payloadSchema":{}}]}}`},
		{"duplicate-resource", `"contracts": {"x": {"tools": [], "resources": [{"uri":"r://a", "outputSchema":{}}, {"uri":"r://a", "outputSchema":{}}]}}`},
		{"unresolved-ref", `"contracts": {"x": {"tools": [{"name": "t", "inputSchema": {"type": "object", "properties": {"p": {"$ref": "#/nope"}}}}]}}`},
		{"external-ref-in-cycle", `"contracts": {"x": {"tools": [{"name": "t", "inputSchema": {"type": "object", "properties": {"p": {"$ref": "#/$defs/A"}}, "$defs": {"A": {"anyOf": [{"$ref": "/$defs/B"}]}, "B": {"$ref": "#/$defs/A"}}}}]}}`},
		{"schema-number", `"contracts": {"x": {"tools": [{"name": "t", "inputSchema": {"type": "object", "properties": {"p": 5}}}]}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := generate(t, `{"target": "node", "identity": {"name": "a", "version": "1"}, "app": "a", "go_module": "example.com/runtime", `+test.patch+`}`); err == nil {
				t.Fatal("accepted an invalid generation request")
			}
		})
	}
}
