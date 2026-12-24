package typegen

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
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
	Name        string          `json:"name"`
	Input       json.RawMessage `json:"inputSchema"`
	Output      json.RawMessage `json:"outputSchema,omitempty"`
	Annotations json.RawMessage `json:"annotations,omitempty"`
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

type externalStubExt struct{ reached *bool }

func (e externalStubExt) Validate(_ *jsonschema.ValidatorContext, _ any) {
	*e.reached = true
}

type externalStub struct {
	pointers map[string]bool
	anchors  map[string]bool
}

func isDraft2020Anchor(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		letter := ('A' <= c && c <= 'Z') || ('a' <= c && c <= 'z')
		if i == 0 {
			if !letter && c != '_' {
				return false
			}
			continue
		}
		if !letter && !('0' <= c && c <= '9') && c != '-' && c != '.' && c != '_' {
			return false
		}
	}
	return true
}

func isDraft2019Anchor(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		letter := ('A' <= c && c <= 'Z') || ('a' <= c && c <= 'z')
		if i == 0 {
			if !letter {
				return false
			}
			continue
		}
		if !letter && !('0' <= c && c <= '9') && c != '-' && c != '.' && c != ':' && c != '_' {
			return false
		}
	}
	return true
}

func allAnchorsMatch(anchors map[string]bool, match func(string) bool) bool {
	for anchor := range anchors {
		if !match(anchor) {
			return false
		}
	}
	return true
}

func parsePointerIndex(seg string) (int, bool) {
	if seg == "" || (len(seg) > 1 && seg[0] == '0') {
		return 0, false
	}
	idx, err := strconv.Atoi(seg)
	if err != nil || idx < 0 || idx > 1024 {
		return 0, false
	}
	return idx, true
}

func (s *externalStub) doc(metaURL, meta2019URL, unsupportedMetaVocabURL, extKeyword, nonce string) map[string]any {
	schemaURL := metaURL
	draft7 := false
	if len(s.anchors) > 0 {
		switch {
		case allAnchorsMatch(s.anchors, isDraft2020Anchor):
			schemaURL = metaURL
		case allAnchorsMatch(s.anchors, isDraft2019Anchor):
			schemaURL = meta2019URL
		default:
			schemaURL = "http://json-schema.org/draft-07/schema#"
			draft7 = true
		}
	}
	root := map[string]any{
		"$schema":  schemaURL,
		extKeyword: true,
	}
	if !draft7 {
		root["$vocabulary"] = map[string]any{unsupportedMetaVocabURL: true}
	}
	const (
		nodeSchema = iota
		nodeSchemaMap
		nodeOther
	)
	for _, ptr := range slices.Sorted(maps.Keys(s.pointers)) {
		rawSegs := strings.Split(ptr[1:], "/")
		segs := make([]string, len(rawSegs))
		for i, seg := range rawSegs {
			if decoded, err := url.PathUnescape(seg); err == nil {
				seg = decoded
			}
			segs[i] = strings.ReplaceAll(strings.ReplaceAll(seg, "~1", "/"), "~0", "~")
		}
		cur := root
		state := nodeSchema
		ok := true
		for i := 0; i < len(segs); i++ {
			seg := segs[i]
			if i == 0 && (seg == "$schema" || seg == "$vocabulary" || seg == extKeyword) {
				ok = false
				break
			}
			if draft7 && state == nodeSchema {
				isArrayKeyword := seg == "allOf" || seg == "anyOf" || seg == "oneOf"
				if isArrayKeyword || (seg == "items" && i+1 < len(segs)) {
					if i+1 >= len(segs) {
						ok = false
						break
					}
					idx, validIdx := parsePointerIndex(segs[i+1])
					if isArrayKeyword && !validIdx {
						ok = false
						break
					}
					if validIdx {
						var arr []any
						if existing, exists := cur[seg]; exists {
							var isArr bool
							if arr, isArr = existing.([]any); !isArr {
								ok = false
								break
							}
						}
						for len(arr) <= idx {
							arr = append(arr, map[string]any{extKeyword: true})
						}
						cur[seg] = arr
						child, isMap := arr[idx].(map[string]any)
						if !isMap {
							ok = false
							break
						}
						cur = child
						i++
						continue
					}
				}
			}
			next, exists := cur[seg]
			if !exists {
				child := map[string]any{extKeyword: true}
				cur[seg] = child
				cur = child
			} else {
				child, isMap := next.(map[string]any)
				if !isMap {
					ok = false
					break
				}
				cur = child
			}
			if draft7 {
				switch state {
				case nodeSchema:
					switch seg {
					case "definitions", "properties", "patternProperties", "dependencies":
						state = nodeSchemaMap
					case "not", "if", "then", "else", "additionalProperties", "additionalItems", "propertyNames", "contains", "items":
						state = nodeSchema
					default:
						state = nodeOther
					}
				case nodeSchemaMap:
					state = nodeSchema
				}
			}
		}
		if ok {
			cur[extKeyword] = true
		}
	}
	if len(s.anchors) > 0 {
		defsKey := "$defs"
		if draft7 {
			defsKey = "definitions"
		}
		defs, ok := root[defsKey].(map[string]any)
		if !ok {
			defs = map[string]any{}
			root[defsKey] = defs
		}
		for i, anchor := range slices.Sorted(maps.Keys(s.anchors)) {
			entry := map[string]any{extKeyword: true}
			if draft7 {
				entry["$id"] = "#" + anchor
			} else {
				entry["$anchor"] = anchor
			}
			defs["anchor-"+nonce+"-"+strconv.Itoa(i)] = entry
		}
	}
	return root
}

type stubURLLoader struct {
	metaSchemas             map[string]bool
	stubs                   map[string]*externalStub
	metaURL                 string
	meta2019URL             string
	unsupportedMetaVocabURL string
	extKeyword              string
	nonce                   string
}

func (l *stubURLLoader) Load(u string) (any, error) {
	if l.metaSchemas[u] {
		return nil, fmt.Errorf("external meta-schema %s is unavailable", u)
	}
	stub, ok := l.stubs[u]
	if !ok {
		stub = &externalStub{pointers: map[string]bool{}, anchors: map[string]bool{}}
		l.stubs[u] = stub
	}
	return stub.doc(l.metaURL, l.meta2019URL, l.unsupportedMetaVocabURL, l.extKeyword, l.nonce), nil
}

func draftVersionFromSchemaURL(s string) int {
	u, frag, _ := strings.Cut(s, "#")
	if frag != "" {
		return 0
	}
	u = strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
	switch u {
	case "json-schema.org/schema", "json-schema.org/draft/2020-12/schema":
		return 2020
	case "json-schema.org/draft/2019-09/schema":
		return 2019
	case "json-schema.org/draft-07/schema":
		return 7
	case "json-schema.org/draft-06/schema":
		return 6
	case "json-schema.org/draft-04/schema":
		return 4
	default:
		return 0
	}
}

func resolveSchemaURI(base, ref string) (string, bool) {
	baseU, err := url.Parse(base)
	if err != nil {
		return "", false
	}
	refU, err := url.Parse(ref)
	if err != nil {
		return "", false
	}
	resolved := baseU.ResolveReference(refU)
	if !refU.IsAbs() && baseU.Opaque != "" {
		resolved.Opaque = baseU.Opaque
	}
	resolved.Fragment = ""
	return resolved.String(), true
}

func appendJSONPointer(ptr, seg string) string {
	escaped := strings.ReplaceAll(strings.ReplaceAll(seg, "~", "~0"), "/", "~1")
	return ptr + "/" + escaped
}

func unescapeJSONPointer(tok string) (string, bool) {
	tilde := strings.IndexByte(tok, '~')
	if tilde == -1 {
		return tok, true
	}
	var sb strings.Builder
	for {
		sb.WriteString(tok[:tilde])
		tok = tok[tilde+1:]
		if tok == "" {
			return "", false
		}
		switch tok[0] {
		case '0':
			sb.WriteByte('~')
		case '1':
			sb.WriteByte('/')
		default:
			return "", false
		}
		tok = tok[1:]
		tilde = strings.IndexByte(tok, '~')
		if tilde == -1 {
			sb.WriteString(tok)
			break
		}
	}
	return sb.String(), true
}

func lookupJSONPointer(doc any, ptr string) (any, bool) {
	if ptr == "" {
		return doc, true
	}
	if !strings.HasPrefix(ptr, "/") {
		return nil, false
	}
	cur := doc
	for _, seg := range strings.Split(ptr[1:], "/") {
		seg, ok := unescapeJSONPointer(seg)
		if !ok {
			return nil, false
		}
		switch v := cur.(type) {
		case map[string]any:
			next, exists := v[seg]
			if !exists {
				return nil, false
			}
			cur = next
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(v) {
				return nil, false
			}
			cur = v[idx]
		default:
			return nil, false
		}
	}
	return cur, true
}

func collectMetaSchemaURLs(doc any, location string) map[string]bool {
	type resourceInfo struct {
		ptr     string
		baseURL string
		draft   int
	}
	type pendingRef struct {
		ref     string
		baseURL string
		resPtr  string
	}
	out := map[string]bool{}
	visited := map[string]bool{}
	rootRes := resourceInfo{ptr: "", baseURL: location, draft: 2020}
	resByURL := map[string]resourceInfo{location: rootRes}
	resByPtr := map[string]resourceInfo{"": rootRes}
	var pending []pendingRef

	enclosingResource := func(ptr string) resourceInfo {
		for cur := ptr; ; {
			if res, ok := resByPtr[cur]; ok {
				return res
			}
			slash := strings.LastIndexByte(cur, '/')
			if slash < 0 {
				return resByPtr[""]
			}
			cur = cur[:slash]
		}
	}

	var walk func(v any, ptr, baseURL, resPtr string, draft int)
	walk = func(v any, ptr, baseURL, resPtr string, draft int) {
		if visited[ptr] {
			return
		}
		visited[ptr] = true
		obj, ok := v.(map[string]any)
		if !ok {
			return
		}
		nodeDraft := draft
		hasSchema := false
		if s, ok := obj["$schema"].(string); ok && s != "" {
			hasSchema = true
			if raw, _, _ := strings.Cut(s, "#"); raw != "" {
				out[raw] = true
			}
			nodeDraft = draftVersionFromSchemaURL(s)
		}
		idStr := ""
		_, hasRef := obj["$ref"]
		if nodeDraft >= 2019 || nodeDraft == 0 || !hasRef {
			switch nodeDraft {
			case 4:
				idStr, _ = obj["id"].(string)
			case 0:
				if s, ok := obj["$id"].(string); ok {
					idStr = s
				} else if s, ok := obj["id"].(string); ok {
					idStr = s
				}
			default:
				idStr, _ = obj["$id"].(string)
			}
		}
		idBase, _, _ := strings.Cut(idStr, "#")
		if idBase != "" {
			if resolved, ok := resolveSchemaURI(baseURL, idBase); ok {
				baseURL = resolved
				resPtr = ptr
				if !hasSchema {
					nodeDraft = draft
				}
				info := resourceInfo{ptr: resPtr, baseURL: baseURL, draft: nodeDraft}
				resByURL[baseURL] = info
				resByPtr[resPtr] = info
				if ptr == "" {
					resByURL[location] = info
				}
			}
		} else if ptr != "" {
			nodeDraft = draft
		} else if hasSchema {
			info := resourceInfo{ptr: "", baseURL: baseURL, draft: nodeDraft}
			resByURL[baseURL] = info
			resByPtr[""] = info
		}
		for _, key := range []string{"$ref", "$dynamicRef", "$recursiveRef"} {
			if ref, ok := obj[key].(string); ok && ref != "" {
				pending = append(pending, pendingRef{ref: ref, baseURL: baseURL, resPtr: resPtr})
			}
		}
		for k, member := range obj {
			switch k {
			case "properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies":
				if named, ok := member.(map[string]any); ok {
					parentPtr := appendJSONPointer(ptr, k)
					for name, child := range named {
						walk(child, appendJSONPointer(parentPtr, name), baseURL, resPtr, nodeDraft)
					}
				}
			case "additionalProperties", "unevaluatedProperties", "propertyNames", "contains", "additionalItems", "unevaluatedItems", "not", "if", "then", "else", "contentSchema":
				walk(member, appendJSONPointer(ptr, k), baseURL, resPtr, nodeDraft)
			case "items":
				parentPtr := appendJSONPointer(ptr, k)
				if items, ok := member.([]any); ok {
					for i, item := range items {
						walk(item, appendJSONPointer(parentPtr, strconv.Itoa(i)), baseURL, resPtr, nodeDraft)
					}
				} else {
					walk(member, parentPtr, baseURL, resPtr, nodeDraft)
				}
			case "allOf", "anyOf", "oneOf", "prefixItems":
				if items, ok := member.([]any); ok {
					parentPtr := appendJSONPointer(ptr, k)
					for i, item := range items {
						walk(item, appendJSONPointer(parentPtr, strconv.Itoa(i)), baseURL, resPtr, nodeDraft)
					}
				}
			}
		}
	}

	walk(doc, "", location, "", 2020)
	for {
		before := len(visited)
		for _, p := range pending {
			refBase, rawFrag, _ := strings.Cut(p.ref, "#")
			frag, err := url.PathUnescape(rawFrag)
			if err != nil || (frag != "" && !strings.HasPrefix(frag, "/")) {
				continue
			}
			targetResPtr := p.resPtr
			if refBase != "" {
				resolved, ok := resolveSchemaURI(p.baseURL, refBase)
				if !ok {
					continue
				}
				res, ok := resByURL[resolved]
				if !ok {
					continue
				}
				targetResPtr = res.ptr
			}
			targetPtr := targetResPtr + frag
			if visited[targetPtr] {
				continue
			}
			target, ok := lookupJSONPointer(doc, targetPtr)
			if !ok {
				continue
			}
			enclosing := enclosingResource(targetPtr)
			walk(target, targetPtr, enclosing.baseURL, enclosing.ptr, enclosing.draft)
		}
		if len(visited) == before {
			break
		}
	}
	return out
}

func validateBindingInput(raw json.RawMessage) error {
	invalid := errors.New("must accept an empty object")
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return invalid
	}
	nonce := rand.Text()
	location := "https://binding.holon.invalid/" + nonce + "/schema.json"
	metaURL := "https://meta.holon.invalid/" + nonce + "/schema.json"
	meta2019URL := "https://meta.holon.invalid/" + nonce + "/schema-2019.json"
	vocabURL := "https://meta.holon.invalid/" + nonce + "/vocab"
	unsupportedMetaVocabURL := "https://meta.holon.invalid/" + nonce + "/unsupported-metaschema"
	extKeyword := "x-holon-external-" + nonce

	var failed error
	var reachedExternal bool
	newCompiler := func(loader jsonschema.URLLoader) *jsonschema.Compiler {
		compiler := jsonschema.NewCompiler()
		compiler.UseLoader(loader)
		// https://json-schema.org/draft/2020-12/json-schema-core#section-6.4
		compiler.UseRegexpEngine(func(pattern string) (jsonschema.Regexp, error) {
			re, err := regexp2.Compile(pattern, regexp2.ECMAScript|regexp2.Unicode)
			if err != nil {
				return nil, err
			}
			re.MatchTimeout = time.Second
			return ecmaPattern{re, &failed}, nil
		})
		return compiler
	}
	compile := func(loader jsonschema.URLLoader, registerStubMeta bool) (*jsonschema.Schema, error) {
		compiler := newCompiler(loader)
		if registerStubMeta {
			compiler.RegisterVocabulary(&jsonschema.Vocabulary{
				URL: vocabURL,
				Compile: func(_ *jsonschema.CompilerContext, obj map[string]any) (jsonschema.SchemaExt, error) {
					if _, ok := obj[extKeyword]; !ok {
						return nil, nil
					}
					return externalStubExt{reached: &reachedExternal}, nil
				},
			})
			metaDoc := map[string]any{
				"$schema": "https://json-schema.org/draft/2020-12/schema",
				"$id":     metaURL,
				"$vocabulary": map[string]any{
					"https://json-schema.org/draft/2020-12/vocab/core": true,
					vocabURL: true,
				},
				"$dynamicAnchor": "meta",
				"allOf": []any{
					map[string]any{"$ref": "https://json-schema.org/draft/2020-12/meta/core"},
				},
			}
			if err := compiler.AddResource(metaURL, metaDoc); err != nil {
				return nil, err
			}
			meta2019Doc := map[string]any{
				"$schema": "https://json-schema.org/draft/2019-09/schema",
				"$id":     meta2019URL,
				"$vocabulary": map[string]any{
					"https://json-schema.org/draft/2019-09/vocab/core": true,
					vocabURL: true,
				},
				"$recursiveAnchor": true,
				"allOf": []any{
					map[string]any{"$ref": "https://json-schema.org/draft/2019-09/meta/core"},
				},
			}
			if err := compiler.AddResource(meta2019URL, meta2019Doc); err != nil {
				return nil, err
			}
		}
		if err := compiler.AddResource(location, doc); err != nil {
			return nil, err
		}
		return compiler.Compile(location)
	}

	schema, err := compile(jsonschema.SchemeURLLoader{}, false)
	var external *jsonschema.LoadURLError
	if errors.As(err, &external) {
		loader := &stubURLLoader{
			metaSchemas:             collectMetaSchemaURLs(doc, location),
			stubs:                   map[string]*externalStub{},
			metaURL:                 metaURL,
			meta2019URL:             meta2019URL,
			unsupportedMetaVocabURL: unsupportedMetaVocabURL,
			extKeyword:              extKeyword,
			nonce:                   nonce,
		}
		for range max(64, len(raw)) {
			schema, err = compile(loader, true)
			if err == nil {
				break
			}
			var ptrErr *jsonschema.JSONPointerNotFoundError
			if errors.As(err, &ptrErr) {
				baseURL, frag, hasFrag := strings.Cut(ptrErr.URL, "#")
				if stub, ok := loader.stubs[baseURL]; ok && hasFrag && strings.HasPrefix(frag, "/") && !stub.pointers[frag] {
					stub.pointers[frag] = true
					continue
				}
			}
			var anchorErr *jsonschema.AnchorNotFoundError
			if errors.As(err, &anchorErr) {
				baseURL, anchor, hasFrag := strings.Cut(anchorErr.Reference, "#")
				if stub, ok := loader.stubs[baseURL]; ok && hasFrag && anchor != "" && !stub.anchors[anchor] {
					stub.anchors[anchor] = true
					continue
				}
			}
			break
		}
	}
	if err != nil {
		return invalid
	}
	for accepted, samples := range bindingSamples {
		for _, sample := range samples {
			reachedExternal = false
			valid := schema.Validate(sample) == nil
			if failed != nil {
				return fmt.Errorf("has a pattern that cannot be checked: %w", failed)
			}
			if reachedExternal || valid != accepted {
				return invalid
			}
		}
	}
	return nil
}
