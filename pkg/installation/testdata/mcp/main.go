package main

import (
	"context"
	"fmt"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	server := mcp.NewServer(&mcp.Implementation{Name: "transport-fixture", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, args struct {
		Value string `json:"value"`
	},
	) (*mcp.CallToolResult, any, error) {
		return nil, map[string]any{
			"value": args.Value, "arguments": os.Args[1:], "token": os.Getenv("TOKEN"),
		}, nil
	})
	_, _ = fmt.Fprintln(os.Stderr, "fixture started")
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
