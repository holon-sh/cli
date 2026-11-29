package cli

import (
	"strconv"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
)

func BenchmarkToolSignature(b *testing.B) {
	for _, width := range []int{8, 64, 256, 1024, 4096} {
		b.Run(strconv.Itoa(width), func(b *testing.B) {
			schema, names := testfiles.WideToolSchema(width)
			params := make([]string, width)
			for i := 0; i < width; i += 2 {
				params[i/2] = names[i]
				params[width/2+i/2] = names[i+1] + "?"
			}
			want := strings.Join(params, ", ")
			b.ReportAllocs()
			var got string
			for b.Loop() {
				got = signature(schema)
			}
			if got != want {
				b.Fatalf("signature = %q, want %q", got, want)
			}
		})
	}
}
