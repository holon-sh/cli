package typegen

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/holon-sh/protocol"
)

func TestCheck(t *testing.T) {
	const input = `"inputSchema":{"type":"object"}`
	const get, invalid = `{"name":"get",` + input + `}`, `{"name":"get","inputSchema":{"type":"string"}}`
	const output, hints = `"outputSchema":{"type":"object"}`, `"annotations":{"readOnlyHint":true}`
	const twice, refused, unlisted = "tool get is listed twice", "refused", "access.tools[remove] names a tool the app does not list"
	for _, test := range []struct {
		name     string
		pages    []string
		rules    map[string]protocol.AccessRule
		findings []string
		err      string
	}{
		{
			"findings of every page",
			[]string{
				`{"name":"get",` + input + `,` + output + `,` + hints + `},{"name":"add",` + input + `,` + output + `}`,
				`{"name":"run",` + input + `,` + hints + `}`,
			},
			map[string]protocol.AccessRule{"get": {}, "run": {}},
			[]string{"behavior-hints add", "output-schema run"},
			"",
		},
		{"rule for an unlisted tool", []string{get}, map[string]protocol.AccessRule{"get": {}, "remove": {}}, nil, unlisted},
		{"listed twice before an invalid tool", []string{get, get + `,` + invalid}, nil, nil, twice},
		{"invalid and listed twice", []string{get + `,` + invalid}, nil, nil, refused},
		{"undecodable", []string{get + `,{"name":5}`}, nil, nil, refused},
	} {
		t.Run(test.name, func(t *testing.T) {
			var pages []json.RawMessage
			for _, page := range test.pages {
				pages = append(pages, json.RawMessage(`{"tools":[`+page+`]}`))
			}
			served := &Served{Lists: map[string]ServedList{"tools/list": {Pages: pages}}}
			found, err := served.Check(test.rules)
			var message string
			switch {
			case err == nil:
			case slices.Contains([]string{twice, unlisted}, err.Error()):
				message = err.Error()
			default:
				message = refused
			}
			var findings []string
			for _, finding := range found {
				findings = append(findings, finding.Rule+" "+finding.Tool)
			}
			if message != test.err || !slices.Equal(findings, test.findings) {
				t.Fatalf("Check = %v, %v; want %v, %q", found, err, test.findings, test.err)
			}
		})
	}
}
