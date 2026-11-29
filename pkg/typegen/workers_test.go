package typegen

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type workerCounts struct {
	active, peak, started atomic.Int64
}

func (c *workerCounts) enter() func() {
	c.started.Add(1)
	active := c.active.Add(1)
	for peak := c.peak.Load(); active > peak && !c.peak.CompareAndSwap(peak, active); peak = c.peak.Load() {
	}
	return func() { c.active.Add(-1) }
}

func BenchmarkPrepareWorkers(b *testing.B) {
	b.Run("paths", func(b *testing.B) {
		if _, err := typeLanguages["typescript"].localProgram(b.Context()); err != nil {
			b.Skip(err)
		}
		for _, count := range []int{4, 12, 24} {
			b.Run(fmt.Sprintf("jobs=%d", count), func(b *testing.B) {
				benchmarkPreparePaths(b, count)
			})
		}
	})
	b.Run("registry", func(b *testing.B) {
		for _, count := range []int{4, 16, 64} {
			b.Run(fmt.Sprintf("jobs=%d", count), func(b *testing.B) {
				benchmarkPrepareRegistry(b, count)
			})
		}
	})
}

func benchmarkPreparePaths(b *testing.B, count int) {
	root := b.TempDir()
	consumer := Consumer{Name: "caller", Dir: root}
	for i := range count {
		name := fmt.Sprintf("provider-%d", i)
		dir := filepath.Join(root, name)
		source := fmt.Sprintf(`
import { McpServer } from "@modelcontextprotocol/server";
const server = new McpServer({ name: "example.com/%s", version: "1.0.0", description: "provider" });
server.registerTool("read", {}, () => ({ content: [] }));
export default server;
`, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "server.ts"), []byte(source), 0o644); err != nil {
			b.Fatal(err)
		}
		consumer.Sources = append(consumer.Sources, Source{Alias: name, Server: Path{Dir: dir}})
	}
	var counts workerCounts
	options := Options{Run: func(ctx context.Context, language, tooling string, args []string, stdout io.Writer) error {
		defer counts.enter()()
		return runLocal(ctx, tooling, language, args, stdout, nil)
	}}
	benchmarkPrepare(b, consumer, options, &counts)
}

func benchmarkPrepareRegistry(b *testing.B, count int) {
	var counts workerCounts
	server := mcp.NewServer(&mcp.Implementation{Name: "example.com/provider", Version: "1.0.0", Description: "provider"}, nil)
	server.AddTool(&mcp.Tool{Name: "read", InputSchema: json.RawMessage(`{"type":"object"}`)}, nil)
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	mux.HandleFunc("GET /v0.1/servers/{name}/versions/{version}", func(w http.ResponseWriter, req *http.Request) {
		defer counts.enter()()
		time.Sleep(10 * time.Millisecond)
		_, _ = fmt.Fprintf(w, `{"server":{"name":%q,"version":"1.0.0","description":"provider","remotes":[{"type":"streamable-http","url":%q}]}}`,
			req.PathValue("name"), "http://"+req.Host+"/mcp")
	})
	httpServer := httptest.NewServer(mux)
	b.Cleanup(httpServer.Close)
	consumer := Consumer{Name: "caller", Dir: b.TempDir()}
	for i := range count {
		name := fmt.Sprintf("provider-%d", i)
		consumer.Sources = append(consumer.Sources, Source{Alias: name, Server: Registry{
			Name: "example.com/" + name, Version: "1.0.0", Registry: httpServer.URL,
		}})
	}
	benchmarkPrepare(b, consumer, Options{HTTPClient: httpServer.Client()}, &counts)
}

func benchmarkPrepare(b *testing.B, consumer Consumer, options Options, counts *workerCounts) {
	b.ReportAllocs()
	for b.Loop() {
		prepared, err := Prepare(b.Context(), []Consumer{consumer}, options)
		if err != nil {
			b.Fatal(err)
		}
		docs := prepared.Documents()
		pins := prepared.Metadata()[consumer.Name].Requires
		if len(pins) != len(consumer.Sources) || len(docs) != len(pins)+1 {
			b.Fatalf("prepared %d pins and %d documents for %d sources", len(pins), len(docs), len(consumer.Sources))
		}
		for _, source := range consumer.Sources {
			doc := docs[pins[source.Alias]]
			if doc == nil || doc.Identity.Name != "example.com/"+source.Alias || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != "read" {
				b.Fatalf("wrong contract for %s: %+v", source.Alias, doc)
			}
		}
	}
	if got, want := counts.started.Load(), int64(b.N*len(consumer.Sources)); got != want {
		b.Fatalf("started %d jobs, want %d", got, want)
	}
	b.ReportMetric(float64(counts.peak.Load()), "peak-workers")
}
