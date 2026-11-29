package mcptype

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// encode writes compact JSON with sorted object keys using the standard encoder.
func encode(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err) // Values come from validated JSON or the compiler's own wire types.
	}
	return data
}

func quoted(text string) string { return string(encode(text)) }

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

// unescape decodes a JSON pointer reference token.
func unescape(token string) string {
	return strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
}

// pointer resolves a JSON pointer as serde_json's Value::pointer does.
func pointer(root any, path string) (any, bool) {
	if path != "" && !strings.HasPrefix(path, "/") {
		return nil, false
	}
	target := root
	for _, token := range strings.Split(path, "/")[1:] {
		token = unescape(token)
		switch current := target.(type) {
		case map[string]any:
			next, ok := current[token]
			if !ok {
				return nil, false
			}
			target = next
		case []any:
			if strings.HasPrefix(token, "+") || (strings.HasPrefix(token, "0") && len(token) != 1) {
				return nil, false
			}
			index, err := strconv.Atoi(token)
			if err != nil || index < 0 || index >= len(current) {
				return nil, false
			}
			target = current[index]
		default:
			return nil, false
		}
	}
	return target, true
}
