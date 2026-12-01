package typegen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

type schemas struct{ input, output string }

var (
	annotations  = []string{"description", "title", "$comment", "examples"}
	unordered    = []string{"required", "enum", "type"}
	schemaMaps   = []string{"properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies"}
	schemaValues = []string{"additionalProperties", "unevaluatedProperties", "propertyNames", "contains", "items", "prefixItems", "additionalItems", "unevaluatedItems", "not", "if", "then", "else", "contentSchema", "allOf", "anyOf", "oneOf"}
)

func normalized(schema json.RawMessage) string {
	decoder := json.NewDecoder(bytes.NewReader(schema))
	decoder.UseNumber()
	var value any
	_ = decoder.Decode(&value)
	normalize(value)
	return encoded(value)
}

func normalize(value any) {
	switch value := value.(type) {
	case map[string]any:
		for _, key := range annotations {
			delete(value, key)
		}
		for key, member := range value {
			switch {
			case slices.Contains(unordered, key):
				if items, ok := member.([]any); ok {
					slices.SortFunc(items, func(a, b any) int { return strings.Compare(encoded(a), encoded(b)) })
				}
			case slices.Contains(schemaMaps, key):
				if named, ok := member.(map[string]any); ok {
					for _, schema := range named {
						normalize(schema)
					}
				}
			case slices.Contains(schemaValues, key):
				normalize(member)
			}
		}
	case []any:
		for _, item := range value {
			normalize(item)
		}
	}
}

func encoded(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func (c *Contract) normalized() [len(kinds)]map[string]schemas {
	var normal [len(kinds)]map[string]schemas
	for i, tools := range c.lists() {
		normal[i] = make(map[string]schemas, len(tools))
		for _, tool := range tools {
			normal[i][tool.Name] = schemas{normalized(tool.Input), normalized(tool.Output)}
		}
	}
	return normal
}

func Changes(expected, published *Metadata) []string {
	switch {
	case expected.Schema == nil:
		return []string{"no expected contract"}
	case published == nil || published.Schema == nil:
		return []string{"no published contract"}
	}
	var changes []string
	if expected.Identity != published.Identity {
		changes = append(changes, fmt.Sprintf("identity %s expected, %s published", expected.Identity, published.Identity))
	}
	before, after := expected.Schema.normalized(), published.Schema.normalized()
	for i, kind := range kinds {
		for _, name := range slices.Sorted(maps.Keys(before[i])) {
			was := before[i][name]
			now, listed := after[i][name]
			switch {
			case !listed:
				changes = append(changes, fmt.Sprintf("%s %s removed", kind.name, name))
			case was.input != now.input:
				changes = append(changes, fmt.Sprintf("%s %s %s changed", kind.name, name, kind.input))
			case was.output != now.output:
				changes = append(changes, fmt.Sprintf("%s %s %s changed", kind.name, name, kind.output))
			}
		}
	}
	return changes
}
