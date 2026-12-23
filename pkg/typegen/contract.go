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
	"strconv"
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

func tolerantOutputs(tools []Tool) []Tool {
	out := make([]Tool, len(tools))
	for i, tool := range tools {
		out[i] = tool
		if len(tool.Output) > 0 {
			out[i].Output = relaxOutputSchema(tool.Output)
		}
	}
	return out
}

func escapePointer(token string) string {
	return strings.ReplaceAll(strings.ReplaceAll(token, "~", "~0"), "/", "~1")
}

func resolvePointer(root any, ref string) (any, string, bool) {
	if ref == "#" {
		return root, "", true
	}
	if !strings.HasPrefix(ref, "#/") {
		return nil, "", false
	}
	curr := root
	var canonical strings.Builder
	for part := range strings.SplitSeq(ref[2:], "/") {
		if unescaped, err := url.PathUnescape(part); err == nil {
			part = unescaped
		}
		token := strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		switch node := curr.(type) {
		case map[string]any:
			next, ok := node[token]
			if !ok {
				return nil, "", false
			}
			curr = next
		case []any:
			idx, err := strconv.Atoi(token)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil, "", false
			}
			curr = node[idx]
		default:
			return nil, "", false
		}
		canonical.WriteByte('/')
		canonical.WriteString(escapePointer(token))
	}
	return curr, canonical.String(), true
}

func strictDefName(path string, used map[string]bool) string {
	base := strings.TrimPrefix(path, "/")
	if base == "" {
		base = "root"
	} else {
		for _, prefix := range []string{"$defs/", "definitions/"} {
			if rest, ok := strings.CutPrefix(base, prefix); ok {
				base = rest
				break
			}
		}
		base = strings.NewReplacer("/", "_", "~1", "_", "~0", "_").Replace(base)
	}
	candidate := base + "__strict"
	for n := 2; used[candidate]; n++ {
		candidate = fmt.Sprintf("%s__strict%d", base, n)
	}
	used[candidate] = true
	return candidate
}

func hasDynamicRef(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		if _, ok := v["$dynamicRef"].(string); ok {
			return true
		}
		for _, member := range v {
			if hasDynamicRef(member) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, hasDynamicRef)
	}
	return false
}

func relaxOutputSchema(raw json.RawMessage) json.RawMessage {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var orig any
	if err := dec.Decode(&orig); err != nil {
		return raw
	}
	origRoot, ok := orig.(map[string]any)
	if !ok || hasDynamicRef(orig) {
		return raw
	}

	defSection := "$defs"
	if _, hasDefs := origRoot["$defs"]; !hasDefs {
		if _, hasLegacy := origRoot["definitions"]; hasLegacy {
			defSection = "definitions"
		}
	}
	usedDefs := map[string]bool{}
	if existing, ok := origRoot[defSection].(map[string]any); ok {
		for name := range existing {
			usedDefs[name] = true
		}
	}

	strictRefs := map[string]string{}
	strictBodies := map[string]any{}

	var transform func(v any, strict, root bool) any
	ensureStrict := func(target any, targetPath string) string {
		if existing, ok := strictRefs[targetPath]; ok {
			return existing
		}
		name := strictDefName(targetPath, usedDefs)
		ref := "#/" + defSection + "/" + url.PathEscape(escapePointer(name))
		strictRefs[targetPath] = ref
		strictBodies[name] = transform(target, true, false)
		return ref
	}

	transform = func(v any, strict, root bool) any {
		switch v := v.(type) {
		case map[string]any:
			if !root {
				if _, hasID := v["$id"].(string); hasID {
					return v
				}
			}
			out := make(map[string]any, len(v))
			_, hasMaxContains := v["maxContains"]
			for _, k := range slices.Sorted(maps.Keys(v)) {
				member := v[k]
				if strict {
					if k == "$ref" {
						if ref, ok := member.(string); ok {
							if target, targetPath, ok := resolvePointer(orig, ref); ok {
								out[k] = ensureStrict(target, targetPath)
								continue
							}
						}
					}
				} else {
					if k == "additionalProperties" {
						if ap, ok := member.(bool); ok && !ap {
							continue
						}
					}
					if k == "format" {
						if _, ok := member.(string); ok {
							continue
						}
					}
				}
				switch k {
				case "properties", "patternProperties", "dependentSchemas", "dependencies", "$defs", "definitions":
					if named, ok := member.(map[string]any); ok {
						sub := make(map[string]any, len(named))
						for _, name := range slices.Sorted(maps.Keys(named)) {
							sub[name] = transform(named[name], strict, false)
						}
						out[k] = sub
					} else {
						out[k] = member
					}
				case "oneOf", "not", "if":
					out[k] = transform(member, true, false)
				case "contains":
					out[k] = transform(member, strict || hasMaxContains, false)
				case "additionalProperties", "unevaluatedProperties", "propertyNames", "items", "prefixItems", "additionalItems", "unevaluatedItems", "then", "else", "contentSchema", "allOf", "anyOf":
					out[k] = transform(member, strict, false)
				default:
					out[k] = member
				}
			}
			return out
		case []any:
			out := make([]any, len(v))
			for i, item := range v {
				out[i] = transform(item, strict, false)
			}
			return out
		default:
			return v
		}
	}

	result := transform(orig, false, true)
	if len(strictBodies) > 0 {
		outRoot := result.(map[string]any)
		defs, ok := outRoot[defSection].(map[string]any)
		if !ok {
			defs = make(map[string]any, len(strictBodies))
			outRoot[defSection] = defs
		}
		for _, name := range slices.Sorted(maps.Keys(strictBodies)) {
			defs[name] = strictBodies[name]
		}
	}
	relaxed, err := json.Marshal(result)
	if err != nil {
		return raw
	}
	return relaxed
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

// bindingSamples are calls a provider must accept, at the longest app and session names Holon allows, then calls it must refuse.
var bindingSamples = map[bool][]any{
	true: {
		map[string]any{"app": "a", "session": "production"},
		map[string]any{"app": "0-a", "session": "0"},
		map[string]any{"app": strings.Repeat("a", 49), "session": strings.Repeat("a", 63)},
	},
	false: {
		nil,
		map[string]any{"app": "a"},
		map[string]any{"session": "a"},
		map[string]any{"app": json.Number("1"), "session": "a"},
		map[string]any{"app": "a", "session": json.Number("1")},
	},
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
	invalid := errors.New("must accept an object with required string parameters app and session")
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return invalid
	}
	var failed error
	compile := func() (*jsonschema.Schema, error) {
		const location = "https://holon.invalid/binding.json"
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
		if err := compiler.AddResource(location, doc); err != nil {
			return nil, err
		}
		return compiler.Compile(location)
	}
	schema, err := compile()
	var external *jsonschema.LoadURLError
	if root, ok := doc.(map[string]any); ok && errors.As(err, &external) {
		if properties, ok := root["properties"].(map[string]any); ok {
			maps.DeleteFunc(properties, func(name string, _ any) bool { return name != "app" && name != "session" })
			schema, err = compile()
		}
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
