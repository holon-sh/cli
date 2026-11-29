package mcptype

import (
	"fmt"
	"testing"
)

func BenchmarkStructuralLabel(b *testing.B) {
	for _, width := range []int{0, 3, 4, 32, 256, 2048, 8192} {
		b.Run(fmt.Sprintf("fields=%d", width), func(b *testing.B) {
			value := typ{kind: kindObject, fields: make(map[string]field, width)}
			for i := range width {
				value.fields[fmt.Sprintf("field%05d", i)] = field{value: typ{kind: kindString}}
			}
			want := "Field00000Field00001Field00002Etc"
			switch width {
			case 0:
				want = ""
			case 3:
				want = "Field00000Field00001Field00002"
			}
			var got string
			b.ReportAllocs()
			for b.Loop() {
				got = structuralLabel(value)
			}
			if got != want {
				b.Fatalf("label = %q, want %q", got, want)
			}
		})
	}
}
