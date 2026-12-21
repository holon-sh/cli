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

const (
	schemaNull uint8 = 1 << iota
	schemaBool
	schemaObject
	schemaArray
	schemaNumber
	schemaInteger
	schemaString
	schemaAll = schemaNull | schemaBool | schemaObject | schemaArray | schemaNumber | schemaInteger | schemaString
)

var (
	schemaTypeMasks = map[string]uint8{
		"null": schemaNull, "boolean": schemaBool, "object": schemaObject, "array": schemaArray,
		"number": schemaNumber | schemaInteger, "integer": schemaInteger, "string": schemaString,
	}
	schemaMetaKeywords = map[string]bool{
		"$schema": true, "$id": true, "$anchor": true, "$defs": true, "definitions": true,
		"$comment": true, "title": true, "description": true, "examples": true, "default": true,
		"deprecated": true, "readOnly": true, "writeOnly": true,
	}
)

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
	if bind := tools[protocol.ToolBind]; len(bind.Output) != 0 {
		if err := validateBindingOutput(bind.Output); err != nil {
			return fmt.Errorf("binding tool %q %w", protocol.ToolBind, err)
		}
	}
	return nil
}

func validateBindingInput(raw json.RawMessage) error {
	var root any
	if json.Unmarshal(raw, &root) != nil {
		return errors.New("must accept an object with required string parameters app and session")
	}
	var isObject bool
	required := map[string]bool{}
	paramSchemas := map[string][]any{}
	ok := walkSchema(root, root, 0, func(obj map[string]any, depth int) bool {
		ownProps, _ := obj["properties"].(map[string]any)
		for k, v := range obj {
			if schemaMetaKeywords[k] || k == "$ref" || k == "allOf" {
				continue
			}
			switch k {
			case "type":
				if !exactSchemaType(v, "object") {
					return false
				}
				isObject = true
			case "properties":
				props, ok := v.(map[string]any)
				if !ok {
					return false
				}
				isObject = true
				for _, param := range []string{"app", "session"} {
					if p, exists := props[param]; exists {
						paramSchemas[param] = append(paramSchemas[param], p)
					}
				}
			case "required":
				items, ok := v.([]any)
				if !ok {
					return false
				}
				for _, item := range items {
					s, ok := item.(string)
					if !ok {
						return false
					}
					required[s] = true
				}
			case "additionalProperties":
				if b, isBool := v.(bool); isBool {
					if !b && (ownProps["app"] == nil || ownProps["session"] == nil) {
						return false
					}
				} else if _, isMap := v.(map[string]any); !isMap || ownProps["app"] == nil || ownProps["session"] == nil {
					return false
				}
			case "unevaluatedProperties":
				if b, isBool := v.(bool); isBool {
					if !b && depth > 0 && (ownProps["app"] == nil || ownProps["session"] == nil) {
						return false
					}
				} else if _, isMap := v.(map[string]any); !isMap || depth > 0 && (ownProps["app"] == nil || ownProps["session"] == nil) {
					return false
				}
			case "minProperties":
				if n, ok := v.(float64); !ok || n < 0 || n > 2 {
					return false
				}
			case "maxProperties":
				if n, ok := v.(float64); !ok || n < 2 {
					return false
				}
			default:
				return false
			}
		}
		return true
	})
	if !ok || !isObject || len(required) != 2 || !required["app"] || !required["session"] {
		return errors.New("must accept an object with required string parameters app and session")
	}
	for _, param := range []string{"app", "session"} {
		if !validateBindingString(root, paramSchemas[param]) {
			return fmt.Errorf("must declare required string parameter %q", param)
		}
	}
	return nil
}

func validateBindingString(root any, nodes []any) bool {
	if len(nodes) == 0 {
		return false
	}
	var isString bool
	for _, node := range nodes {
		if !walkSchema(root, node, 0, func(obj map[string]any, _ int) bool {
			for k, v := range obj {
				if schemaMetaKeywords[k] || k == "$ref" || k == "allOf" {
					continue
				}
				switch k {
				case "type":
					if !exactSchemaType(v, "string") {
						return false
					}
					isString = true
				case "minLength":
					if n, ok := v.(float64); !ok || n < 0 || n > 1 {
						return false
					}
				case "maxLength":
					if n, ok := v.(float64); !ok || n < 63 {
						return false
					}
				default:
					return false
				}
			}
			return true
		}) {
			return false
		}
	}
	return isString
}

func validateBindingOutput(raw json.RawMessage) error {
	var root any
	if json.Unmarshal(raw, &root) != nil {
		return errors.New("outputSchema must be an object")
	}
	if _, ok := root.(map[string]any); !ok {
		return errors.New("outputSchema must be an object")
	}
	rootMask, ok := schemaTypes(root, root, 0)
	if !ok || rootMask != schemaObject && rootMask != schemaAll {
		return errors.New("outputSchema must be an object")
	}
	props := map[string][]any{}
	required := map[string]bool{}
	if !walkSchema(root, root, 0, func(obj map[string]any, _ int) bool {
		if m, ok := obj["properties"].(map[string]any); ok {
			for name, schema := range m {
				props[name] = append(props[name], schema)
			}
		}
		if reqs, ok := obj["required"].([]any); ok {
			for _, item := range reqs {
				if s, ok := item.(string); ok {
					required[s] = true
				}
			}
		}
		return true
	}) {
		return errors.New("outputSchema must be an object")
	}
	for name := range required {
		if name != "env" && name != "egress" {
			return errors.New("outputSchema must declare compatible env or egress properties")
		}
	}
	if len(props) != 0 {
		envNodes, egressNodes := props["env"], props["egress"]
		if len(envNodes) == 0 && len(egressNodes) == 0 ||
			len(envNodes) != 0 && !nodesAllowType(root, envNodes, schemaObject) ||
			len(egressNodes) != 0 && !nodesAllowType(root, egressNodes, schemaArray) {
			return errors.New("outputSchema must declare compatible env or egress properties")
		}
	}
	return nil
}

func walkSchema(root, node any, depth int, visit func(map[string]any, int) bool) bool {
	if depth > 8 {
		return false
	}
	obj, ok := node.(map[string]any)
	if !ok || !visit(obj, depth) {
		return false
	}
	if ref, has := obj["$ref"]; has {
		refStr, ok := ref.(string)
		target, resolved := resolvePointer(root, refStr)
		if !ok || !resolved || !walkSchema(root, target, depth+1, visit) {
			return false
		}
	}
	if raw, has := obj["allOf"]; has {
		items, ok := raw.([]any)
		if !ok {
			return false
		}
		for _, item := range items {
			if !walkSchema(root, item, depth+1, visit) {
				return false
			}
		}
	}
	return true
}

func exactSchemaType(v any, want string) bool {
	if s, ok := v.(string); ok {
		return s == want
	}
	items, ok := v.([]any)
	return ok && len(items) == 1 && items[0] == want
}

func nodesAllowType(root any, nodes []any, want uint8) bool {
	mask := schemaAll
	for _, node := range nodes {
		m, ok := schemaTypes(root, node, 0)
		if !ok {
			return false
		}
		mask &= m
	}
	return mask&want != 0
}

func schemaTypes(root, node any, depth int) (uint8, bool) {
	if depth > 8 {
		return 0, false
	}
	if b, ok := node.(bool); ok {
		if b {
			return schemaAll, true
		}
		return 0, true
	}
	obj, ok := node.(map[string]any)
	if !ok {
		return 0, false
	}
	mask := schemaAll
	if raw, has := obj["type"]; has {
		var local uint8
		switch t := raw.(type) {
		case string:
			m, ok := schemaTypeMasks[t]
			if !ok {
				return 0, false
			}
			local = m
		case []any:
			for _, item := range t {
				s, ok := item.(string)
				m := schemaTypeMasks[s]
				if !ok || m == 0 {
					return 0, false
				}
				local |= m
			}
		default:
			return 0, false
		}
		mask &= local
	}
	if ref, has := obj["$ref"]; has {
		refStr, ok := ref.(string)
		target, resolved := resolvePointer(root, refStr)
		if !ok || !resolved {
			return 0, false
		}
		refMask, ok := schemaTypes(root, target, depth+1)
		if !ok {
			return 0, false
		}
		mask &= refMask
	}
	if items, ok := obj["allOf"].([]any); ok {
		for _, item := range items {
			m, ok := schemaTypes(root, item, depth+1)
			if !ok {
				return 0, false
			}
			mask &= m
		}
	}
	for _, kw := range []string{"anyOf", "oneOf"} {
		if items, ok := obj[kw].([]any); ok && len(items) > 0 {
			var union uint8
			for _, item := range items {
				m, ok := schemaTypes(root, item, depth+1)
				if !ok {
					return 0, false
				}
				union |= m
			}
			mask &= union
		}
	}
	return mask, true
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
