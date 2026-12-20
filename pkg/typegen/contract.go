package typegen

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/holon-sh/cli/internal/flong"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opencontainers/go-digest"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/registry"
)

const (
	MaxContractBytes = 16 << 20
	eventsExtension  = "io.modelcontextprotocol/events"
	toolKind         = iota
	resourceKind
	eventKind
)

// Generated clients send files, so the contract lists the tools a server shows only to clients that do
// (https://github.com/modelcontextprotocol/experimental-ext-file-uploads/blob/main/specification/draft/file-uploads.md#backward-compatibility).
var clientExtensions = map[string]any{"io.modelcontextprotocol/files": map[string]any{}}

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

var kinds = [...]struct{ name, input, output string }{
	toolKind:     {"tool", "input", "output"},
	resourceKind: {"resource", "", "contents"},
	eventKind:    {"event", "arguments", "data"},
}

func (c *Contract) lists() [len(kinds)][]Tool {
	lists := [len(kinds)][]Tool{toolKind: c.Tools}
	for _, r := range c.Resources {
		lists[resourceKind] = append(lists[resourceKind], Tool{Name: r.URI, Input: json.RawMessage(`{"type":"object"}`), Output: r.Output})
	}
	for _, e := range c.Events {
		lists[eventKind] = append(lists[eventKind], Tool{Name: e.Name, Input: e.Input, Output: e.Payload})
	}
	return lists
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
	_, err := flong.Check(slices.Concat(lists[:]...))
	return err
}

type Metadata struct {
	Identity Identity          `json:"identity"`
	Schema   *Contract         `json:"schema,omitempty"`
	Requires map[string]string `json:"requires,omitempty"`
}

func (m *Metadata) check() error {
	if m.Identity.Name == "" || m.Identity.Version == "" {
		return errors.New("identity name and version must be nonempty")
	}
	for alias, reference := range m.Requires {
		if alias == "" {
			return errors.New("dependency aliases must be nonempty")
		}
		if !protocol.ValidDigest(reference) {
			return fmt.Errorf("dependency %s requires a SHA-256 digest", alias)
		}
	}
	if m.Schema == nil {
		return nil
	}
	return m.Schema.check()
}

// Document retains the bytes a registry digest names.
type Document struct {
	*Metadata
	Data   []byte
	Digest string
}

func ParseDocument(data []byte) (*Document, error) {
	if len(data) > MaxContractBytes {
		return nil, fmt.Errorf("contract document exceeds %d bytes", MaxContractBytes)
	}
	metadata := &Metadata{}
	if err := jsonv2.Unmarshal(data, metadata, jsonv2.RejectUnknownMembers(true), jsontext.AllowInvalidUTF8(true)); err != nil {
		return nil, err
	}
	if err := metadata.check(); err != nil {
		return nil, err
	}
	return &Document{Metadata: metadata, Data: bytes.Clone(data), Digest: digest.FromBytes(data).String()}, nil
}

func NewDocument(metadata *Metadata) (*Document, error) {
	data, err := json.Marshal(metadata)
	if err != nil {
		return nil, err
	}
	return ParseDocument(data)
}

func FetchDocument(ctx context.Context, blobs registry.BlobStore, reference string) (*Document, error) {
	if !protocol.ValidDigest(reference) {
		return nil, fmt.Errorf("contract requires a SHA-256 digest: %q", reference)
	}
	desc, data, err := oras.FetchBytes(ctx, blobs, reference, oras.FetchBytesOptions{MaxBytes: MaxContractBytes})
	if err != nil {
		return nil, fmt.Errorf("contract blob %s failed verification: %w", reference, err)
	}
	if desc.Size <= 0 || desc.Digest.String() != reference {
		return nil, fmt.Errorf("contract blob %s failed verification", reference)
	}
	return ParseDocument(data)
}

type listEventsParams struct {
	mcp.ParamsBase
	Cursor string `json:"cursor,omitempty"`
}

type listEventsResult struct {
	mcp.ResultBase
	Events     []Event `json:"events"`
	NextCursor string  `json:"nextCursor,omitempty"`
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
			for _, r := range page.Resources {
				output := r.Meta["sh.holon/outputSchema"]
				if output == nil {
					output = json.RawMessage(`{}`)
				}
				contract.Resources = append(contract.Resources, Resource{URI: r.URI, Output: output})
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

func (s *Served) Document(name string) (*Document, error) {
	contract, err := listCatalog(s.Capabilities, s.pages)
	if err != nil {
		return nil, err
	}
	return NewDocument(&Metadata{Identity: Identity{Name: name, Version: unversioned}, Schema: contract})
}

func normalized(schema json.RawMessage) string {
	d := json.NewDecoder(bytes.NewReader(schema))
	d.UseNumber()
	var value any
	_ = d.Decode(&value)
	normalize(value)
	return encoded(value)
}

func normalize(value any) {
	switch value := value.(type) {
	case map[string]any:
		for key, member := range value {
			switch key {
			case "description", "title", "$comment", "examples":
				delete(value, key)
			case "required", "enum", "type":
				if items, ok := member.([]any); ok {
					slices.SortFunc(items, func(a, b any) int { return strings.Compare(encoded(a), encoded(b)) })
				}
			case "properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies":
				if named, ok := member.(map[string]any); ok {
					for _, schema := range named {
						normalize(schema)
					}
				}
			case "additionalProperties", "unevaluatedProperties", "propertyNames", "contains", "items", "prefixItems", "additionalItems", "unevaluatedItems", "not", "if", "then", "else", "contentSchema", "allOf", "anyOf", "oneOf":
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

type Finding = flong.Finding

type ListedTools map[string]bool

func (l ListedTools) Decode(page []json.RawMessage) ([]*mcp.Tool, error) {
	decoded, _, err := l.check(page)
	return decoded, err
}

func (l ListedTools) check(page []json.RawMessage) ([]*mcp.Tool, []Finding, error) {
	decoded := make([]*mcp.Tool, 0, len(page))
	var refused error
	for _, item := range page {
		var fields struct {
			mcp.Tool
			InputSchema  json.RawMessage `json:"inputSchema"`
			OutputSchema json.RawMessage `json:"outputSchema"`
		}
		if refused = json.Unmarshal(item, &fields); refused != nil {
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
	origin, entry, err := serverEntry(server.Dir)
	if err != nil || entryLanguages[filepath.Ext(entry)] == "go" {
		return nil, err
	}
	var served *Served
	err = withTooling(func(root string) (err error) {
		served, err = runServer(ctx, root, &preparedSource{origin: origin, entry: entry}, options.defaults())
		return err
	})
	if err != nil || served.Capabilities == nil || served.Capabilities.Tools == nil {
		return nil, err
	}
	return served.Check(nil)
}
