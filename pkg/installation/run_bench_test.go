package installation

import (
	"bytes"
	"fmt"
	"testing"
	"time"
)

func BenchmarkResumingWriter(b *testing.B) {
	for _, records := range []int{256, 2048, 16384} {
		var input, want []byte
		start := time.Date(2026, time.November, 7, 10, 0, 0, 0, time.UTC)
		for i := range records {
			at := start.Add(time.Duration(i) * time.Millisecond)
			message := fmt.Sprintf(" INFO worker completed job id=%06d queue=default duration_ms=24\n  request verified and response written to the connection\n", i)
			input = at.AppendFormat(input, time.RFC3339Nano)
			input = append(input, message...)
			want = at.Local().AppendFormat(want, time.TimeOnly)
			want = append(want, message...)
		}
		for _, chunk := range []int{64, 1024, 32 * 1024} {
			b.Run(fmt.Sprintf("records=%d/chunk=%d", records, chunk), func(b *testing.B) {
				b.SetBytes(int64(len(input)))
				b.ReportAllocs()
				for b.Loop() {
					output := &benchmarkLogOutput{b: b, remaining: want}
					writer := resumingWriter{out: output}
					for offset := 0; offset < len(input); offset += chunk {
						p := input[offset:min(offset+chunk, len(input))]
						if n, err := writer.Write(p); n != len(p) || err != nil {
							b.Fatalf("Write(%d bytes) = %d, %v", len(p), n, err)
						}
					}
					if len(output.remaining) != 0 {
						b.Fatalf("missing %d output bytes", len(output.remaining))
					}
				}
			})
		}
	}
}

type benchmarkLogOutput struct {
	b         *testing.B
	remaining []byte
}

func (w *benchmarkLogOutput) Write(p []byte) (int, error) {
	if len(p) == 0 || p[len(p)-1] != '\n' || !bytes.HasPrefix(w.remaining, p) {
		w.b.Fatalf("unexpected output write of %d bytes with %d expected bytes remaining", len(p), len(w.remaining))
	}
	w.remaining = w.remaining[len(p):]
	return len(p), nil
}
