package typegen

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestChanges(t *testing.T) {
	const (
		order     = `{"type":"object","properties":{"id":{"type":"string"},"n":{"type":"number","maximum":1.0}},"required":["id","n"],"anyOf":[{"const":{"title":"t"}}]}`
		annotated = `{"$comment":"c","type":"object","required":["n","id"],"anyOf":[{"title":"c","const":{"title":"t"}}],"properties":{"n":{"maximum":1.0,"type":"number","title":"N"},"id":{"type":"string","description":"The id","examples":["1"]}}}`
		rounded   = `{"type":"object","properties":{"id":{"type":"string"},"n":{"type":"number","maximum":1}},"required":["id","n"],"anyOf":[{"const":{"title":"t"}}]}`
		named     = `{"type":"object","properties":{"id":{"type":"string"},"n":{"type":"number","maximum":1.0},"title":{}},"required":["id","n"],"anyOf":[{"const":{"title":"t"}}]}`
		untitled  = `{"type":"object","properties":{"id":{"type":"string"},"n":{"type":"number","maximum":1.0}},"required":["id","n"],"anyOf":[{"const":{}}]}`
	)
	contract := func(tools []Tool, resource, input, payload string) *Metadata {
		return &Metadata{Identity: Identity{"a", "1"}, Schema: &Contract{
			Tools:     tools,
			Resources: []Resource{{URI: "orders://a", Output: json.RawMessage(resource)}},
			Events:    []Event{{Name: "paid", Input: json.RawMessage(input), Payload: json.RawMessage(payload)}},
		}}
	}
	get := func(input, output string) Tool { return Tool{"get", json.RawMessage(input), json.RawMessage(output)} }
	list := Tool{Name: "list", Input: json.RawMessage(order)}
	typed, added := Tool{"list", list.Input, list.Input}, Tool{"new", list.Input, list.Input}
	tools := []Tool{get(order, order), list}
	expected := contract(tools, order, order, order)
	for _, test := range []struct {
		name      string
		published *Metadata
		want      []string
	}{
		{"annotations and order", contract([]Tool{list, get(annotated, annotated)}, annotated, annotated, annotated), nil},
		{"a tool more", contract(append(tools, added), order, order, order), nil},
		{"everything gone", &Metadata{Identity: expected.Identity, Schema: &Contract{}}, []string{"tool get removed", "tool list removed", "resource orders://a removed", "event paid removed"}},
		{"a number as written", contract([]Tool{get(rounded, order), list}, order, order, order), []string{"tool get input changed"}},
		{"a property named like an annotation", contract([]Tool{get(order, named), list}, order, order, order), []string{"tool get output changed"}},
		{"a value named like an annotation", contract([]Tool{get(order, untitled), list}, order, order, order), []string{"tool get output changed"}},
		{"a tool's input and output", contract([]Tool{get(named, named), list}, order, order, order), []string{"tool get input changed"}},
		{"an output more", contract([]Tool{get(order, order), typed}, order, order, order), []string{"tool list output changed"}},
		{"a resource's contents", contract(tools, named, order, order), []string{"resource orders://a contents changed"}},
		{"an event's arguments", contract(tools, order, named, order), []string{"event paid arguments changed"}},
		{"an event's data", contract(tools, order, order, named), []string{"event paid data changed"}},
		{"another version", &Metadata{Identity: Identity{"a", "2"}, Schema: expected.Schema}, []string{"identity a@1 expected, a@2 published"}},
		{"no contract", &Metadata{Identity: expected.Identity}, []string{"no published contract"}},
		{"nothing", nil, []string{"no published contract"}},
	} {
		if changes := Changes(expected, test.published); !slices.Equal(changes, test.want) {
			t.Errorf("%s: %q, want %q", test.name, changes, test.want)
		}
	}
	if changes := Changes(&Metadata{Identity: expected.Identity}, expected); !slices.Equal(changes, []string{"no expected contract"}) {
		t.Errorf("no expected contract: %q", changes)
	}
}
