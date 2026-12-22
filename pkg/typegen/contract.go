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
	"net/url"
	"reflect"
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
		if err := validateBindingInput(tool.Input); err != nil {
			return fmt.Errorf("binding tool %q %w", name, err)
		}
	}
	return nil
}

func validateBindingInput(raw json.RawMessage) error {
	invalid := errors.New("must accept an object with required string parameters app and session")
	var root jsonschema.Schema
	if json.Unmarshal(raw, &root) != nil {
		return invalid
	}
	var index map[string]*jsonschema.Schema
	var isObject bool
	required := map[string]bool{}
	paramSchemas := map[string][]*jsonschema.Schema{}
	var walk func(*jsonschema.Schema, int, func(*jsonschema.Schema, int) bool) bool
	walk = func(s *jsonschema.Schema, depth int, visit func(*jsonschema.Schema, int) bool) bool {
		if s == nil || depth > 8 || !visit(s, depth) {
			return false
		}
		if s.Ref != "" {
			if index == nil {
				index = indexSchemas(&root)
			}
			u, err := url.Parse(s.Ref)
			if err != nil || u.Scheme != "" || u.Host != "" || u.Path != "" || u.RawQuery != "" || !walk(index["#"+u.Fragment], depth+1, visit) {
				return false
			}
		}
		for _, sub := range s.AllOf {
			if !walk(sub, depth+1, visit) {
				return false
			}
		}
		return true
	}
	clearMeta := func(s *jsonschema.Schema) jsonschema.Schema {
		rest := *s
		if s == &root {
			rest.ID = ""
		}
		rest.Schema, rest.Ref, rest.Comment, rest.Anchor = "", "", "", ""
		rest.Defs, rest.Definitions, rest.AllOf = nil, nil, nil
		rest.Title, rest.Description, rest.Default, rest.Examples = "", "", nil, nil
		rest.Deprecated, rest.ReadOnly, rest.WriteOnly = false, false, false
		return rest
	}
	ok := walk(&root, 0, func(s *jsonschema.Schema, depth int) bool {
		rest := clearMeta(s)
		if s.Type != "" || s.Types != nil {
			if s.Type != "object" && (len(s.Types) != 1 || s.Types[0] != "object") {
				return false
			}
			isObject = true
			rest.Type, rest.Types = "", nil
		}
		if s.Properties != nil {
			isObject = true
			for _, name := range []string{"app", "session"} {
				if p, exists := s.Properties[name]; exists {
					paramSchemas[name] = append(paramSchemas[name], p)
				}
			}
			rest.Properties = nil
		}
		for _, name := range s.Required {
			required[name] = true
		}
		hasBoth := s.Properties["app"] != nil && s.Properties["session"] != nil
		if s.AdditionalProperties != nil && !reflect.ValueOf(*s.AdditionalProperties).IsZero() && !hasBoth ||
			s.UnevaluatedProperties != nil && !reflect.ValueOf(*s.UnevaluatedProperties).IsZero() && depth > 0 && !hasBoth ||
			s.MinProperties != nil && (*s.MinProperties < 0 || *s.MinProperties > 2) ||
			s.MaxProperties != nil && *s.MaxProperties < 2 {
			return false
		}
		rest.Required, rest.AdditionalProperties, rest.UnevaluatedProperties, rest.MinProperties, rest.MaxProperties = nil, nil, nil, nil, nil
		return reflect.ValueOf(rest).IsZero()
	})
	if !ok || !isObject || len(required) != 2 || !required["app"] || !required["session"] {
		return invalid
	}
	for _, param := range []struct {
		name      string
		minMaxLen int
	}{{"app", 49}, {"session", 63}} {
		var isString bool
		for _, node := range paramSchemas[param.name] {
			if !walk(node, 0, func(s *jsonschema.Schema, _ int) bool {
				rest := clearMeta(s)
				if s.Type != "" || s.Types != nil {
					if s.Type != "string" && (len(s.Types) != 1 || s.Types[0] != "string") {
						return false
					}
					isString = true
					rest.Type, rest.Types = "", nil
				}
				if s.MinLength != nil && (*s.MinLength < 0 || *s.MinLength > 1) ||
					s.MaxLength != nil && *s.MaxLength < param.minMaxLen ||
					s.Pattern != "" && s.Pattern != "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" {
					return false
				}
				rest.MinLength, rest.MaxLength, rest.Pattern = nil, nil, ""
				return reflect.ValueOf(rest).IsZero()
			}) {
				return fmt.Errorf("must declare required string parameter %q", param.name)
			}
		}
		if !isString {
			return fmt.Errorf("must declare required string parameter %q", param.name)
		}
	}
	return nil
}

func indexSchemas(root *jsonschema.Schema) map[string]*jsonschema.Schema {
	esc := strings.NewReplacer("~", "~0", "/", "~1")
	index := map[string]*jsonschema.Schema{}
	var visit func(*jsonschema.Schema, string)
	visit = func(s *jsonschema.Schema, ptr string) {
		if s == nil || s != root && s.ID != "" {
			return
		}
		index[ptr] = s
		if s.Anchor != "" {
			index["#"+s.Anchor] = s
		}
		prefix := ptr + "/"
		if ptr == "#" {
			prefix = "#/"
		}
		rv := reflect.ValueOf(s).Elem()
		rt := rv.Type()
		for i := range rv.NumField() {
			f := rt.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			switch f.Name {
			case "Items", "ItemsArray":
				name = "items"
			case "DependencySchemas":
				name = "dependencies"
			}
			if name == "" || name == "-" {
				continue
			}
			switch v := rv.Field(i).Interface().(type) {
			case *jsonschema.Schema:
				visit(v, prefix+name)
			case []*jsonschema.Schema:
				for j, sub := range v {
					visit(sub, prefix+name+"/"+strconv.Itoa(j))
				}
			case map[string]*jsonschema.Schema:
				for k, sub := range v {
					visit(sub, prefix+name+"/"+esc.Replace(k))
				}
			}
		}
	}
	visit(root, "#")
	return index
}
