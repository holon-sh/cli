package typegen

import (
	"encoding/json"
	"reflect"
	"strings"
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
				`{"name":"run",` + input + `},{"name":"stop",` + input + `}`,
			},
			map[string]protocol.AccessRule{"get": {}, "remove": {}},
			[]Finding{{RuleUndeclaredEffect, "run"}, {RuleUndeclaredEffect, "stop"}, {RuleUnlistedTool, "remove"}},
			"",
		},
		{"listed twice before an invalid tool", []string{get, get + `,` + invalid}, nil, nil, "tool get is listed twice"},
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

func TestDecodeRefusesExactlyTheNamesProtocolRefuses(t *testing.T) {
	for _, test := range []struct{ name, token string }{
		{"empty", `""`},
		{"1024 bytes", `"` + strings.Repeat("a", 1024) + `"`},
		{"1025 bytes in 1024 characters", `"` + strings.Repeat("a", 1023) + `é"`},
		{"NUL", `"a\u0000b"`},
		{"CR", `"a\rb"`},
		{"LF", `"a\nb"`},
		{"tab", `"a\tb"`},
		{"line separator", `"a\u2028b"`},
		{"invalid UTF-8 in the page", "\"a\xffb\""},
	} {
		t.Run(test.name, func(t *testing.T) {
			var name string
			if err := json.Unmarshal([]byte(test.token), &name); err != nil {
				t.Fatal(err)
			}
			_, err := ListedTools{}.Decode([]json.RawMessage{json.RawMessage(`{"name":` + test.token + `,"inputSchema":{"type":"object"}}`)})
			if valid := protocol.ValidMCPName(name); (err == nil) != valid {
				t.Fatalf("Decode = %v; protocol.ValidMCPName = %t", err, valid)
			}
		})
	}
}
