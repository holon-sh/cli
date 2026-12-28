package clientutil

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Ask returns an elicitation handler that writes a server's question to out and reads the answer from in: y or yes, or
// the text to type where the question has a field for one. Any other answer declines, and so does none. It stops asking
// when ctx ends, since the question of a server on an older protocol comes with a context of its own.
func Ask(ctx context.Context, in io.Reader, out io.Writer) func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
	var asking sync.Mutex
	lines, answers, reading := bufio.NewReader(in), make(chan string, 1), false
	return func(asked context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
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
		// A question can hold text of others, which must not hide what is asked.
		prompt = strings.Map(func(r rune) rune {
			if r != '\n' && unicode.IsControl(r) {
				return -1
			}
			return r
		}, prompt)
		if _, err := io.WriteString(out, prompt); err != nil {
			return nil, err
		}
		// Reading does not end with a context, so a question takes over the read that a canceled one left. No other read
		// starts before a question, since what a person types after an answer is for the shell.
		if !reading {
			reading = true
			go func() {
				line, _ := lines.ReadString('\n')
				answers <- strings.TrimRight(line, "\r\n")
			}()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-asked.Done():
			return nil, asked.Err()
		case answer := <-answers:
			reading = false
			if len(fields) == 1 && answer != "" {
				return &mcp.ElicitResult{Action: "accept", Content: map[string]any{field: answer}}, nil
			}
			if yes := strings.ToLower(strings.TrimSpace(answer)); len(fields) == 0 && (yes == "y" || yes == "yes") {
				return &mcp.ElicitResult{Action: "accept"}, nil
			}
			return &mcp.ElicitResult{Action: "decline"}, nil
		}
	}
}
