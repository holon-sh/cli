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
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/dlclark/regexp2"
	"github.com/holon-sh/cli/internal/flong"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opencontainers/go-digest"
	"github.com/santhosh-tekuri/jsonschema/v6"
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

var bindingSamples = map[bool][]any{
	true:  {map[string]any{}},
	false: {nil, true, json.Number("1"), "x", []any{}},
}

type ecmaPattern struct {
	*regexp2.Regexp
	failed *error
}

func (p ecmaPattern) MatchString(s string) bool {
	matched, err := p.Regexp.MatchString(s)
	if err != nil {
		*p.failed = err
	}
	return matched
}

func validateBindingInput(raw json.RawMessage) error {
	invalid := errors.New("must accept an empty object")
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return invalid
	}
	const location = "https://holon.invalid/binding.json"
	var failed error
	compile := func(target any, extra map[string]any) (*jsonschema.Schema, error) {
		compiler := jsonschema.NewCompiler()
		compiler.UseLoader(jsonschema.SchemeURLLoader{})
		// https://json-schema.org/draft/2020-12/json-schema-core#section-6.4
		compiler.UseRegexpEngine(func(pattern string) (jsonschema.Regexp, error) {
			re, err := regexp2.Compile(pattern, regexp2.ECMAScript|regexp2.Unicode)
			if err != nil {
				return nil, err
			}
			re.MatchTimeout = time.Second
			return ecmaPattern{re, &failed}, nil
		})
		if err := compiler.AddResource(location, target); err != nil {
			return nil, err
		}
		for resURL, res := range extra {
			if err := compiler.AddResource(resURL, res); err != nil {
				return nil, err
			}
		}
		return compiler.Compile(location)
	}
	schema, err := compile(doc, nil)
	var external *jsonschema.LoadURLError
	if root, ok := doc.(map[string]any); ok && errors.As(err, &external) {
		pruneExternalProperties(root, location, func(target any, extra map[string]any) error {
			_, err := compile(target, extra)
			return err
		})
		schema, err = compile(doc, nil)
	}
	if err != nil {
		return invalid
	}
	for accepted, samples := range bindingSamples {
		for _, sample := range samples {
			valid := schema.Validate(sample) == nil
			if failed != nil {
				return fmt.Errorf("has a pattern that cannot be checked: %w", failed)
			}
			if valid != accepted {
				return invalid
			}
		}
	}
	return nil
}

var schemaMetaKeys = []string{"$schema", "$id", "id", "$defs", "definitions", "$vocabulary"}

func isDraft04(schema any) bool {
	s, ok := schema.(string)
	return ok && strings.Contains(s, "draft-04")
}

func schemaResourceID(node map[string]any, draft04 bool) string {
	key := "$id"
	if draft04 {
		key = "id"
	}
	if id, ok := node[key].(string); ok && id != "" {
		return id
	}
	return ""
}

func resolveResourceBase(base *url.URL, node map[string]any, draft04 bool) (*url.URL, bool) {
	id := schemaResourceID(node, draft04)
	if id == "" || strings.HasPrefix(id, "#") {
		return base, false
	}
	parsed, err := url.Parse(id)
	if err != nil {
		return base, false
	}
	resolved := base.ResolveReference(parsed)
	resolved.Fragment = ""
	return resolved, true
}

func forEachSchemaChild(node map[string]any, fn func(any)) {
	for k, member := range node {
		switch k {
		case "properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies":
			if named, ok := member.(map[string]any); ok {
				for _, s := range named {
					fn(s)
				}
			}
		case "additionalProperties", "unevaluatedProperties", "propertyNames", "contains", "items", "prefixItems", "additionalItems", "unevaluatedItems", "not", "if", "then", "else", "contentSchema", "allOf", "anyOf", "oneOf":
			switch v := member.(type) {
			case map[string]any:
				fn(v)
			case []any:
				for _, item := range v {
					fn(item)
				}
			}
		}
	}
}

func collectEmbeddedResources(root map[string]any, base *url.URL, skip map[string]bool) map[string]any {
	resources := map[string]any{}
	rootDraft04 := isDraft04(root["$schema"])
	rootBase, _ := resolveResourceBase(base, root, rootDraft04)
	rootURL := rootBase.String()
	var walk func(v any, cur *url.URL, curSchema any)
	walk = func(v any, cur *url.URL, curSchema any) {
		m, ok := v.(map[string]any)
		if !ok {
			return
		}
		if s, has := m["$schema"]; has {
			curSchema = s
		}
		next, changed := resolveResourceBase(cur, m, isDraft04(curSchema))
		if changed && next.String() != rootURL && !skip[next.String()] {
			if _, exists := resources[next.String()]; !exists {
				cp := maps.Clone(m)
				if _, has := cp["$schema"]; !has && curSchema != nil {
					cp["$schema"] = curSchema
				}
				if _, has := cp["$vocabulary"]; !has {
					if rv, ok := root["$vocabulary"]; ok {
						cp["$vocabulary"] = rv
					}
				}
				resources[next.String()] = cp
			}
		}
		forEachSchemaChild(m, func(child any) { walk(child, next, curSchema) })
	}
	walk(root, base, root["$schema"])
	return resources
}

func collectResourceURLs(v any, base *url.URL, curSchema any, out map[string]bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	if s, has := m["$schema"]; has {
		curSchema = s
	}
	next, changed := resolveResourceBase(base, m, isDraft04(curSchema))
	if changed {
		out[next.String()] = true
	}
	forEachSchemaChild(m, func(child any) { collectResourceURLs(child, next, curSchema, out) })
}

func buildPropertyProbe(resources []map[string]any, name string, prop any) map[string]any {
	cur := map[string]any{"properties": map[string]any{name: prop}}
	last := resources[len(resources)-1]
	for _, key := range schemaMetaKeys {
		if v, exists := last[key]; exists {
			cur[key] = v
		}
	}
	for i := len(resources) - 2; i >= 0; i-- {
		outer := map[string]any{"allOf": []any{cur}}
		for _, key := range schemaMetaKeys {
			if v, exists := resources[i][key]; exists {
				outer[key] = v
			}
		}
		cur = outer
	}
	return cur
}

func pruneExternalProperties(root map[string]any, location string, compile func(any, map[string]any) error) {
	dynamic := hasSchemaKeyword(root, "$dynamicRef", "$recursiveRef")
	base, _ := url.Parse(location)
	var walk func(v any, resources []map[string]any, curBase *url.URL, curSchema any)
	walk = func(v any, resources []map[string]any, curBase *url.URL, curSchema any) {
		m, ok := v.(map[string]any)
		if !ok {
			return
		}
		if s, has := m["$schema"]; has {
			curSchema = s
		}
		draft04 := isDraft04(curSchema)
		nextBase := curBase
		nextResources := resources
		if len(resources) == 0 {
			nextBase, _ = resolveResourceBase(curBase, m, draft04)
			nextResources = []map[string]any{m}
		} else if schemaResourceID(m, draft04) != "" {
			nextBase, _ = resolveResourceBase(curBase, m, draft04)
			nextResources = append(slices.Clone(resources), m)
		}
		forEachSchemaChild(m, func(child any) { walk(child, nextResources, nextBase, curSchema) })
		properties, ok := m["properties"].(map[string]any)
		if !ok {
			return
		}
		maps.DeleteFunc(properties, func(name string, prop any) bool {
			if dynamic && hasSchemaKeyword(prop, "$dynamicAnchor", "$recursiveAnchor") {
				return false
			}
			probe := buildPropertyProbe(nextResources, name, prop)
			skip := map[string]bool{}
			collectResourceURLs(probe, base, root["$schema"], skip)
			extra := collectEmbeddedResources(root, base, skip)
			var propExternal *jsonschema.LoadURLError
			return errors.As(compile(probe, extra), &propExternal)
		})
	}
	walk(root, nil, base, root["$schema"])
}

func hasSchemaKeyword(v any, names ...string) bool {
	switch v := v.(type) {
	case map[string]any:
		for k, member := range v {
			if slices.Contains(names, k) {
				if k == "$recursiveAnchor" {
					if _, ok := member.(bool); ok {
						return true
					}
				} else if _, ok := member.(string); ok {
					return true
				}
			}
			switch k {
			case "properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies":
				if named, ok := member.(map[string]any); ok {
					for _, s := range named {
						if hasSchemaKeyword(s, names...) {
							return true
						}
					}
				}
			case "additionalProperties", "unevaluatedProperties", "propertyNames", "contains", "items", "prefixItems", "additionalItems", "unevaluatedItems", "not", "if", "then", "else", "contentSchema", "allOf", "anyOf", "oneOf":
				if hasSchemaKeyword(member, names...) {
					return true
				}
			}
		}
	case []any:
		return slices.ContainsFunc(v, func(item any) bool { return hasSchemaKeyword(item, names...) })
	}
	return false
}
