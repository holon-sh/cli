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
	"github.com/holon-sh/cli/pkg/mcpregistry"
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
	appExtension     = "sh.holon/app"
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

// Descriptor returns what the app in dir declares: in its server.json, or else in what it serves, which says who it is in its
// server information and the rest in its extension. An app with neither may leave out who it is.
func (s *Served) Descriptor(dir string) (*mcpregistry.Descriptor, error) {
	declared, serves := cmp.Or(s.Capabilities, &mcp.ServerCapabilities{}).Extensions[appExtension]
	d, err := ServerJSON(dir)
	switch {
	case d != nil && serves:
		return nil, fmt.Errorf("%s and the app's own code, which serves the extension %s, both declare the app: keep only one of them", filepath.Join(dir, "server.json"), appExtension)
	case err != nil || d != nil:
		return d, err
	}
	d = &mcpregistry.Descriptor{}
	if err = json.Unmarshal(s.ServerInfo, d); err == nil {
		_, err = identityOf(d)
	}
	d.Packages = []mcpregistry.Package{{RegistryType: "oci", Transport: mcpregistry.Transport{Type: "streamable-http", URL: "http://localhost:3000/mcp"}}}
	if !serves {
		return d, nil
	}
	if err != nil {
		return nil, err
	}
	app := struct {
		Settings *[]mcpregistry.DescriptorInput `json:"settings"`
		*mcpregistry.HolonMetadata
	}{&d.Packages[0].Environment, &d.HolonMetadata}
	err = protocol.DecodeJSONNonNull([]byte(encoded(declared)), &app)
	if wrong, ok := errors.AsType[*jsonv2.SemanticError](err); ok {
		wrong.GoType = nil // The app's author does not know this CLI's types.
	}
	if err == nil {
		_, err = d.Valid()
	}
	if err == nil {
		_, err = d.ResolvePackage(&protocol.BuildRuntime{}, false)
	}
	if err != nil {
		return nil, fmt.Errorf("extension %s: %w", appExtension, err)
	}
	return d, nil
}

func normalized(schema json.RawMessage) any {
	value, _ := jsonschema.UnmarshalJSON(bytes.NewReader(schema))
	eachSchema(value, func(v map[string]any) {
		for k, member := range v {
			switch k {
			case "description", "title", "$comment", "examples":
				switch member.(type) {
				case string, []any:
					delete(v, k)
				}
			case "enum", "type":
				if items, ok := member.([]any); ok {
					slices.SortFunc(items, func(a, b any) int { return strings.Compare(encoded(a), encoded(b)) })
				}
			case "required":
				names, _ := member.([]any)
				set := map[string]any{}
				for _, name := range names {
					set[encoded(name)] = true
				}
				v[k] = set
			}
		}
	})
	return value
}

// changed reports whether a client generated from was may not fit now. If was is a plain object, the client sends and
// reads only the properties that it names, so now may have more of them and of the types they use, and an output may
// promise more of them. A keyword that is false only closes the object.
func changed(was, now json.RawMessage, output bool) bool {
	expected, published := normalized(was), normalized(now)
	before, plain := expected.(map[string]any)
	after, _ := published.(map[string]any)
	for keyword, value := range before {
		plain = plain && (value == false || slices.Contains([]string{"$schema", "$defs", "type", "properties", "required"}, keyword))
	}
	for _, keyword := range []string{"$defs", "properties", "required"} {
		if all, ok := after[keyword].(map[string]any); ok && plain && (output || keyword != "required") {
			known, _ := before[keyword].(map[string]any)
			grown := maps.Clone(all)
			maps.Copy(grown, known)
			before[keyword] = grown
		}
	}
	return encoded(expected) != encoded(published)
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

// Changes returns what published no longer keeps of the contract that a caller expects. It leaves out the tools that
// published adds, and the optional arguments and result fields that its tools gain. A contract that was not read has none.
func Changes(expected, published *Metadata) []string {
	if expected.Schema == nil || published.Schema == nil {
		return nil
	}
	var changes []string
	if expected.Schema.Tasks && !published.Schema.Tasks {
		changes = append(changes, "tasks removed")
	}
	expectedLists, lists := expected.Schema.lists(), published.Schema.lists()
	for i, kind := range kinds {
		for _, was := range slices.SortedFunc(slices.Values(expectedLists[i]), byName) {
			change, now := "", slices.IndexFunc(lists[i], func(t Tool) bool { return t.Name == was.Name })
			switch {
			case now < 0:
				change = " removed"
			case changed(was.Input, lists[i][now].Input, false):
				change = " " + kind.input + " changed"
			case was.Returns != lists[i][now].Returns, changed(was.Output, lists[i][now].Output, true):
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

func (c *Contract) variables(app string) (names []string, err error) {
	if app == "apps" || app == "create-apps" {
		return nil, fmt.Errorf("an app called %s can't be under bindings, because the generated code already has that name", app)
	}
	for _, name := range []string{protocol.ToolBind, protocol.ToolUnbind} {
		i := slices.IndexFunc(c.Tools, func(t Tool) bool { return t.Name == name })
		if i < 0 {
			return nil, fmt.Errorf("%s has no %s tool; list it under requires to call it", app, name)
		}
		if compiled(c.Tools[i].Input).Validate(map[string]any{}) != nil {
			return nil, fmt.Errorf("the %s tool of %s must accept an empty object", name, app)
		}
		if name == protocol.ToolBind {
			if env := compiled(c.Tools[i].Output).Properties["env"]; env != nil {
				for _, schema := range append(env.AnyOf, env) {
					names = slices.AppendSeq(names, maps.Keys(cmp.Or(schema.Ref, schema).Properties))
				}
			}
		}
	}
	slices.Sort(names)
	if i := slices.IndexFunc(names, func(name string) bool { return !variableName.MatchString(name) }); i >= 0 {
		return nil, fmt.Errorf("the bind tool of %s returns the variable %q; a name starts with a capital letter and has only capitals, digits and underscores, such as DATABASE_URL", app, names[i])
	}
	return slices.Compact(names), nil
}

// anyPattern stands for every pattern of a schema, because no pattern applies to an empty object.
type anyPattern string

func (p anyPattern) String() string          { return string(p) }
func (p anyPattern) MatchString(string) bool { return true }

// compiled returns a schema that ignores patterns, and accepts nothing where it refers to another document.
func compiled(raw json.RawMessage) *jsonschema.Schema {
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
	_ = compiler.AddResource("https://holon.invalid/schema", doc)
	schema, _ := compiler.Compile("https://holon.invalid/schema")
	return cmp.Or(schema, &jsonschema.Schema{Bool: new(false)})
}
