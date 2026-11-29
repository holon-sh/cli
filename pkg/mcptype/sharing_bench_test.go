package mcptype

import (
	"context"
	"fmt"
	"testing"

	"github.com/holon-sh/cli/pkg/mcpcontract"
)

func workflowTools(depth int) []mcpcontract.Tool {
	step := Object{"type": "object", "title": "RunCommand", "required": []string{"command"},
		"properties": Object{
			"command": Object{"type": "string"},
			"env":     Object{"type": "object", "additionalProperties": Object{"type": "string"}},
		}}
	for i := range depth {
		step = Object{"type": "object", "title": fmt.Sprintf("WorkflowGroup%d", i+1), "required": []string{"steps"},
			"properties": Object{
				"condition": Object{"enum": []string{"success", "always"}},
				"steps":     Object{"type": "array", "items": step},
				"timeout":   Object{"type": "integer"},
			}}
	}
	input := encode(Object{"type": "object", "required": []string{"workflow"},
		"properties": Object{
			"workflow": step,
			"revision": Object{"type": "string"},
		}})
	output := encode(Object{"type": "object", "required": []string{"status"},
		"properties": Object{
			"status": Object{"enum": []string{"ready", "failed"}},
			"issues": Object{"type": "array", "items": Object{"type": "string"}},
		}})
	return []mcpcontract.Tool{
		{Name: "validate", Input: input, Output: output},
		{Name: "preview", Input: input, Output: output},
		{Name: "apply", Input: input, Output: output},
	}
}

func BenchmarkTypeSharing(b *testing.B) {
	for _, workload := range []struct {
		name  string
		tools []mcpcontract.Tool
	}{
		{"notebooks", notebookTools()},
		{"workflow/8", workflowTools(8)},
		{"workflow/24", workflowTools(24)},
		{"workflow/60", workflowTools(60)},
	} {
		b.Run(workload.name, func(b *testing.B) {
			source := &mcpcontract.Contract{Tools: workload.tools}
			decoded, err := decodeContract(*source)
			if err != nil {
				b.Fatal(err)
			}
			var inputs, outputs []Object
			for _, name := range sortedKeys(decoded.Tools) {
				tool := decoded.Tools[name]
				inputs, outputs = append(inputs, tool.Input), append(outputs, tool.Output)
			}
			b.Run("parse", func(b *testing.B) {
				for b.Loop() {
					parseBenchmarkShapes(b, inputs)
					parseBenchmarkShapes(b, outputs)
				}
			})
			b.Run("share", func(b *testing.B) {
				for b.Loop() {
					b.StopTimer()
					in := parseBenchmarkShapes(b, inputs)
					out := parseBenchmarkShapes(b, outputs)
					b.StartTimer()
					share(in, declaresShared["node"])
					share(out, declaresShared["node"])
				}
			})
			b.Run("generate", func(b *testing.B) {
				request := GenerateRequest{Target: "node", App: "caller", Identity: mcpcontract.Identity{Name: "caller", Version: "1"},
					Contracts: map[string]*mcpcontract.Contract{"tools": source}}
				var files map[string][]byte
				for b.Loop() {
					var err error
					files, err = Generate(b.Context(), request)
					if err != nil {
						b.Fatal(err)
					}
				}
				var size int
				for _, data := range files {
					size += len(data)
				}
				if size == 0 {
					b.Fatal("generated no source")
				}
				b.ReportMetric(float64(size), "output-bytes/op")
			})
		})
	}
}

func parseBenchmarkShapes(b *testing.B, schemas []Object) []*shape {
	b.Helper()
	shapes := make([]*shape, len(schemas))
	for i, schema := range schemas {
		shaped, err := parseShape(context.Background(), schema, true)
		if err != nil {
			b.Fatal(err)
		}
		shapes[i] = &shaped
	}
	return shapes
}
