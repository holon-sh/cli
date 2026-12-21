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

func deepCloneJSON(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, val := range v {
			out[k] = deepCloneJSON(val)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = deepCloneJSON(item)
		}
		return out
	default:
		return v
	}
}

func defLocation(path string) (section, name string, ok bool) {
	for _, prefix := range []string{"/$defs/", "/definitions/"} {
		if rest, found := strings.CutPrefix(path, prefix); found && !strings.Contains(rest, "/") {
			decoded := strings.ReplaceAll(strings.ReplaceAll(rest, "~1", "/"), "~0", "~")
			return strings.Trim(prefix, "/"), decoded, true
		}
	}
	return "", "", false
}

func relaxOutputSchema(raw json.RawMessage) json.RawMessage {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return raw
	}
	rootMap, _ := value.(map[string]any)
	frozen := map[string]bool{}
	positiveRefs := map[string]bool{}
	sensitiveRefs := map[string]bool{}
	freezeAllDefs := false

	var scan func(v any, path string, sensitive bool, seen map[string]bool)
	scan = func(v any, path string, sensitive bool, seen map[string]bool) {
		key := path
		if sensitive {
			key = "s:" + path
		}
		if seen[key] {
			return
		}
		seen[key] = true
		if sensitive {
			frozen[path] = true
		}
		switch v := v.(type) {
		case map[string]any:
			if ref, ok := v["$ref"].(string); ok {
				if target, targetPath, ok := resolvePointer(value, ref); ok {
					if sensitive {
						sensitiveRefs[targetPath] = true
					} else {
						positiveRefs[targetPath] = true
					}
					scan(target, targetPath, sensitive, seen)
				}
			}
			if sensitive {
				if _, ok := v["$dynamicRef"].(string); ok {
					freezeAllDefs = true
				}
			}
			_, hasMaxContains := v["maxContains"]
			for k, member := range v {
				childPath := path + "/" + escapePointer(k)
				switch k {
				case "properties", "patternProperties", "dependentSchemas", "dependencies":
					if named, ok := member.(map[string]any); ok {
						for name, s := range named {
							scan(s, childPath+"/"+escapePointer(name), sensitive, seen)
						}
					}
				case "$defs", "definitions":
					if sensitive {
						if named, ok := member.(map[string]any); ok {
							for name, s := range named {
								scan(s, childPath+"/"+escapePointer(name), true, seen)
							}
						}
					}
				case "oneOf", "not", "if":
					scan(member, childPath, true, seen)
				case "contains":
					scan(member, childPath, sensitive || hasMaxContains, seen)
				case "additionalProperties", "unevaluatedProperties", "propertyNames", "items", "prefixItems", "additionalItems", "unevaluatedItems", "then", "else", "contentSchema", "allOf", "anyOf":
					scan(member, childPath, sensitive, seen)
				}
			}
		case []any:
			for i, item := range v {
				scan(item, path+"/"+strconv.Itoa(i), sensitive, seen)
			}
		}
	}
	scan(value, "", false, map[string]bool{})

	// For definitions referenced by both positive and match-sensitive positions, clone a strict copy
	// and redirect sensitive references (and transitive references inside strict copies) to it.
	strictCopies := map[string]string{}
	var ensureStrictCopy func(targetPath string) (string, bool)
	var rewriteStrictRefs func(v any)
	ensureStrictCopy = func(targetPath string) (string, bool) {
		if existing, ok := strictCopies[targetPath]; ok {
			return existing, true
		}
		if rootMap == nil || !positiveRefs[targetPath] {
			return "", false
		}
		section, name, ok := defLocation(targetPath)
		if !ok {
			return "", false
		}
		defs, ok := rootMap[section].(map[string]any)
		if !ok {
			return "", false
		}
		orig, exists := defs[name]
		if !exists {
			return "", false
		}
		strictName := name + "__strict"
		for n := 2; ; n++ {
			if _, taken := defs[strictName]; !taken {
				break
			}
			strictName = fmt.Sprintf("%s__strict%d", name, n)
		}
		strictPath := "/" + section + "/" + escapePointer(strictName)
		strictCopies[targetPath] = strictPath
		cloned := deepCloneJSON(orig)
		defs[strictName] = cloned
		frozen[strictPath] = true
		delete(frozen, targetPath)
		for p := range frozen {
			if strings.HasPrefix(p, targetPath+"/") {
				delete(frozen, p)
			}
		}
		rewriteStrictRefs(cloned)
		return strictPath, true
	}
	rewriteStrictRefs = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			if ref, ok := v["$ref"].(string); ok {
				if _, targetPath, ok := resolvePointer(value, ref); ok {
					if strictPath, cloned := ensureStrictCopy(targetPath); cloned {
						v["$ref"] = "#" + strictPath
					}
				}
			}
			for _, member := range v {
				rewriteStrictRefs(member)
			}
		case []any:
			for _, item := range v {
				rewriteStrictRefs(item)
			}
		}
	}

	// Redirect $refs inside match-sensitive subtrees to strict copies when shared with positive positions.
	var redirectSensitive func(v any, path string, sensitive bool)
	redirectSensitive = func(v any, path string, sensitive bool) {
		switch v := v.(type) {
		case map[string]any:
			if sensitive {
				if ref, ok := v["$ref"].(string); ok {
					if _, targetPath, ok := resolvePointer(value, ref); ok {
						if strictPath, cloned := ensureStrictCopy(targetPath); cloned {
							v["$ref"] = "#" + strictPath
						}
					}
				}
			}
			_, hasMaxContains := v["maxContains"]
			for k, member := range v {
				childPath := path + "/" + escapePointer(k)
				switch k {
				case "properties", "patternProperties", "dependentSchemas", "dependencies", "$defs", "definitions":
					if named, ok := member.(map[string]any); ok {
						for name, s := range named {
							child := childPath + "/" + escapePointer(name)
							if k == "$defs" || k == "definitions" {
								if !sensitive && !frozen[child] {
									continue
								}
							}
							redirectSensitive(s, child, sensitive || frozen[child])
						}
					}
				case "oneOf", "not", "if":
					redirectSensitive(member, childPath, true)
				case "contains":
					redirectSensitive(member, childPath, sensitive || hasMaxContains)
				case "additionalProperties", "unevaluatedProperties", "propertyNames", "items", "prefixItems", "additionalItems", "unevaluatedItems", "then", "else", "contentSchema", "allOf", "anyOf":
					redirectSensitive(member, childPath, sensitive)
				}
			}
		case []any:
			for i, item := range v {
				redirectSensitive(item, path+"/"+strconv.Itoa(i), sensitive)
			}
		}
	}
	if !freezeAllDefs {
		for targetPath := range sensitiveRefs {
			if positiveRefs[targetPath] {
				redirectSensitive(value, "", false)
				break
			}
		}
	}

	var relax func(v any, path string)
	relax = func(v any, path string) {
		if frozen[path] {
			return
		}
		switch v := v.(type) {
		case map[string]any:
			if ap, ok := v["additionalProperties"].(bool); ok && !ap {
				delete(v, "additionalProperties")
			}
			if _, ok := v["format"].(string); ok {
				delete(v, "format")
			}
			_, hasMaxContains := v["maxContains"]
			for k, member := range v {
				childPath := path + "/" + escapePointer(k)
				switch k {
				case "$defs", "definitions":
					if freezeAllDefs {
						continue
					}
					if named, ok := member.(map[string]any); ok {
						for name, s := range named {
							relax(s, childPath+"/"+escapePointer(name))
						}
					}
				case "properties", "patternProperties", "dependentSchemas", "dependencies":
					if named, ok := member.(map[string]any); ok {
						for name, s := range named {
							relax(s, childPath+"/"+escapePointer(name))
						}
					}
				case "contains":
					if !hasMaxContains {
						relax(member, childPath)
					}
				case "additionalProperties", "unevaluatedProperties", "propertyNames", "items", "prefixItems", "additionalItems", "unevaluatedItems", "then", "else", "contentSchema", "allOf", "anyOf":
					relax(member, childPath)
				}
			}
		case []any:
			for i, item := range v {
				relax(item, path+"/"+strconv.Itoa(i))
			}
		}
	}
	relax(value, "")
	relaxed, err := json.Marshal(value)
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
