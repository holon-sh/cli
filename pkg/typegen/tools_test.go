package typegen

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/holon-sh/protocol"
)

func TestCheck(t *testing.T) {
	get, run := json.RawMessage(`{"tools":[{"name":"get","inputSchema":{"type":"object"}}]}`), json.RawMessage(`{"tools":[{"name":"run","inputSchema":{"type":"object"}}]}`)
	served := &Served{Lists: map[string]ServedList{"tools/list": {Pages: []json.RawMessage{get, run}}}}
	unlisted, err := served.Check(map[string]protocol.AccessRule{"get": {}, "remove": {}, "add": {}, "run": {}})
	if err != nil || !slices.Equal(unlisted, []string{"add", "remove"}) {
		t.Fatalf("Check = %v, %v", unlisted, err)
	}
	served.Lists["tools/list"] = ServedList{Pages: []json.RawMessage{get, get}}
	if _, err := served.Check(nil); err == nil {
		t.Fatal("Check accepted a tool listed twice")
	}
}
