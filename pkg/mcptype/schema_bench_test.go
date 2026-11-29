package mcptype

import (
	"bytes"
	"strconv"
	"testing"

	"github.com/holon-sh/cli/pkg/mcpcontract"
)

func BenchmarkSchemaReferences(b *testing.B) {
	for _, workload := range []struct {
		name  string
		sizes []int
	}{{"Shared", []int{32, 128, 384}}, {"Aliases", []int{8, 24, 48}}, {"InlineUnion", []int{16, 32, 64}}, {"Unshared", []int{32}}} {
		for _, size := range workload.sizes {
			schema := referenceBenchmarkSchema(workload.name, size)
			request := referenceBenchmarkRequest(schema)
			name := workload.name + "/" + strconv.Itoa(size)
			b.Run(name+"/Parse", func(b *testing.B) {
				check := func() shape {
					result, err := parseShape(b.Context(), schema, true)
					if err != nil {
						b.Fatal(err)
					}
					return result
				}
				result := check()
				last := "Use" + strconv.Itoa(size-1)
				member := result.value.fields[last].value
				if len(result.value.fields) != size {
					b.Fatalf("got %d properties, want %d", len(result.value.fields), size)
				}
				switch workload.name {
				case "Shared":
					if len(member.fields) != size || member.fields["Field0"].value.kind != kindString {
						b.Fatalf("missing shared fields for %s", last)
					}
				case "Aliases", "Unshared":
					if member.kind != kindString {
						b.Fatalf("missing string type for %s", last)
					}
				case "InlineUnion":
					if member.kind != kindUnion || len(member.items) != size {
						b.Fatalf("missing union members for %s", last)
					}
				}
				b.ReportAllocs()
				for b.Loop() {
					check()
				}
			})
			b.Run(name+"/Generate", func(b *testing.B) {
				generate := func() map[string][]byte {
					files, err := Generate(b.Context(), request)
					if err != nil {
						b.Fatal(err)
					}
					return files
				}
				files := generate()
				last := "Use" + strconv.Itoa(size-1)
				if !bytes.Contains(files[TypeScriptDeclarations], []byte(last)) {
					b.Fatalf("missing declaration for %s", last)
				}
				b.ReportAllocs()
				for b.Loop() {
					generate()
				}
				b.ReportMetric(float64(len(files[TypeScriptDeclarations])), "decl-bytes")
			})
		}
	}
}

func referenceBenchmarkRequest(schema Object) GenerateRequest {
	return GenerateRequest{
		Target:   "node",
		App:      "example.com/client",
		Identity: mcpcontract.Identity{Name: "example.com/client", Version: "1"},
		GoModule: "example.com/client",
		Contracts: map[string]*mcpcontract.Contract{"service": {
			Tools: []mcpcontract.Tool{{Name: "submit", Input: encode(schema)}},
		}},
	}
}

func referenceBenchmarkSchema(workload string, size int) Object {
	property := Object{"$ref": "#/$defs/Record"}
	properties := make(Object, size)
	definitions := Object{}
	schema := Object{"type": "object", "properties": properties, "$defs": definitions}

	switch workload {
	case "Shared":
		fields := make(Object, size)
		for i := range size {
			fields["Field"+strconv.Itoa(i)] = Object{"type": "string"}
		}
		definitions["Record"] = Object{"type": "object", "properties": fields}
	case "Aliases":
		definitions["Record"] = Object{"type": "string"}
		for i := range size {
			name := "Alias" + strconv.Itoa(i)
			definitions[name] = property
			property = Object{"$ref": "#/$defs/" + name}
		}
	case "InlineUnion":
		values := make([]Value, size)
		for i := range values {
			values[i] = "choice-" + strconv.Itoa(i)
		}
		schema["examples"] = []Value{Object{"enum": values}}
		property = Object{"$ref": "#/examples/0"}
	case "Unshared":
		delete(schema, "$defs")
		property = Object{"type": "string"}
	}

	for i := range size {
		properties["Use"+strconv.Itoa(i)] = property
	}
	return schema
}
