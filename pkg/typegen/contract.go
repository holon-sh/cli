package typegen

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/holon-sh/cli/internal/flong"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Generated clients send files, so the contract lists the tools a server shows only to clients that do
// (https://github.com/modelcontextprotocol/experimental-ext-file-uploads/blob/main/specification/draft/file-uploads.md#backward-compatibility).
var clientExtensions = map[string]any{"io.modelcontextprotocol/files": map[string]any{}}

const eventsExtension = "io.modelcontextprotocol/events"

type listEventsParams struct {
	mcp.ParamsBase
	Cursor string `json:"cursor,omitempty"`
}

type listEventsResult struct {
	mcp.ResultBase
	Events     []Event `json:"events"`
	NextCursor string  `json:"nextCursor,omitempty"`
}

type Identity struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func (i Identity) String() string { return i.Name + "@" + i.Version }

type Tool struct {
	Name   string          `json:"name"`
	Input  json.RawMessage `json:"inputSchema"`
	Output json.RawMessage `json:"outputSchema,omitempty"`
}

func byName(a, b Tool) int { return cmp.Compare(a.Name, b.Name) }

type Resource struct {
	URI    string          `json:"uri"`
	Output json.RawMessage `json:"outputSchema"`
}

type Event struct {
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"inputSchema"`
	Payload json.RawMessage `json:"payloadSchema"`
}

type Contract struct {
	Tools     []Tool     `json:"tools"`
	Resources []Resource `json:"resources,omitempty"`
	Events    []Event    `json:"events,omitempty"`
}

const (
	toolKind = iota
	resourceKind
	eventKind
)

var kinds = [...]struct{ name, input, output string }{
	toolKind:     {"tool", "input", "output"},
	resourceKind: {"resource", "", "contents"},
	eventKind:    {"event", "arguments", "data"},
}

func (c *Contract) lists() [len(kinds)][]Tool {
	lists := [len(kinds)][]Tool{toolKind: c.Tools}
	for _, resource := range c.Resources {
		lists[resourceKind] = append(lists[resourceKind], Tool{Name: resource.URI, Input: json.RawMessage(`{"type":"object"}`), Output: resource.Output})
	}
	for _, event := range c.Events {
		lists[eventKind] = append(lists[eventKind], Tool{Name: event.Name, Input: event.Input, Output: event.Payload})
	}
	return lists
}

func listed(tools []Tool) []json.RawMessage {
	list := make([]json.RawMessage, len(tools))
	for i, tool := range tools {
		list[i], _ = json.Marshal(tool)
	}
	return list
}

func (c *Contract) check() error {
	lists := c.lists()
	for i, tools := range lists {
		names := map[string]bool{}
		for _, tool := range tools {
			if names[tool.Name] {
				return fmt.Errorf("%s %s is listed twice", kinds[i].name, tool.Name)
			}
			names[tool.Name] = true
			if i != toolKind && tool.Output == nil {
				return fmt.Errorf("%s %s has no %s schema", kinds[i].name, tool.Name, kinds[i].output)
			}
		}
	}
	_, err := flong.Check(listed(slices.Concat(lists[:]...)))
	return err
}

func listCatalog(capabilities *mcp.ServerCapabilities, pages func(method string) ([]json.RawMessage, error)) (*Contract, error) {
	capabilities = cmp.Or(capabilities, &mcp.ServerCapabilities{})
	_, events := capabilities.Extensions[eventsExtension]
	declared := map[string]bool{"tools/list": capabilities.Tools != nil, "resources/list": capabilities.Resources != nil, "events/list": events}
	contract := &Contract{Tools: []Tool{}}
	for _, method := range runtimecontract.CatalogMethods {
		if !declared[method] {
			continue
		}
		listed, err := pages(method)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", method, err)
		}
		for _, data := range listed {
			var page struct {
				Tools     []Tool
				Resources []struct {
					URI  string
					Meta map[string]json.RawMessage `json:"_meta"`
				}
				Events []Event
			}
			if err := json.Unmarshal(data, &page); err != nil {
				return nil, fmt.Errorf("%s: %w", method, err)
			}
			contract.Tools, contract.Events = append(contract.Tools, page.Tools...), append(contract.Events, page.Events...)
			for _, resource := range page.Resources {
				output, ok := resource.Meta["sh.holon/outputSchema"]
				if !ok {
					output = json.RawMessage(`{}`)
				}
				contract.Resources = append(contract.Resources, Resource{URI: resource.URI, Output: output})
			}
		}
	}
	slices.SortFunc(contract.Tools, byName)
	slices.SortFunc(contract.Resources, func(a, b Resource) int { return cmp.Compare(a.URI, b.URI) })
	slices.SortFunc(contract.Events, func(a, b Event) int { return cmp.Compare(a.Name, b.Name) })
	return contract, nil
}

func paged(list func(cursor string) (any, error)) ([]json.RawMessage, error) {
	var pages []json.RawMessage
	for cursor := ""; ; {
		result, err := list(cursor)
		if err != nil {
			return nil, err
		}
		page, _ := json.Marshal(result)
		var next struct{ NextCursor string }
		_ = json.Unmarshal(page, &next)
		if pages = append(pages, page); next.NextCursor == "" {
			return pages, nil
		}
		cursor = next.NextCursor
	}
}

// Document is the contract s describes, under name.
func (s *Served) Document(name string) (*Document, error) {
	contract, err := listCatalog(s.Capabilities, s.pages)
	if err != nil {
		return nil, err
	}
	return NewDocument(&Metadata{Identity: Identity{Name: name, Version: unversioned}, Schema: contract})
}

type (
	Finding     = flong.Finding
	ListedTools map[string]bool
)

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
		l[fields.Name], fields.Tool.InputSchema = true, fields.InputSchema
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
	origin, entry, err := serverEntry(server.Dir)
	source := &preparedSource{origin: origin, entry: entry}
	if err != nil || source.language() == "go" {
		return nil, err
	}
	toolingDir, cleanup, err := unpackTooling()
	if err != nil {
		return nil, err
	}
	defer cleanup()
	served, err := runServer(ctx, toolingDir, source, options.defaults())
	if err != nil || served.Capabilities == nil || served.Capabilities.Tools == nil {
		return nil, err
	}
	return served.Check(nil)
}

var (
	annotations  = []string{"description", "title", "$comment", "examples"}
	unordered    = []string{"required", "enum", "type"}
	schemaMaps   = []string{"properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies"}
	schemaValues = []string{"additionalProperties", "unevaluatedProperties", "propertyNames", "contains", "items", "prefixItems", "additionalItems", "unevaluatedItems", "not", "if", "then", "else", "contentSchema", "allOf", "anyOf", "oneOf"}
)

func normalized(schema json.RawMessage) string {
	decoder := json.NewDecoder(bytes.NewReader(schema))
	decoder.UseNumber()
	var value any
	_ = decoder.Decode(&value)
	normalize(value)
	return encoded(value)
}

func normalize(value any) {
	switch value := value.(type) {
	case map[string]any:
		for _, key := range annotations {
			delete(value, key)
		}
		for key, member := range value {
			switch {
			case slices.Contains(unordered, key):
				if items, ok := member.([]any); ok {
					slices.SortFunc(items, func(a, b any) int { return strings.Compare(encoded(a), encoded(b)) })
				}
			case slices.Contains(schemaMaps, key):
				if named, ok := member.(map[string]any); ok {
					for _, schema := range named {
						normalize(schema)
					}
				}
			case slices.Contains(schemaValues, key):
				normalize(member)
			}
		}
	case []any:
		for _, item := range value {
			normalize(item)
		}
	}
}

func encoded(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func Changes(expected, published *Metadata) []string {
	switch {
	case expected.Schema == nil:
		return []string{"no expected contract"}
	case published == nil || published.Schema == nil:
		return []string{"no published contract"}
	}
	var changes []string
	if expected.Identity != published.Identity {
		changes = append(changes, fmt.Sprintf("identity %s expected, %s published", expected.Identity, published.Identity))
	}
	lists := published.Schema.lists()
	for i, kind := range kinds {
		for _, was := range slices.SortedFunc(slices.Values(expected.Schema.lists()[i]), byName) {
			change, now := "", slices.IndexFunc(lists[i], func(tool Tool) bool { return tool.Name == was.Name })
			switch {
			case now < 0:
				change = " removed"
			case normalized(was.Input) != normalized(lists[i][now].Input):
				change = " " + kind.input + " changed"
			case normalized(was.Output) != normalized(lists[i][now].Output):
				change = " " + kind.output + " changed"
			default:
				continue
			}
			changes = append(changes, kind.name+" "+was.Name+change)
		}
	}
	return changes
}
