package mcptype

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/holon-sh/cli/pkg/mcpcontract"
)

func BenchmarkGenerateNames(b *testing.B) {
	for _, target := range []string{"go", "python", "node"} {
		for _, workload := range []string{"distinct", "colliding"} {
			for _, size := range []int{32, 128, 512} {
				b.Run(fmt.Sprintf("%s/%s/%d", target, workload, size), func(b *testing.B) {
					request := nameBenchmarkRequest(target, workload, size)
					ctx := b.Context()
					b.ReportAllocs()
					for b.Loop() {
						if _, err := Generate(ctx, request); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		}
	}
}

func nameBenchmarkRequest(target, workload string, size int) GenerateRequest {
	tools := make([]mcpcontract.Tool, size)
	for i := range tools {
		name := fmt.Sprintf("read-project-%d", i)
		if workload == "colliding" {
			// Each tool differs only in the punctuation between words. Go, Python and
			// TypeScript all normalize the schema title to the same declaration name.
			const separators = "-._"
			var punctuation [6]byte
			num := i
			for j := range punctuation {
				punctuation[j] = separators[num%len(separators)]
				num /= len(separators)
			}
			name = fmt.Sprintf("read%cproject%cnotes%cfor%cactive%cuser%crecords",
				punctuation[0], punctuation[1], punctuation[2], punctuation[3], punctuation[4], punctuation[5])
		}
		tools[i] = mcpcontract.Tool{
			Name: name,
			Input: json.RawMessage(fmt.Sprintf(`{"type":"object","title":%q,"additionalProperties":false,
				"required":["id"],"properties":{"id":{"type":"string"},"limit":{"type":"integer"}}}`, name)),
		}
	}
	return GenerateRequest{
		Target: target, Identity: mcpcontract.Identity{Name: "caller", Version: "1"},
		App: "caller", GoModule: "example.com/runtime",
		Contracts: map[string]*mcpcontract.Contract{"notebooks": {Tools: tools}},
	}
}
