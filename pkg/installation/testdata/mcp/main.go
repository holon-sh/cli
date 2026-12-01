package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	server := mcp.NewServer(&mcp.Implementation{Name: "transport-fixture", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, args struct {
		Value string `json:"value"`
	},
	) (*mcp.CallToolResult, any, error) {
		return nil, map[string]any{
			"value": args.Value, "arguments": os.Args[1:], "injected": os.Getenv("INJECTED_VALUE"), "token": os.Getenv("TOKEN"),
		}, nil
	})
	_, _ = fmt.Fprintln(os.Stderr, "fixture started")
	var err error
	if len(os.Args) > 1 && os.Args[1] == "http" {
		handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true})
		hosting := &http.Server{Addr: ":3000", Handler: handler, ReadHeaderTimeout: 5 * time.Second}
		err = hosting.ListenAndServe()
	} else {
		err = server.Run(context.Background(), &mcp.StdioTransport{})
	}
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
