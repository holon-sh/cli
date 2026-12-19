package typegen

import (
	"encoding/json"
	"testing"

	"github.com/holon-sh/protocol"
)

func TestCheck(t *testing.T) {
	const get, run = `{"name":"get","inputSchema":{"type":"object"}}`, `{"name":"run","inputSchema":{"type":"object"}}`
	for _, test := range []struct {
		name    string
		pages   []string
		rules   map[string]protocol.AccessRule
		refused bool
	}{
		{"rules for listed tools", []string{"[" + get + "]", "[" + run + "]", "null"}, map[string]protocol.AccessRule{"get": {}, "run": {}}, false},
		{"rule for an unlisted tool", []string{"[" + get + "]"}, map[string]protocol.AccessRule{"remove": {}}, true},
		{"listed twice", []string{"[" + get + "]", "[" + get + "]"}, nil, true},
		{"invalid", []string{`[{"name":"get","inputSchema":{"type":"string"}}]`}, nil, true},
		{"undecodable", []string{`[{"name":5}]`}, nil, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var pages []json.RawMessage
			for _, page := range test.pages {
				pages = append(pages, json.RawMessage(`{"tools":`+page+`}`))
			}
			served := &Served{Lists: map[string]ServedList{"tools/list": {Pages: pages}}}
			if _, err := served.Check(test.rules); (err != nil) != test.refused {
				t.Fatalf("Check = %v, want refused %t", err, test.refused)
			}
		})
	}
}
