package flong

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestCallsGetTheirOwnAnswers(t *testing.T) {
	var calls sync.WaitGroup
	for caller := range 16 {
		calls.Go(func() {
			for round := range 8 {
				name := fmt.Sprintf("caller_%d_%d", caller, round)
				want := name + ": inputSchema must have type object"
				if got := fmt.Sprint(Check([]json.RawMessage{json.RawMessage(`{"name":"` + name + `","inputSchema":{"type":"string"}}`)})); got != want {
					t.Errorf("%q, want %q", got, want)
				}
				files, err := Generate(GenerateRequest{TargetGo, "orders", []json.RawMessage{json.RawMessage(`{"name":"` + name + `","inputSchema":{"type":"object"}}`)}})
				if err != nil || !strings.Contains(string(files["client.go"]), name) {
					t.Errorf("%s: %v, client.go %s", name, err, files["client.go"])
				}
			}
		})
	}
	calls.Wait()
}

func TestNoToolsAreAnEmptyList(t *testing.T) {
	if err := Check(nil); err != nil {
		t.Error(err)
	}
	if _, err := Generate(GenerateRequest{Target: TargetGo, Name: "a"}); err != nil {
		t.Error(err)
	}
}

func TestToolThatIsNotJSONIsRefused(t *testing.T) {
	if Check([]json.RawMessage{json.RawMessage(`{"name":`)}) == nil {
		t.Error("checked")
	}
}
