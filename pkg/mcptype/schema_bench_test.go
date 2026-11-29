package mcptype

import (
	"strconv"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
)

func BenchmarkParseToolSchema(b *testing.B) {
	for _, width := range []int{8, 64, 256, 1024, 4096} {
		b.Run(strconv.Itoa(width), func(b *testing.B) {
			schema, names := testfiles.WideToolSchema(width)
			ctx := b.Context()
			b.ReportAllocs()
			var got shape
			var err error
			for b.Loop() {
				got, err = parseShape(ctx, schema, false)
				if err != nil {
					b.Fatal(err)
				}
			}
			if got.value.kind != kindObject || len(got.value.fields) != width {
				b.Fatalf("parsed schema has kind %v and %d fields, want object with %d fields", got.value.kind, len(got.value.fields), width)
			}
			kinds := []typeKind{kindString, kindInteger, kindBoolean, kindNumber, kindArray}
			for i, name := range names {
				field, ok := got.value.fields[name]
				kind, required := kinds[i%len(kinds)], i%2 == 0
				if !ok || field.value.kind != kind || field.required != required {
					b.Fatalf("field %q present=%t kind=%v required=%t, want present kind=%v required=%t", name, ok, field.value.kind, field.required, kind, required)
				}
				if kind == kindArray && (len(field.value.items) != 1 || field.value.items[0].kind != kindString) {
					b.Fatalf("field %q should be an array of strings", name)
				}
			}
		})
	}
}
