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
	tasksExtension   = "io.modelcontextprotocol/tasks"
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
	_, tasks := capabilities.Extensions[tasksExtension]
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
				Tools []struct {
					Tool
					Meta struct {
						Function struct{ Output string } `json:"sh.holon/fn"`
					} `json:"_meta"`
				}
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
				f := function{Task: tasks}
				if t.readOnly() {
					f.Effect = effectRead
				}
				t.Returns = returns(t.Output)
				if label := t.Meta.Function.Output; len(t.Output) == 0 && label != "object" {
					t.Returns = label
				}
				t.Annotations = annotated(t.Annotations, f)
				contract.Tools = append(contract.Tools, t.Tool)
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
	schema := members(output)
	for _, more := range []string{"patternProperties", "allOf", "anyOf", "oneOf"} {
		if schema[more] != nil {
			return ""
		}
	}
	var fields map[string]struct{ Type any }
	if cmp.Or(string(schema["additionalProperties"]), "false") != "false" || json.Unmarshal(schema["properties"], &fields) != nil || len(fields) != 1 {
		return ""
	}
	switch result, wrapped := fields["result"]; {
	case !wrapped:
		return ""
	case result.Type == "null":
		return "void"
	default:
		return "value"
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
	value, _ := jsonschema.UnmarshalJSON(bytes.NewReader(schema))
	eachSchema(value, func(v map[string]any) {
		for k, member := range v {
			switch k {
			case "description", "title", "$comment", "examples":
				switch member.(type) {
				case string, []any:
					delete(v, k)
				}
			case "required", "enum", "type":
				if items, ok := member.([]any); ok {
					slices.SortFunc(items, func(a, b any) int { return strings.Compare(encoded(a), encoded(b)) })
				}
			}
		}
	})
	return encoded(value)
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
			case was.Returns != lists[i][now].Returns, normalized(was.Output) != normalized(lists[i][now].Output):
				change = " " + kind.output + " changed"
			case was.function().Task != lists[i][now].function().Task:
				change = map[bool]string{true: " is a task now", false: " is no longer a task"}[lists[i][now].function().Task]
			case (was.function().Effect == effectRead || was.readOnly()) && lists[i][now].function().Effect != effectRead && !lists[i][now].readOnly():
				change = " is no longer a read"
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
	for _, name := range []string{protocol.ToolBind, protocol.ToolUnbind} {
		i := slices.IndexFunc(contract.Tools, func(t Tool) bool { return t.Name == name })
		if i < 0 {
			return fmt.Errorf("binding must expose tool %q", name)
		}
		if err := validateBindingInput(contract.Tools[i].Input); err != nil {
			return fmt.Errorf("binding tool %q %w", name, err)
		}
	}
	return nil
}

var (
	bindingSamples = map[bool][]any{
		true:  {map[string]any{}},
		false: {nil, true, json.Number("1"), "x", []any{}},
	}
	refKeywords = []string{"$ref", "$recursiveRef", "$dynamicRef"}
)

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

type reachedExternal struct{ reached *bool }

func (e reachedExternal) Validate(*jsonschema.ValidatorContext, any) { *e.reached = true }

// withoutRefs copies v with every reference pointing at its own document. A schema that had one keeps the original
// schema under key.
func withoutRefs(v any, key string) any {
	switch v := v.(type) {
	case map[string]any:
		schema := make(map[string]any, len(v)+1)
		for name, member := range v {
			schema[name] = withoutRefs(member, key)
			if _, ok := member.(string); ok && slices.Contains(refKeywords, name) {
				schema[name], schema[key] = "#", v
			}
		}
		return schema
	case []any:
		items := make([]any, len(v))
		for i, item := range v {
			items[i] = withoutRefs(item, key)
		}
		return items
	}
	return v
}

// validateBindingInput reports whether a schema accepts an empty object and nothing that is not an object. A reference
// to another document is refused only where one of the samples reaches it.
func validateBindingInput(raw json.RawMessage) error {
	invalid := errors.New("must accept an empty object")
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return invalid
	}
	var failed error
	var reached, replaced bool
	location := "https://holon.invalid/" + rand.Text()
	external := location + "/external"
	compile := func(doc any, unavailable string) (*jsonschema.Schema, error) {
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
		compiler.RegisterVocabulary(&jsonschema.Vocabulary{URL: external, Compile: func(ctx *jsonschema.CompilerContext, schema map[string]any) (jsonschema.SchemaExt, error) {
			if schema[external] == true {
				return reachedExternal{&reached}, nil
			}
			original, _ := schema[external].(map[string]any)
			// The compiler has applied the keywords that the schema's draft defines.
			compiled := ctx.Enqueue(nil)
			for i, applied := range []bool{compiled.Ref != nil, compiled.RecursiveRef != nil, compiled.DynamicRef != nil} {
				if ref, ok := original[refKeywords[i]].(string); ok && applied {
					_, err := ctx.EnqueueRef(ref)
					if missing, ok := errors.AsType[*jsonschema.LoadURLError](err); ok && missing.URL == unavailable {
						original[refKeywords[i]], replaced = external, true
					}
				}
			}
			return nil, nil
		}})
		if unavailable != "" {
			compiler.AssertVocabs()
		}
		// A vocabulary applies to a draft-07 schema without a meta-schema that names it.
		if err := cmp.Or(compiler.AddResource(location, doc), compiler.AddResource(external, map[string]any{"$schema": "http://json-schema.org/draft-07/schema#", external: true})); err != nil {
			return nil, err
		}
		return compiler.Compile(location)
	}
	schema, err := compile(doc, "")
	for {
		missing, ok := errors.AsType[*jsonschema.LoadURLError](err)
		if !ok {
			break
		}
		// The error does not say which references name the missing document, so look each one up in a copy that compiles
		// without them.
		replaced = false
		_, _ = compile(withoutRefs(doc, external), missing.URL)
		if !replaced {
			break
		}
		schema, err = compile(doc, "")
	}
	if err != nil {
		return invalid
	}
	for accepted, samples := range bindingSamples {
		for _, sample := range samples {
			reached = false
			valid := schema.Validate(sample) == nil
			if failed != nil {
				return fmt.Errorf("has a pattern that cannot be checked: %w", failed)
			}
			if reached || valid != accepted {
				return invalid
			}
		}
	}
	return nil
}
