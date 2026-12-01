package typegen

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	flong "github.com/holon-sh/flong/go"
	"github.com/holon-sh/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Finding struct {
	Rule string `json:"rule"`
	Tool string `json:"tool"`
}

const (
	RuleUnlistedTool     = "unlisted-tool"
	RuleUndeclaredEffect = "undeclared-effect"
)

type ListedTools map[string]bool

func (l ListedTools) Decode(page []json.RawMessage) ([]*mcp.Tool, error) {
	checked, decoded := make([]flong.Tool, 0, len(page)), make([]*mcp.Tool, 0, len(page))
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
		checked = append(checked, flong.Tool{Name: fields.Name, Input: fields.InputSchema, Output: fields.OutputSchema})
		if l[fields.Name] {
			refused = fmt.Errorf("tool %s is listed twice", fields.Name)
			break
		}
		l[fields.Name] = true
		fields.Tool.InputSchema = fields.InputSchema
		if fields.OutputSchema != nil {
			fields.Tool.OutputSchema = fields.OutputSchema
		}
		decoded = append(decoded, &fields.Tool)
	}
	if err := cmp.Or(flong.CheckTools(checked), refused); err != nil {
		return nil, err
	}
	return decoded, nil
}

// Check finds the tools whose [MCP ToolAnnotations] declare neither readOnlyHint nor destructiveHint, and the tool
// rules that name a tool s does not list.
//
// [MCP ToolAnnotations]: https://modelcontextprotocol.io/specification/2026-07-28/schema#toolannotations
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
		tools, err := listed.Decode(page.Tools)
		if err != nil {
			return nil, err
		}
		for _, tool := range tools {
			if annotations := cmp.Or(tool.Annotations, &mcp.ToolAnnotations{}); !annotations.ReadOnlyHint && annotations.DestructiveHint == nil {
				findings = append(findings, Finding{RuleUndeclaredEffect, tool.Name})
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(rules)) {
		if !listed[name] {
			findings = append(findings, Finding{RuleUnlistedTool, name})
		}
	}
	return findings, nil
}
