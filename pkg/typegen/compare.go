package typegen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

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
	lists := published.Schema.lists()
	for i, kind := range kinds {
		for _, was := range slices.SortedFunc(slices.Values(expected.Schema.lists()[i]), byName) {
			change, now := "", slices.IndexFunc(lists[i], func(tool Tool) bool { return tool.Name == was.Name })
			switch {
			case now < 0:
				change = " removed"
			case normalized(was.Input) != normalized(lists[i][now].Input):
				change = " " + kind.input + " changed"
			case normalized(was.Output) != normalized(lists[i][now].Output):
				change = " " + kind.output + " changed"
			default:
				continue
			}
			changes = append(changes, kind.name+" "+was.Name+change)
		}
	}
	return changes
}
