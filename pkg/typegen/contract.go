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
	"math/big"
	"net/url"
	"reflect"
	"slices"
	"strings"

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
	tasksExtension   = "io.modelcontextprotocol/tasks"
	toolKind         = iota
	resourceKind
	eventKind
)

// Generated clients send files, wait for tasks and have a person answer, so the contract lists the tools as a server shows them to clients that do
// (https://github.com/modelcontextprotocol/experimental-ext-file-uploads/blob/main/specification/draft/file-uploads.md#backward-compatibility).
var (
	callCapabilities   = &mcp.ClientCapabilities{Extensions: map[string]any{"io.modelcontextprotocol/files": map[string]any{}}}
	clientCapabilities = &mcp.ClientCapabilities{
		Elicitation: &mcp.ElicitationCapabilities{Form: &mcp.FormElicitationCapabilities{}, URL: &mcp.URLElicitationCapabilities{}},
		Extensions:  map[string]any{"io.modelcontextprotocol/files": map[string]any{}, tasksExtension: map[string]any{}},
	}
	kinds = [...]struct{ name, input, output string }{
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
	Returns     string          `json:"returns,omitempty"`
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
	Tasks     bool       `json:"tasks,omitempty"`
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
	_, contract.Tasks = capabilities.Extensions[tasksExtension]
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
			for _, t := range page.Tools {
				t.Returns = returns(t.Output)
				contract.Tools = append(contract.Tools, t)
			}
			contract.Events = append(contract.Events, page.Events...)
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

func returns(output json.RawMessage) string {
	var schema struct {
		Properties           map[string]struct{ Type any }
		AdditionalProperties any
	}
	_ = json.Unmarshal(output, &schema)
	result, wrapped := schema.Properties["result"]
	if !wrapped || len(schema.Properties) > 1 || cmp.Or(schema.AdditionalProperties, any(false)) != false {
		return ""
	}
	if result.Type == "null" {
		return "void"
	}
	return "value"
}

func (s *Served) Document(name string) (*Document, error) {
	contract, err := listCatalog(s.Capabilities, s.pages)
	if err != nil {
		return nil, err
	}
	return NewDocument(&Metadata{Identity: Identity{Name: name, Version: unversioned}, Schema: contract})
}

type (
	exactNumber  struct{ rat string }
	schemaMode   uint8
	schemaNode   interface{ schemaNode() }
	boolSchema   bool
	objectSchema struct {
		properties map[string]schemaNode
		required   []string
		additional schemaNode
		items      schemaNode
		rest       map[string]any
	}
)

const (
	exactSchema schemaMode = iota
	inputSchema
	relaxedOutputSchema
	strictOutputSchema
)

func (boolSchema) schemaNode()    {}
func (*objectSchema) schemaNode() {}

func effectiveSchema(n schemaNode, relaxFalse bool) schemaNode {
	if n == nil || relaxFalse && n == boolSchema(false) || reflect.DeepEqual(n, &objectSchema{}) {
		return boolSchema(true)
	}
	return n
}

var exactNumbers = jsonv2.JoinOptions(
	jsontext.AllowInvalidUTF8(true),
	jsonv2.WithUnmarshalers(jsonv2.UnmarshalFromFunc(func(dec *jsontext.Decoder, dst *any) error {
		if dec.PeekKind() != '0' {
			return errors.ErrUnsupported
		}
		tok, err := dec.ReadToken()
		if err == nil {
			if r, ok := new(big.Rat).SetString(tok.String()); ok {
				*dst = exactNumber{r.RatString()}
			} else {
				*dst = json.Number(tok.String())
			}
		}
		return err
	})),
)

func parseSchema(raw json.RawMessage) (any, bool, error) {
	if len(raw) == 0 {
		return true, false, nil
	}
	var value any
	if err := jsonv2.Unmarshal(raw, &value, exactNumbers); err != nil {
		return nil, false, err
	}
	atRoot := true
	var hasRef, nestedID, badRef bool
	eachSchema(value, func(v map[string]any) {
		if !atRoot && (v["$id"] != nil || v["id"] != nil) {
			nestedID = true
		}
		atRoot = false
		badRef = badRef || v["$dynamicRef"] != nil || v["$recursiveRef"] != nil
		if ref, ok := v["$ref"]; ok {
			hasRef = true
			badRef = badRef || !isRootDefRef(ref)
		}
		for k, member := range v {
			switch k {
			case "description", "title", "$comment", "examples":
				switch member.(type) {
				case string, []any:
					delete(v, k)
				}
			case "required", "enum", "type":
				if items, ok := member.([]any); ok {
					slices.SortFunc(items, func(a, b any) int { return strings.Compare(fmt.Sprintf("%#v", a), fmt.Sprintf("%#v", b)) })
				}
			}
		}
	})
	return value, badRef || hasRef && nestedID, nil
}

func buildSchema(v any) (schemaNode, bool) {
	switch v := v.(type) {
	case bool:
		return boolSchema(v), true
	case map[string]any:
		obj := &objectSchema{}
		for k, member := range v {
			switch k {
			case "properties":
				props, ok := member.(map[string]any)
				if !ok {
					return nil, false
				}
				obj.properties = make(map[string]schemaNode, len(props))
				for name, prop := range props {
					if obj.properties[name], ok = buildSchema(prop); !ok {
						return nil, false
					}
				}
			case "required":
				items, ok := member.([]any)
				if !ok {
					return nil, false
				}
				obj.required = make([]string, len(items))
				for i, item := range items {
					if obj.required[i], ok = item.(string); !ok {
						return nil, false
					}
				}
			case "additionalProperties":
				var ok bool
				if obj.additional, ok = buildSchema(member); !ok {
					return nil, false
				}
			case "items":
				if node, ok := buildSchema(member); ok {
					obj.items = node
				} else if _, ok := member.([]any); ok {
					continue
				} else {
					return nil, false
				}
			default:
				continue
			}
			delete(v, k)
		}
		if len(v) > 0 {
			obj.rest = v
		}
		return obj, true
	default:
		return nil, false
	}
}

func eachSchema(v any, visit func(map[string]any)) {
	switch v := v.(type) {
	case map[string]any:
		visit(v)
		for k, member := range v {
			switch k {
			case "const", "enum", "default", "examples", "dependentRequired":
			case "properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies":
				named, _ := member.(map[string]any)
				for _, s := range named {
					eachSchema(s, visit)
				}
			default:
				eachSchema(member, visit)
			}
		}
	case []any:
		for _, item := range v {
			eachSchema(item, visit)
		}
	}
}

func encoded(value any) string { data, _ := json.Marshal(value); return string(data) }

func Changes(expected, published *Metadata) []string {
	return contractDiff(expected, published, exactSchema, exactSchema)
}

// BreakingChanges reports contract changes from before to after that can break existing callers.
func BreakingChanges(before, after *Metadata) []string {
	if before == nil || before.Schema == nil {
		return nil
	}
	return contractDiff(before, after, inputSchema, relaxedOutputSchema)
}

func contractDiff(expected, published *Metadata, inMode, outMode schemaMode) []string {
	switch {
	case expected.Schema == nil:
		return []string{"no expected contract"}
	case published == nil || published.Schema == nil:
		return []string{"no published contract"}
	}
	var changes []string
	if expected.Schema.Tasks && !published.Schema.Tasks {
		changes = append(changes, "tasks removed")
	}
	lists := published.Schema.lists()
	for i, kind := range kinds {
		for _, was := range slices.SortedFunc(slices.Values(expected.Schema.lists()[i]), byName) {
			change, now := "", slices.IndexFunc(lists[i], func(t Tool) bool { return t.Name == was.Name })
			switch {
			case now < 0:
				change = " removed"
			case schemaChanged(was.Input, lists[i][now].Input, inMode):
				change = " " + kind.input + " changed"
			case was.Returns != lists[i][now].Returns || schemaChanged(was.Output, lists[i][now].Output, outMode):
				change = " " + kind.output + " changed"
			case was.readOnly() && !lists[i][now].readOnly():
				change = " is no longer a read"
			default:
				continue
			}
			changes = append(changes, kind.name+" "+was.Name+change)
		}
	}
	return changes
}

func schemaChanged(before, after json.RawMessage, mode schemaMode) bool {
	oldRaw, oldUnsafe, oldErr := parseSchema(before)
	newRaw, newUnsafe, newErr := parseSchema(after)
	if oldErr != nil || newErr != nil {
		return true
	}
	if reflect.DeepEqual(oldRaw, newRaw) {
		return false
	}
	if mode == exactSchema {
		return true
	}
	if mode == relaxedOutputSchema {
		oldRaw, newRaw = newRaw, oldRaw
	}
	sub, ok1 := buildSchema(oldRaw)
	sup, ok2 := buildSchema(newRaw)
	if !ok1 || !ok2 {
		return true
	}
	if sub == boolSchema(false) || sup == boolSchema(true) {
		return false
	}
	if oldUnsafe || newUnsafe {
		return true
	}
	if mode == relaxedOutputSchema {
		if _, relaxed := relaxOutput(before); !relaxed {
			mode = strictOutputSchema
		}
	}
	return !subsumes(sub, sup, mode)
}

// isRootDefRef reports whether ref is an RFC 3986 fragment-only RFC 6901 JSON Pointer
// addressing a member inside root $defs or definitions.
func isRootDefRef(ref any) bool {
	s, ok := ref.(string)
	u, err := url.Parse(s)
	if !ok || !strings.HasPrefix(s, "#") || err != nil {
		return false
	}
	rest, ok := strings.CutPrefix(u.Fragment, "/")
	head, _, hasTarget := strings.Cut(rest, "/")
	return ok && hasTarget && (head == "$defs" || head == "definitions")
}

func subsumes(sub, sup schemaNode, mode schemaMode) bool {
	if sub == boolSchema(false) || sup == boolSchema(true) {
		return true
	}
	subObj, ok1 := sub.(*objectSchema)
	supObj, ok2 := sup.(*objectSchema)
	if !ok1 || !ok2 {
		return reflect.DeepEqual(sub, sup)
	}
	if !reflect.DeepEqual(subObj.rest, supObj.rest) {
		return false
	}
	if slices.ContainsFunc(supObj.required, func(r string) bool { return !slices.Contains(subObj.required, r) }) {
		return false
	}
	relaxClosed := mode == relaxedOutputSchema
	unevalProp := subObj.rest["unevaluatedProperties"] != nil &&
		(subObj.additional == nil || supObj.additional == nil || relaxClosed && supObj.additional == boolSchema(false) && subObj.rest["unevaluatedProperties"] != false)
	if subObj.rest["patternProperties"] != nil || unevalProp {
		if !maps.EqualFunc(subObj.properties, supObj.properties, func(a, b schemaNode) bool { return reflect.DeepEqual(a, b) }) ||
			!reflect.DeepEqual(subObj.additional, supObj.additional) {
			return false
		}
	} else {
		subAdd, supAdd := effectiveSchema(subObj.additional, false), effectiveSchema(supObj.additional, relaxClosed)
		if !subsumes(subAdd, supAdd, mode) {
			return false
		}
		droppedSup := supAdd
		if mode == inputSchema && supAdd == boolSchema(true) {
			droppedSup = boolSchema(false)
		}
		for k, sv := range subObj.properties {
			if !subsumes(sv, cmp.Or(supObj.properties[k], droppedSup), mode) {
				return false
			}
		}
		for k, tv := range supObj.properties {
			if subObj.properties[k] == nil && !subsumes(subAdd, tv, mode) {
				return false
			}
		}
	}
	if subObj.rest["unevaluatedItems"] != nil && (subObj.items == nil || supObj.items == nil) {
		return subObj.items == nil && supObj.items == nil
	}
	return subsumes(effectiveSchema(subObj.items, false), effectiveSchema(supObj.items, false), mode)
}

func ValidateBinding(contract *Contract) error {
	if contract == nil {
		return errors.New("binding must expose bind and unbind tools")
	}
	for _, name := range []string{protocol.ToolBind, protocol.ToolUnbind} {
		i := slices.IndexFunc(contract.Tools, func(t Tool) bool { return t.Name == name })
		if i < 0 {
			return fmt.Errorf("binding must expose tool %q", name)
		}
		if !acceptsEmptyObject(contract.Tools[i].Input) {
			return fmt.Errorf("binding tool %q must accept an empty object", name)
		}
	}
	return nil
}

// anyPattern stands for every pattern of a schema, because no pattern applies to an empty object.
type anyPattern string

func (p anyPattern) String() string          { return string(p) }
func (p anyPattern) MatchString(string) bool { return true }

// acceptsEmptyObject reports whether a schema accepts {}. It takes a schema of another document as one that does not.
func acceptsEmptyObject(raw json.RawMessage) bool {
	doc, _ := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	eachSchema(doc, func(schema map[string]any) {
		for _, keyword := range []string{"$ref", "$recursiveRef", "$dynamicRef"} {
			if ref, ok := schema[keyword].(string); ok && !strings.HasPrefix(ref, "#") {
				delete(schema, keyword)
				schema["not"] = map[string]any{}
			}
		}
	})
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(jsonschema.SchemeURLLoader{})
	compiler.UseRegexpEngine(func(pattern string) (jsonschema.Regexp, error) { return anyPattern(pattern), nil })
	if err := compiler.AddResource("https://holon.invalid/input", doc); err != nil {
		return false
	}
	schema, err := compiler.Compile("https://holon.invalid/input")
	return err == nil && schema.Validate(map[string]any{}) == nil
}
