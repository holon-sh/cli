package typegen

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/holon-sh/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/holon-sh/cli/internal/flong"
	"github.com/holon-sh/cli/pkg/tooling"
)

type Finding = flong.Finding

type ListedTools map[string]bool

func (l ListedTools) Decode(page []json.RawMessage) ([]*mcp.Tool, error) {
	decoded, _, err := l.check(page)
	return decoded, err
}

func (l ListedTools) check(page []json.RawMessage) ([]*mcp.Tool, []Finding, error) {
	decoded := make([]*mcp.Tool, 0, len(page))
	var refused error
	for _, listed := range page {
		var fields struct {
			mcp.Tool

			InputSchema  json.RawMessage `json:"inputSchema"`
			OutputSchema json.RawMessage `json:"outputSchema"`
		}
		if refused = json.Unmarshal(listed, &fields); refused != nil {
			break
		}
		decoded = append(decoded, &fields.Tool)
		if l[fields.Name] {
			refused = fmt.Errorf("tool %s is listed twice", fields.Name)
			break
		}
		l[fields.Name] = true
		fields.Tool.InputSchema = fields.InputSchema
		if fields.OutputSchema != nil {
			fields.Tool.OutputSchema = fields.OutputSchema
		}
	}
	findings, err := flong.Check(page[:len(decoded)])
	if err := cmp.Or(err, refused); err != nil {
		return nil, nil, err
	}
	return decoded, findings, nil
}

func (s *Served) Check(rules map[string]protocol.AccessRule) ([]Finding, error) {
	pages, err := s.pages("tools/list")
	if err != nil {
		return nil, err
	}
	listed, findings := ListedTools{}, []Finding{}
	for _, data := range pages {
		var page struct{ Tools []json.RawMessage }
		if err := json.Unmarshal(data, &page); err != nil {
			return nil, fmt.Errorf("tools/list: %w", err)
		}
		_, found, err := listed.check(page.Tools)
		if err != nil {
			return nil, err
		}
		findings = append(findings, found...)
	}
	for _, name := range slices.Sorted(maps.Keys(rules)) {
		if !listed[name] {
			return nil, fmt.Errorf("access.tools[%s] names a tool the app does not list", name)
		}
	}
	return findings, nil
}

func Findings(ctx context.Context, server Path, options Options) ([]Finding, error) {
	origin, entry, language, err := serverEntry(server.Dir)
	if err != nil || language == "go" {
		return nil, err
	}
	root, err := os.MkdirTemp("", "holon-types-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	if err := tooling.Unpack(root); err != nil {
		return nil, err
	}
	served, err := runServer(ctx, root, &preparedSource{origin: origin, entry: entry, language: language}, options.defaults())
	if err != nil || served.Capabilities == nil || served.Capabilities.Tools == nil {
		return nil, err
	}
	return served.Check(nil)
}
