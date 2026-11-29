package installation

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/util/sets"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/protocol"
)

func BenchmarkDevReadyApps(b *testing.B) {
	for _, n := range []int{64, 256, 1024} {
		for _, workload := range []struct {
			name              string
			consumers, degree int
		}{
			{"fixed", 16, 1},
			{"growing", n / 2, n / 8},
		} {
			b.Run(fmt.Sprintf("%s/apps=%d", workload.name, n), func(b *testing.B) {
				apps := make([]manifestApp, n)
				d := devLoop{manifest: manifestSpec{Apps: apps}, sent: map[string]string{}}
				for i := range apps {
					apps[i] = manifestApp{Name: fmt.Sprintf("app-%04d", i), Path: "source"}
					d.sent[apps[i].Name] = "sent"
				}
				d.sent[apps[n-2].Name] = "" // Seeded in the reused session.
				delete(d.sent, apps[n-1].Name)
				var want []string
				for i := range apps {
					if i < workload.consumers {
						for j := range workload.degree - 1 {
							apps[i].resolved.Requires = append(apps[i].resolved.Requires, apps[n/2+j].Name)
						}
						if i%2 == 0 {
							apps[i].resolved.Requires = append(apps[i].resolved.Requires, apps[n-2+(i/2)%2].Name)
							continue
						}
						apps[i].resolved.Requires = append(apps[i].resolved.Requires, apps[n/2+workload.degree-1].Name)
					}
					want = append(want, apps[i].Name)
				}
				b.ReportAllocs()
				for b.Loop() {
					got, last := d.readyApps()
					if last || len(got) != len(want) {
						b.Fatalf("ready = %d, last = %t, want %d ready with sources pending", len(got), last, len(want))
					}
					for i := range want {
						if got[i].Name != want[i] {
							b.Fatalf("ready app %d = %s, want %s", i, got[i].Name, want[i])
						}
					}
				}
				b.ReportMetric(float64(workload.consumers*workload.degree), "edges/op")
			})
		}
	}
}

func BenchmarkDevReloadBatch(b *testing.B) {
	root := benchmarkDevSource(b)
	ctx := b.Context()
	kept := manifestApp{Name: "kept", Path: root}
	packed, cleanup, err := (&devLoop{}).pack(ctx, kept)
	cleanup()
	if err != nil {
		b.Fatal(err)
	}
	key := packed.key.String()
	for _, n := range []int{64, 512, 4096} {
		for _, batch := range []int{1, n} {
			b.Run(fmt.Sprintf("session=%d/batch=%d", n, batch), func(b *testing.B) {
				var output bytes.Buffer
				d := devLoop{sent: map[string]string{kept.Name: key}}
				d.options.output, _, _ = newProgressOutput(io.Discard, &output, false, nil)
				for i := range n - 1 {
					d.session.Apps = append(d.session.Apps, protocol.App{Name: fmt.Sprintf("remote-%04d", i)})
				}
				d.session.Apps = append(d.session.Apps, protocol.App{Name: kept.Name})
				apps := []manifestApp{kept}
				var want strings.Builder
				for i := range batch - 1 {
					name := fmt.Sprintf("removed-%04d", i)
					apps = append(apps, manifestApp{Name: name, Path: root})
					fmt.Fprintf(&want, "%s failed: application removed from the session\n", name)
				}
				check := func() {
					if ok := d.reload(ctx, apps); ok != (batch == 1) || d.sent[kept.Name] != key {
						b.Fatalf("reload succeeded = %t, kept source = %q", ok, d.sent[kept.Name])
					}
				}
				check()
				if output.String() != want.String() {
					b.Fatal("reload messages differ from the expected removal errors")
				}
				b.ReportAllocs()
				for b.Loop() {
					check()
				}
			})
		}
	}
}

func BenchmarkDevGenerate(b *testing.B) {
	root := benchmarkDevSource(b)
	var sends, reads atomic.Int64
	registry := newImageRegistry()
	server := mcp.NewServer(&mcp.Implementation{Name: "bench", Version: "1"}, nil)
	tool := &mcp.Tool{Name: protocol.ToolGetAppContract, InputSchema: json.RawMessage(`{"type":"object"}`)}
	server.AddTool(tool, func(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var input protocol.AppRequest
		if err := json.Unmarshal(request.Params.Arguments, &input); err != nil {
			return nil, err
		}
		if input.App != "alpha" {
			return nil, fmt.Errorf("unexpected contract request for %q", input.App)
		}
		reads.Add(1)
		return &mcp.CallToolResult{StructuredContent: json.RawMessage(servedContract)}, nil
	})
	mux := http.NewServeMux()
	control := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	mux.HandleFunc(protocol.MCPPath, func(w http.ResponseWriter, r *http.Request) {
		r.Host = "localhost"
		control.ServeHTTP(w, r)
	})
	mux.Handle("/v2/", registry)
	mux.HandleFunc("POST /sessions/bench/apps/alpha/source", func(w http.ResponseWriter, r *http.Request) {
		if n, err := io.Copy(io.Discard, r.Body); n == 0 || err != nil {
			http.Error(w, "missing source overlay", http.StatusBadRequest)
			return
		}
		sends.Add(1)
		installationtest.WriteJSON(w, protocol.ReloadAppResult{})
	})
	httpServer := httptest.NewTLSServer(mux)
	b.Cleanup(httpServer.Close)
	manager := &Client{client: newAPIClient(httpServer.URL, installationtest.OriginClient(httpServer), 0)}
	manager.info.ImageRepositoryPrefix = strings.TrimPrefix(httpServer.URL, "https://") + "/bench"
	for _, n := range []int{64, 256, 1024} {
		b.Run(fmt.Sprintf("apps=%d", n), func(b *testing.B) {
			var output bytes.Buffer
			clock := testingclock.NewFakeClock(time.Time{})
			progress, _, _ := newProgressOutput(io.Discard, &output, false, clock)
			options := buildOptions{manager: manager, host: protocol.DevHost, HTTPClient: httpServer.Client(), output: progress}
			apps := make([]manifestApp, n)
			session := protocol.SessionResponse{Name: "bench", UID: sessionUID}
			for i := range n - 1 {
				name := fmt.Sprintf("remote-%04d", i)
				apps[i] = manifestApp{Name: name}
				session.Apps = append(session.Apps, protocol.App{Name: name})
			}
			app := manifestApp{Name: "alpha", Path: root, resolved: resolvedApp{App: protocol.App{Access: &protocol.AppAccess{}}}}
			app.resolved.Requires = []string{apps[0].Name}
			apps[n-1] = app
			session.Apps = append(session.Apps, protocol.App{Name: app.Name, Source: true})
			sends.Store(0)
			reads.Store(0)
			b.ReportAllocs()
			for b.Loop() {
				d := devLoop{manager: manager, options: options, session: session, manifest: manifestSpec{Apps: apps},
					sent: map[string]string{}, accepted: map[string]*preparedTypes{}, clock: clock,
					updating: sets.New[string](), background: b.Context(), recording: map[string]context.CancelCauseFunc{}}
				err := d.generate(b.Context())
				d.records.Wait()
				clock.Step(time.Minute)
				if err != nil || d.sent[app.Name] == "" || output.Len() != 0 {
					b.Fatalf("generate error = %v, sent = %t, output = %q", err, d.sent[app.Name] != "", output.String())
				}
			}
			if sends.Load() != int64(b.N) || reads.Load() != int64(b.N) {
				b.Fatalf("source sends = %d, contract reads = %d, want %d each", sends.Load(), reads.Load(), b.N)
			}
			registry.mu.Lock()
			recorded := registry.items["bench/alpha/manifests/"+sessionUID].data
			registry.mu.Unlock()
			if !json.Valid(recorded) {
				b.Fatal("missing recorded overlay manifest")
			}
		})
	}
}

func benchmarkDevSource(b *testing.B) string {
	b.Helper()
	root := b.TempDir()
	for name, data := range map[string]string{"server.py": "app = None\n", "pyproject.toml": alphaProject, "uv.lock": alphaLock} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	return root
}
