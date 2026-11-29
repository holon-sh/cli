package typegen

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/holon-sh/cli/pkg/mcpcontract"
)

func benchmarkConsumers(dir string, size int) []Consumer {
	consumers := make([]Consumer, size)
	for i := range consumers {
		consumers[i] = Consumer{Name: fmt.Sprintf("app-%04d", i), Dir: dir}
	}
	return consumers
}

func BenchmarkPrepareLocalDependencies(b *testing.B) {
	provider := b.TempDir()
	entry := filepath.Join(provider, "server.py")
	if err := os.WriteFile(entry, []byte(pythonProvider), 0o600); err != nil {
		b.Fatal(err)
	}
	descriptor := `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`
	if err := os.WriteFile(filepath.Join(provider, "server.json"), []byte(descriptor), 0o600); err != nil {
		b.Fatal(err)
	}
	served := listing(lookupTool)
	providerPath := Path{Dir: provider, Served: &served}
	dependency := Path{Dir: entry, Served: &served}

	for _, size := range []int{32, 256, 2048} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			consumers := benchmarkConsumers(b.TempDir(), size)
			owner := size / 2
			for i := range consumers {
				consumers[i].Sources = []Source{{Server: dependency}}
			}
			consumers[owner] = Consumer{Name: "orders", Dir: provider, Server: providerPath}
			ctx := b.Context()
			var prepared *Prepared
			b.ReportAllocs()
			for b.Loop() {
				var err error
				prepared, err = Prepare(ctx, consumers, Options{})
				if err != nil {
					b.Fatal(err)
				}
			}
			want, err := NewDocument(ordersMetadata())
			if err != nil {
				b.Fatal(err)
			}
			if got := prepared.Documents()[want.Digest]; got == nil || !bytes.Equal(got.Data, want.Data) {
				b.Fatal("missing or changed orders contract")
			}
			metadata := prepared.Metadata()
			for i, c := range consumers {
				if i != owner && metadata[c.Name].Requires["orders"] != want.Digest {
					b.Fatalf("%s did not pin the orders contract", c.Name)
				}
			}
		})
	}
}

func BenchmarkPrepareAndWriteClients(b *testing.B) {
	orders, err := NewDocument(ordersMetadata())
	if err != nil {
		b.Fatal(err)
	}
	for _, size := range []int{32, 256, 2048} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			consumers := benchmarkConsumers(b.TempDir(), size)
			last := &consumers[len(consumers)-1]
			last.Targets = []string{TargetTS}
			last.Sources = []Source{{Server: orders}}
			stage := b.TempDir()
			ctx := b.Context()
			var writes time.Duration
			b.ReportAllocs()
			for b.Loop() {
				prepared, err := Prepare(ctx, consumers, Options{})
				if err != nil {
					b.Fatal(err)
				}
				start := time.Now()
				for _, c := range consumers {
					if err := prepared.WriteClients(c.Name, stage); err != nil {
						b.Fatal(err)
					}
				}
				writes += time.Since(start)
			}
			b.ReportMetric(float64(writes.Nanoseconds())/float64(b.N), "write-ns/op")
			// Most consumers have no targets, so slot I/O does not hide the cost of name lookups.
			data, err := os.ReadFile(filepath.Join(stage, "generated/holon-sh/index.d.mts"))
			if err != nil {
				b.Fatal(err)
			}
			if !bytes.HasPrefix(data, []byte("// "+mcpcontract.Marker+" app="+last.Name+"\n")) {
				b.Fatalf("generated clients lack the banner for %s", last.Name)
			}
			if !bytes.Contains(data, []byte(`"lookup"`)) {
				b.Fatal("generated clients lack the orders tool")
			}
		})
	}
}
