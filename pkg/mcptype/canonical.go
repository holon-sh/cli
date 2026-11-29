package mcptype

import (
	"bytes"
	"slices"
)

var (
	annotations  = []string{"description", "title", "$comment", "examples"}
	unordered    = []string{"required", "enum", "type"}
	schemaMaps   = []string{"properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies"}
	schemaValues = []string{"additionalProperties", "unevaluatedProperties", "propertyNames", "contains", "items", "prefixItems", "additionalItems", "unevaluatedItems", "not", "if", "then", "else", "contentSchema", "allOf", "anyOf", "oneOf"}
)

func canonicalContract(contract contract) {
	for _, part := range parts {
		for _, entry := range part.entries(contract) {
			normalize(entry.Input)
			normalize(entry.Output)
		}
	}
}

func normalize(value any) {
	switch value := value.(type) {
	case []any:
		for _, item := range value {
			normalize(item)
		}
	case map[string]any:
		for _, key := range annotations {
			delete(value, key)
		}
		for key, item := range value {
			switch {
			case slices.Contains(unordered, key):
				items, _ := item.([]any)
				slices.SortStableFunc(items, func(a, b any) int { return bytes.Compare(encode(a), encode(b)) })
			case slices.Contains(schemaMaps, key):
				schemas, _ := item.(map[string]any)
				for _, schema := range schemas {
					normalize(schema)
				}
			case slices.Contains(schemaValues, key):
				normalize(item)
			}
		}
	}
}
