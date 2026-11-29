package installation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	bridgeproxy "github.com/holon-sh/mcp-bridge/proxy"

	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/protocol"
)

func BenchmarkLogs(b *testing.B) {
	const stamp = "2026-11-09T10:00:00.2Z"
	local := time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC).Local().Format(time.TimeOnly)
	for _, count := range []int{16, 128, 1024} {
		logs := protocol.SessionLogs{Session: "production", App: "alpha", Records: make([]protocol.LogRecord, count)}
		var expected strings.Builder
		for i := range logs.Records {
			body := fmt.Sprintf("request %04d %s", i, strings.Repeat("x", 51))
			record := protocol.LogRecord{Time: stamp, Severity: "INFO", App: "alpha", Body: body}
			fmt.Fprintf(&expected, "%s INFO alpha %s", local, body)
			if i%4 == 0 {
				record.TraceID = "445fbb58cb704039bdc7ff9a1d3ab5ae"
				fmt.Fprintf(&expected, " trace_id=%s", record.TraceID)
			}
			expected.WriteByte('\n')
			logs.Records[i] = record
		}
		b.Run(fmt.Sprintf("records=%d", count), func(b *testing.B) {
			config := logsBenchmarkConfig(b, logs)
			out, err := os.CreateTemp(b.TempDir(), "stdout")
			if err != nil {
				b.Fatal(err)
			}
			defer out.Close()
			want := expected.String()
			got := make([]byte, len(want))
			b.ReportAllocs()
			b.SetBytes(int64(len(want)))
			for b.Loop() {
				if _, err := out.Seek(0, io.SeekStart); err != nil {
					b.Fatal(err)
				}
				if err := executeCommand(b.Context(), []string{"logs", "alpha", "--env", "prod"}, out, nil, config); err != nil {
					b.Fatal(err)
				}
				if size, err := out.Seek(0, io.SeekCurrent); err != nil || size != int64(len(want)) {
					b.Fatalf("stdout offset = %d, %v; want %d", size, err, len(want))
				}
				if _, err := out.ReadAt(got, 0); err != nil {
					b.Fatal(err)
				}
				if string(got) != want {
					b.Fatal("rendered logs did not match the fixture")
				}
			}
		})
	}
}

func logsBenchmarkConfig(b *testing.B, logs protocol.SessionLogs) commandConfig {
	b.Helper()
	result, err := json.Marshal(map[string]any{"structuredContent": logs})
	if err != nil {
		b.Fatal(err)
	}
	discover := fmt.Appendf(nil, `{"supportedVersions":[%q],"capabilities":{"tools":{}}}`, bridgeproxy.CurrentVersion)
	response := func(body io.Reader) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {protocol.MIMEApplicationJSON}},
			Body:       io.NopCloser(body),
		}
	}
	client := installationtest.HTTPClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == protocol.APIPathInfo {
			return response(strings.NewReader(`{"installation":{"origin":"https://logs.example","uid":"test-installation"},"oauth":null}`)), nil
		}
		defer req.Body.Close()
		var request struct {
			ID     json.RawMessage
			Method string
		}
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			return nil, err
		}
		var payload []byte
		switch request.Method {
		case "server/discover":
			payload = discover
		case "tools/call":
			if tool := installationtest.ToolName(req); tool != protocol.ToolGetLogs {
				return nil, fmt.Errorf("unexpected tool %q", tool)
			}
			payload = result
		default:
			return nil, fmt.Errorf("unexpected MCP method %q", request.Method)
		}
		body := io.MultiReader(
			strings.NewReader(`{"jsonrpc":"2.0","id":`),
			bytes.NewReader(request.ID),
			strings.NewReader(`,"result":`),
			bytes.NewReader(payload),
			strings.NewReader("}"),
		)
		return response(body), nil
	})
	return commandConfig{Auth: ClientConfig{Origin: "https://logs.example", ConfigDir: b.TempDir(), HTTPClient: client}}
}
