package mcptype

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/holon-sh/cli/pkg/mcpcontract"
)

func benchmarkGoRequests() map[string]GenerateRequest {
	request := func(binding string, tools []mcpcontract.Tool) GenerateRequest {
		return GenerateRequest{
			Target: "go", Identity: mcpcontract.Identity{Name: "caller", Version: "1"},
			App: "caller", GoModule: "example.com/runtime",
			Contracts: map[string]*mcpcontract.Contract{binding: {Tools: tools}},
		}
	}
	requests := map[string]GenerateRequest{"shared": request("notebooks", notebookTools())}
	for _, depth := range []int{4, 8, 12} {
		schema := `{"type":"object","required":["label"],"properties":{"label":{"type":"string"}}}`
		for range depth - 1 {
			schema = `{"type":"object","required":["label"],"properties":{"label":{"type":"string"},"child":` + schema + `}}`
		}
		requests[fmt.Sprintf("depth-%02d", depth)] = request("items", []mcpcontract.Tool{{
			Name: "read", Input: json.RawMessage(`{"type":"object"}`), Output: json.RawMessage(schema),
		}})
	}
	return requests
}

func BenchmarkGenerateGo(b *testing.B) {
	requests := benchmarkGoRequests()
	for _, name := range sortedKeys(requests) {
		request := requests[name]
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			var files map[string][]byte
			for b.Loop() {
				var err error
				files, err = Generate(b.Context(), request)
				if err != nil {
					b.Fatal(err)
				}
			}
			if len(files["types.go"]) == 0 || len(files["clients.go"]) == 0 {
				b.Fatal("missing generated Go sources")
			}
		})
	}
}
