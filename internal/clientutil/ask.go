package clientutil

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Ask returns an elicitation handler that writes a server's question to out and reads the answer from in: y or yes, or
// the text to type where the question has a field for one. Any other answer declines, and so does none.
func Ask(in io.Reader, out io.Writer) func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
	var asking sync.Mutex
	lines := bufio.NewReader(in)
	return func(ctx context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		asking.Lock()
		defer asking.Unlock()
		form, _ := request.Params.RequestedSchema.(map[string]any)
		fields, _ := form["properties"].(map[string]any)
		field, prompt, supported := "", request.Params.Message+" [y/N] ", request.Params.URL == "" && len(fields) <= 1
		for name, schema := range fields {
			schema, _ := schema.(map[string]any)
			title, _ := schema["title"].(string)
			field, prompt = name, request.Params.Message+"\n"+cmp.Or(title, name)+": "
			supported = supported && schema["type"] == "string"
		}
		if !supported {
			return nil, fmt.Errorf("holon can answer only yes or one text, and was asked: %s", strings.TrimSpace(request.Params.Message+" "+request.Params.URL))
		}
		_, _ = fmt.Fprint(out, prompt)
		// Reading does not end with the context, which is what an interrupt cancels.
		answered := make(chan string, 1)
		go func() {
			line, _ := lines.ReadString('\n')
			answered <- strings.TrimRight(line, "\r\n")
		}()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case answer := <-answered:
			if field != "" && answer != "" {
				return &mcp.ElicitResult{Action: "accept", Content: map[string]any{field: answer}}, nil
			}
			if yes := strings.ToLower(strings.TrimSpace(answer)); field == "" && (yes == "y" || yes == "yes") {
				return &mcp.ElicitResult{Action: "accept"}, nil
			}
			return &mcp.ElicitResult{Action: "decline"}, nil
		}
	}
}
