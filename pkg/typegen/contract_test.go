package typegen

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
)

func TestChangesToolAnnotations(t *testing.T) {
	in := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`)
	out := json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}`)
	meta := func(annotations string) *Metadata {
		tool := Tool{Name: "action", Input: in, Output: out}
		if annotations != "" {
			tool.Annotations = json.RawMessage(annotations)
		}
		return &Metadata{Identity: Identity{"example.com/backend", "1.0.0"}, Schema: &Contract{Tools: []Tool{tool}}}
	}

	for _, tc := range []struct {
		name                string
		expected, published *Metadata
		want                []string
	}{
		{
			name:      "read to destructive",
			expected:  meta(`{"readOnlyHint":true}`),
			published: meta(`{"readOnlyHint":false,"destructiveHint":true}`),
			want:      []string{"tool action annotations changed"},
		},
		{
			name:      "read to write",
			expected:  meta(`{"readOnlyHint":true}`),
			published: meta(`{"readOnlyHint":false,"destructiveHint":false}`),
			want:      []string{"tool action annotations changed"},
		},
		{
			name:      "nil to read",
			expected:  meta(""),
			published: meta(`{"readOnlyHint":true}`),
			want:      []string{"tool action annotations changed"},
		},
		{
			name:      "read to nil",
			expected:  meta(`{"readOnlyHint":true}`),
			published: meta(""),
			want:      []string{"tool action annotations changed"},
		},
		{
			name:      "nil vs empty object",
			expected:  meta(""),
			published: meta(`{}`),
		},
		{
			name:      "empty object vs null",
			expected:  meta(`{}`),
			published: meta(`null`),
		},
		{
			name:      "key order and whitespace equivalence",
			expected:  meta(`{"readOnlyHint":false,"destructiveHint":true}`),
			published: meta(`{ "destructiveHint": true, "readOnlyHint": false }`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Changes(tc.expected, tc.published); !slices.Equal(got, tc.want) {
				t.Fatalf("Changes = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("stale committed contract detects annotation drift", func(t *testing.T) {
		root := t.TempDir()
		orders, app := filepath.Join(root, "orders"), filepath.Join(root, "app")
		writeProvider(t, orders, "orders")
		put(t, app, "package.json", "{}")
		wasRead := Tool{Name: "action", Input: in, Output: out, Annotations: json.RawMessage(`{"readOnlyHint":true}`)}
		nowDestructive := Tool{Name: "action", Input: in, Output: out, Annotations: json.RawMessage(`{"readOnlyHint":false,"destructiveHint":true}`)}
		committedContract(t, orders, &Metadata{Identity: Identity{"example.com/orders", "1.0.0"}, Schema: &Contract{Tools: []Tool{wasRead}}})
		c := Consumer{Name: "app", Dir: app, Targets: []string{TargetTS}, Sources: []Source{{Server: Path{Dir: orders}}}}
		options := Options{Run: fakeRun(map[string]any{"example.com/orders": listing(nowDestructive)})}
		if _, err := Prepare(t.Context(), []Consumer{c}, options); err == nil {
			t.Fatal("Prepare accepted a committed contract whose tool annotations drifted")
		}
	})
}
