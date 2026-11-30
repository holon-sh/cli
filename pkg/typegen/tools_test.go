package typegen

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/holon-sh/protocol"
)

func TestCheck(t *testing.T) {
	const input = `"inputSchema":{"type":"object"}`
	const get, invalid = `{"name":"get",` + input + `}`, `{"name":"get","inputSchema":{"type":"string"}}`
	for _, test := range []struct {
		name     string
		pages    []string
		rules    map[string]protocol.AccessRule
		findings []Finding
		err      string
	}{
		{
			"effects and rules",
			[]string{
				`{"name":"get",` + input + `,"annotations":{"readOnlyHint":true}},{"name":"add",` + input + `,"annotations":{"destructiveHint":false}}`,
				`{"name":"run",` + input + `}`,
			},
			map[string]protocol.AccessRule{"get": {}, "remove": {}},
			[]Finding{{RuleUndeclaredEffect, "run"}, {RuleUnlistedTool, "remove"}},
			"",
		},
		{"listed twice", []string{get, get}, nil, nil, "tool get is listed twice"},
		{"listed twice before an invalid tool", []string{get + `,` + get + `,` + invalid}, nil, nil, "tool get is listed twice"},
		{"invalid and listed twice", []string{get + `,` + invalid}, nil, nil, "get: inputSchema must have type object"},
		{"invalid before undecodable", []string{invalid + `,{"name":5}`}, nil, nil, "get: inputSchema must have type object"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var pages []json.RawMessage
			for _, page := range test.pages {
				pages = append(pages, json.RawMessage(`{"tools":[`+page+`]}`))
			}
			served := &Served{Lists: map[string]ServedList{"tools/list": {Pages: pages}}}
			findings, err := served.Check(test.rules)
			var message string
			if err != nil {
				message = err.Error()
			}
			if message != test.err || !reflect.DeepEqual(findings, test.findings) {
				t.Fatalf("Check = %v, %v; want %v, %q", findings, err, test.findings, test.err)
			}
		})
	}
}
