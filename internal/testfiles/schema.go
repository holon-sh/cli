package testfiles

import (
	"fmt"
	"slices"
)

// WideToolSchema returns a tool input schema and its property names in lexical order.
// It models numbered record attributes, with every other attribute required.
func WideToolSchema(width int) (map[string]any, []string) {
	properties := make(map[string]any, width)
	names := make([]string, width)
	required := make([]any, 0, width/2)
	kinds := []string{"string", "integer", "boolean", "number", "array"}
	for i := range names {
		name := fmt.Sprintf("attribute_%04d", i)
		kind := kinds[i%len(kinds)]
		property := map[string]any{"type": kind, "description": "Value to write to this record attribute."}
		if kind == "array" {
			property["items"] = map[string]any{"type": "string"}
		}
		properties[name] = property
		names[i] = name
		if i%2 == 0 {
			required = append(required, name)
		}
	}
	slices.Reverse(required)
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}, names
}
