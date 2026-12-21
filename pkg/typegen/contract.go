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
	"slices"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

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
var (
	clientExtensions = map[string]any{"io.modelcontextprotocol/files": map[string]any{}}
	kinds            = [...]struct{ name, input, output string }{
		toolKind:     {"tool", "input", "output"},
		resourceKind: {"resource", "", "contents"},
		eventKind:    {"event", "arguments", "data"},
	}
)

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

func listed(tools []Tool) []json.RawMessage {
	list := make([]json.RawMessage, len(tools))
	for i, tool := range tools {
		list[i], _ = json.Marshal(tool)
	}
	return list
}

type Metadata struct {
	Identity Identity          `json:"identity"`
	Schema   *Contract         `json:"schema,omitempty"`
	Requires map[string]string `json:"requires,omitempty"`
}

type Document struct {
	*Metadata
	Data   []byte
	Digest string
}

func ParseDocument(data []byte) (*Document, error) {
	if len(data) > MaxContractBytes {
		return nil, fmt.Errorf("contract document exceeds %d bytes", MaxContractBytes)
	}
	m := &Metadata{}
	if err := jsonv2.Unmarshal(data, m, jsonv2.RejectUnknownMembers(true), jsontext.AllowInvalidUTF8(true)); err != nil {
		return nil, err
	}
	if m.Identity.Name == "" || m.Identity.Version == "" {
		return nil, errors.New("identity name and version must be nonempty")
	}
	for alias, ref := range m.Requires {
		if alias == "" {
			return nil, errors.New("dependency aliases must be nonempty")
		}
		if !protocol.ValidDigest(ref) {
			return nil, fmt.Errorf("dependency %s requires a SHA-256 digest", alias)
		}
	}
	if m.Schema != nil {
		lists := m.Schema.lists()
		for i, tools := range lists {
			names := map[string]bool{}
			for _, tool := range tools {
				if names[tool.Name] {
					return nil, fmt.Errorf("%s %s is listed twice", kinds[i].name, tool.Name)
				}
				names[tool.Name] = true
				if i != toolKind && tool.Output == nil {
					return nil, fmt.Errorf("%s %s has no %s schema", kinds[i].name, tool.Name, kinds[i].output)
				}
			}
		}
		if _, err := flong.Check(listed(slices.Concat(lists[:]...))); err != nil {
			return nil, err
		}
	}
	return &Document{Metadata: m, Data: bytes.Clone(data), Digest: digest.FromBytes(data).String()}, nil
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
				contract.Resources = append(contract.Resources, Resource{URI: r.URI, Output: json.RawMessage(cmp.Or(string(r.Meta["sh.holon/outputSchema"]), "{}"))})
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
	dec := json.NewDecoder(bytes.NewReader(schema))
	dec.UseNumber()
	var value any
	_ = dec.Decode(&value)
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, member := range v {
				switch k {
				case "description", "title", "$comment", "examples":
					delete(v, k)
				case "required", "enum", "type":
					if items, ok := member.([]any); ok {
						slices.SortFunc(items, func(a, b any) int { return strings.Compare(encoded(a), encoded(b)) })
					}
				case "properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies":
					if named, ok := member.(map[string]any); ok {
						for _, s := range named {
							walk(s)
						}
					}
				case "additionalProperties", "unevaluatedProperties", "propertyNames", "contains", "items", "prefixItems", "additionalItems", "unevaluatedItems", "not", "if", "then", "else", "contentSchema", "allOf", "anyOf", "oneOf":
					walk(member)
				}
			}
		case []any:
			for _, item := range v {
				walk(item)
			}
		}
	}
	walk(value)
	return encoded(value)
}

func encoded(value any) string { data, _ := json.Marshal(value); return string(data) }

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
			change, now := "", slices.IndexFunc(lists[i], func(t Tool) bool { return t.Name == was.Name })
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

func ValidateBinding(contract *Contract) error {
	if contract == nil {
		return errors.New("binding must expose bind and unbind tools")
	}
	tools := make(map[string]Tool, len(contract.Tools))
	for _, tool := range contract.Tools {
		tools[tool.Name] = tool
	}
	for _, name := range []string{protocol.ToolBind, protocol.ToolUnbind} {
		tool, ok := tools[name]
		if !ok {
			return fmt.Errorf("binding must expose tool %q", name)
		}
		_, resolved, err := resolveSchema(tool.Input)
		if err != nil {
			return fmt.Errorf("binding tool %q has an invalid inputSchema: %w", name, err)
		}
		if resolved.Validate("orders") == nil || resolved.Validate([]any{}) == nil ||
			resolved.Validate(map[string]any{"app": "orders", "session": "production"}) != nil ||
			resolved.Validate(map[string]any{"app": "billing-api", "session": "dev-1"}) != nil {
			return fmt.Errorf("binding tool %q must accept an object with required string parameters app and session", name)
		}
		for _, missing := range []map[string]any{{}, {"app": "orders"}, {"session": "production"}} {
			if resolved.Validate(missing) == nil {
				return fmt.Errorf("binding tool %q must require string parameters app and session", name)
			}
		}
		for _, bad := range []any{1, true, nil, []any{}, map[string]any{}} {
			if resolved.Validate(map[string]any{"app": bad, "session": "production"}) == nil ||
				resolved.Validate(map[string]any{"app": "orders", "session": bad}) == nil {
				return fmt.Errorf("binding tool %q parameters app and session must accept only strings", name)
			}
		}
	}
	if bind := tools[protocol.ToolBind]; len(bind.Output) != 0 {
		schema, resolved, err := resolveSchema(bind.Output)
		if err != nil {
			return fmt.Errorf("binding tool %q has an invalid outputSchema: %w", protocol.ToolBind, err)
		}
		if resolved.Validate("x") == nil || resolved.Validate([]any{}) == nil {
			return fmt.Errorf("binding tool %q outputSchema must be an object", protocol.ToolBind)
		}
		sampleEnv := map[string]any{"DATABASE_URL": "postgres://db"}
		sampleEgress := []any{map[string]any{"host": "db.example.com", "ports": []any{5432}}}
		if len(schema.Properties) != 0 {
			envSchema, hasEnv := schema.Properties["env"]
			_, hasEgress := schema.Properties["egress"]
			if !hasEnv && !hasEgress {
				return fmt.Errorf("binding tool %q outputSchema must declare compatible env or egress properties", protocol.ToolBind)
			}
			valid := map[string]any{}
			if hasEnv {
				if envSchema != nil {
					if name, ok := strings.CutPrefix(envSchema.Ref, "#/$defs/"); ok && schema.Defs[name] != nil {
						envSchema = schema.Defs[name]
					}
					if len(envSchema.Required) > 0 {
						sampleEnv = make(map[string]any, len(envSchema.Required))
						for _, key := range envSchema.Required {
							sampleEnv[key] = "value"
						}
					}
				}
				valid["env"] = sampleEnv
			}
			if hasEgress {
				valid["egress"] = sampleEgress
			}
			if resolved.Validate(valid) != nil {
				return fmt.Errorf("binding tool %q outputSchema must declare compatible env or egress properties", protocol.ToolBind)
			}
		} else if resolved.Validate(map[string]any{"env": sampleEnv, "egress": sampleEgress}) != nil &&
			resolved.Validate(map[string]any{"env": sampleEnv}) != nil &&
			resolved.Validate(map[string]any{"egress": sampleEgress}) != nil {
			return fmt.Errorf("binding tool %q outputSchema must declare compatible env or egress properties", protocol.ToolBind)
		}
	}
	return nil
}

func resolveSchema(raw json.RawMessage) (*jsonschema.Schema, *jsonschema.Resolved, error) {
	if hasRefCycle(raw) {
		return nil, nil, errors.New("cyclic $ref")
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, nil, err
	}
	resolved, err := schema.Resolve(nil)
	return &schema, resolved, err
}

func hasRefCycle(raw json.RawMessage) bool {
	var root any
	if json.Unmarshal(raw, &root) != nil {
		return false
	}
	done := map[string]bool{}
	var sameValue func(any, map[string]bool) bool
	sameValue = func(node any, visiting map[string]bool) bool {
		switch n := node.(type) {
		case map[string]any:
			if ref, ok := n["$ref"].(string); ok && !done[ref] {
				if visiting[ref] {
					return true
				}
				if target, ok := resolvePointer(root, ref); ok {
					visiting[ref] = true
					cyclic := sameValue(target, visiting)
					delete(visiting, ref)
					if cyclic {
						return true
					}
					if len(visiting) == 0 {
						done[ref] = true
					}
				}
			}
			for _, k := range []string{"allOf", "anyOf", "oneOf", "not", "if", "then", "else"} {
				if sameValue(n[k], visiting) {
					return true
				}
			}
		case []any:
			for _, item := range n {
				if sameValue(item, visiting) {
					return true
				}
			}
		}
		return false
	}
	var walk func(any) bool
	walk = func(node any) bool {
		if sameValue(node, map[string]bool{}) {
			return true
		}
		switch n := node.(type) {
		case map[string]any:
			for k, v := range n {
				if k != "const" && k != "enum" && k != "default" && k != "examples" && walk(v) {
					return true
				}
			}
		case []any:
			for _, item := range n {
				if walk(item) {
					return true
				}
			}
		}
		return false
	}
	return walk(root)
}

func resolvePointer(root any, ref string) (any, bool) {
	if ref == "#" {
		return root, true
	}
	fragment, ok := strings.CutPrefix(ref, "#/")
	if !ok {
		return nil, false
	}
	cur := root
	for segment := range strings.SplitSeq(fragment, "/") {
		key := strings.NewReplacer("~1", "/", "~0", "~").Replace(segment)
		switch node := cur.(type) {
		case map[string]any:
			next, exists := node[key]
			if !exists {
				return nil, false
			}
			cur = next
		case []any:
			i, err := strconv.Atoi(key)
			if err != nil || i < 0 || i >= len(node) {
				return nil, false
			}
			cur = node[i]
		default:
			return nil, false
		}
	}
	return cur, true
}
