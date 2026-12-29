package typegen

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func (t Tool) readOnly() bool {
	var hints struct{ ReadOnlyHint bool }
	_ = json.Unmarshal(t.Annotations, &hints)
	return hints.ReadOnlyHint
}

func (c *Contract) functions(has func(Tool) bool) map[string]bool {
	names := map[string]bool{}
	for _, t := range c.Tools {
		if has(t) {
			names[t.Name] = true
		}
	}
	return names
}

// pythonNames returns the method that flong wrote for each tool of a package. A tool whose name is taken has none.
func (s slotFiles) pythonNames(pkg string) (methods map[string]string, err error) {
	_, table, _ := strings.Cut(string(s.files[pkg+"/"+pythonModule]), "\n_METHODS: ")
	_, table, _ = strings.Cut(table, " = ")
	if err := json.NewDecoder(strings.NewReader(table)).Decode(&methods); err != nil {
		return nil, fmt.Errorf("%s has no table of its methods: %w", pkg, err)
	}
	return methods, nil
}

// returned replaces each output that a server wraps in result with what a call returns.
func returned(tools []Tool) []Tool {
	tools = slices.Clone(tools)
	for i, tool := range tools {
		if tool.Returns == "" {
			continue
		}
		value, _ := jsonschema.UnmarshalJSON(bytes.NewReader(tool.Output))
		output, _ := value.(map[string]any)
		properties, _ := output["properties"].(map[string]any)
		result, _ := properties["result"].(map[string]any)
		required, _ := output["required"].([]any)
		maps.DeleteFunc(output, func(keyword string, _ any) bool { return keyword != "$defs" && keyword != "definitions" })
		root := "#"
		if slices.Contains(required, any("result")) {
			maps.Copy(output, result)
		} else {
			// The runtime returns None for a result that the server left out.
			root, output["anyOf"] = "#/anyOf/0", []any{properties["result"], map[string]any{"type": "null"}}
		}
		eachSchema(output, func(schema map[string]any) {
			if ref, _ := schema["$ref"].(string); strings.HasPrefix(ref, "#/properties/result") {
				schema["$ref"] = root + strings.TrimPrefix(ref, "#/properties/result")
			}
		})
		tools[i].Output = json.RawMessage(encoded(output))
	}
	return tools
}

// pythonStub is a stub that flong wrote: the types before its client class, and the class's methods.
type pythonStub struct {
	Types, Class string
	Methods      []pythonMethod
}

// pythonMethod holds the parameters of each overload of a method.
type pythonMethod struct {
	Name      string
	Overloads []string
}

func (s slotFiles) pythonStub(pkg string) (stub pythonStub) {
	types, client, _ := strings.Cut(string(s.files[pkg+"/"+pythonModule+"i"]), ":\n    def __init__(self, caller: Caller) -> None: ...\n")
	at := strings.LastIndex(types, "class ")
	stub.Types, stub.Class = strings.TrimPrefix(types[:at], "# "+flongHeader+"\n\n"), strings.TrimPrefix(types[at:], "class ")
	for line := range strings.Lines(client) {
		if signature, ok := strings.CutPrefix(line, "    async def "); ok {
			name, parameters, _ := strings.Cut(signature, "(self, ")
			parameters, _, _ = strings.Cut(parameters, ")")
			i := slices.IndexFunc(stub.Methods, func(m pythonMethod) bool { return m.Name == name })
			if i < 0 {
				i, stub.Methods = len(stub.Methods), append(stub.Methods, pythonMethod{Name: name})
			}
			stub.Methods[i].Overloads = append(stub.Methods[i].Overloads, parameters)
		}
	}
	return stub
}

// Def writes a method that takes what m takes.
func (m pythonMethod) Def(head, returns string) string {
	var out strings.Builder
	for _, parameters := range m.Overloads {
		if len(m.Overloads) > 1 {
			out.WriteString("        @_typing.overload\n")
		}
		fmt.Fprintf(&out, "        %s(self, %s) -> %s: ...\n", head, parameters, returns)
	}
	return out.String()
}

// Subscribe writes m with a cursor before its arguments. It also takes the cursor as since, unless that is an argument.
func (s pythonStub) Subscribe(m pythonMethod) string {
	var overloads []string
	for _, parameters := range m.Overloads {
		overloads = append(overloads, "_cursor: _builtins.str, "+parameters)
		if _, unpacked, named := strings.Cut(parameters, "Unpack["); named && !s.declares(strings.TrimSuffix(unpacked, "]"), "since") {
			overloads = append(overloads, strings.Replace(parameters, "/, ", "/, *, since: _builtins.str, ", 1))
		}
	}
	return pythonMethod{Overloads: overloads}.Def("def subscribe", "_Subscription[Outputs."+m.Name+"]")
}

// declares reports whether the TypedDict called name has a field, in either of the forms that flong writes one in.
func (s pythonStub) declares(name, field string) bool {
	_, call, _ := strings.Cut(s.Types, "\n"+name+" = ")
	call, _, _ = strings.Cut(call, "\n")
	_, class, _ := strings.Cut(s.Types, "\nclass "+name+"(")
	_, class, _ = strings.Cut(class, "\n")
	for line := range strings.Lines(class) {
		if strings.HasPrefix(line, "    "+field+": ") {
			return true
		}
		if line != "\n" && !strings.HasPrefix(line, " ") {
			break
		}
	}
	return strings.Contains(call, strconv.Quote(field)+": ")
}

const pythonStubHead = `{{.Types}}import builtins as _builtins
import typing as _typing
from holon.app import Subscription as _Subscription, Task as _Task, ToolCall as _ToolCall, WatchStream as _WatchStream
`

var (
	pythonEvents = parseTemplate(pythonStubHead+`
class _Event:
    """The events as objects. A type checker names the class of an object in its errors."""
{{range .Methods}}
    class {{$.Class}}_{{.Name}}:
{{.Def "async def now" "_builtins.str"}}{{$.Subscribe .}}{{end}}
class {{.Class}}:
    def __init__(self, caller: Caller) -> None: ...
{{range .Methods}}    {{.Name}}: _Event.{{$.Class}}_{{.Name}}
{{end}}`, encoded)

	pythonTools = parseTemplate(pythonStubHead+`{{if .Events}}from . import events as _events
{{end}}
_Call = _typing.TypeVar("_Call")

class _Callable(_typing.Generic[_Call]):
    __call__: _Call
    def __init__(self, call: _Call) -> None: ...

class _Methods:
    class {{.Class}}:
        """The functions as methods. A type checker names a method and its class in its errors."""
{{range .Methods}}{{.Def (printf "async def %s" .Name) (printf "Outputs.%s" .Name)}}{{end}}
class _Fn:
    """The functions as objects. A type checker names the class of an object in its errors."""
{{range .Methods}}{{$output := printf "Outputs.%s" .Name}}
    class {{$.Class}}_{{.Name}}{{if (index $.Events .Name).Name}}(_events._Event.{{$.Class}}_{{.Name}}){{end}}:
{{if not $.Own}}        __call__ = _Callable(_Methods.{{$.Class}}().{{.Name}})
{{end}}{{.Def "def prepare" (printf "_ToolCall[%s]" $output)}}
{{- if index $.Reads .Name}}{{.Def "def watch" (printf "_WatchStream[%s]" $output)}}{{end}}
{{- if $.Tasks}}{{.Def "async def start" (printf "_Task[%s]" $output)}}        def task(self, id: _builtins.str, /) -> _Task[{{$output}}]: ...
{{end}}{{end}}
class {{.Class}}:
    def __init__(self, caller: Caller) -> None: ...
{{range .Methods}}    {{.Name}}: _Fn.{{$.Class}}_{{.Name}}
{{end}}{{range $name, $event := .Events}}{{if not (index $.Tools $name)}}    {{$name}}: _events._Event.{{$.Class}}_{{$name}}
{{end}}{{end}}`, encoded)
)

// pythonClient generates the package of an app's tools, which are objects to call, prepare, watch or start, and that of
// its events. It returns the events by the names they have there.
func (s slotFiles) pythonClient(pkg, alias string, contract *Contract, own bool) (class string, events map[string]pythonEvent, err error) {
	if err := s.add(pkg, alias, "the tools of alias "+alias, returned(contract.Tools)); err != nil {
		return "", nil, err
	}
	names, err := s.pythonNames(pkg)
	if err != nil {
		return "", nil, err
	}
	stub := struct {
		pythonStub
		Own, Tasks   bool
		Tools, Reads map[string]bool
		Events       map[string]pythonEvent
	}{s.pythonStub(pkg), own, contract.Tasks && !own, map[string]bool{}, map[string]bool{}, map[string]pythonEvent{}}
	wrapped := map[string]map[string]json.RawMessage{}
	for _, tool := range contract.Tools {
		stub.Tools[names[tool.Name]], stub.Reads[names[tool.Name]] = true, tool.readOnly() && !own
		if tool.Returns != "" {
			wrapped[tool.Name] = map[string]json.RawMessage{"outputSchema": relaxSchema(tool.Output)}
		}
	}
	if !own && len(contract.Events) > 0 {
		within := pkg + "/events"
		if err := s.add(within, alias, "the events of alias "+alias, contract.lists()[eventKind]); err != nil {
			return "", nil, err
		}
		names, err := s.pythonNames(within)
		if err != nil {
			return "", nil, err
		}
		for _, event := range contract.Events {
			if name := names[event.Name]; name != "" {
				stub.Events[name] = pythonEvent{Name: event.Name, PayloadSchema: relaxSchema(event.Payload)}
			}
		}
		s.write(within+"/"+pythonModule+"i", pythonEvents, s.pythonStub(within))
	}
	s.write(pkg+"/"+pythonModule+"i", pythonTools, stub)
	if len(wrapped) > 0 {
		// The runtime checks what a server sends, which holds the returned value in result.
		module := pkg + "/" + pythonModule
		s.files[module] = fmt.Appendf(s.files[module], "\n_WRAPPED = _json.loads(%s)\nTOOLS = [{**tool, **_WRAPPED.get(tool[\"name\"], {})} for tool in TOOLS]\n", encoded(encoded(wrapped)))
	}
	return stub.Class, stub.Events, nil
}

// goFunction is a method of a generated Client. Struct is the output of flong's method if Output is its Result alone.
type goFunction struct {
	Name, Wire, Input, Output, Struct string
	Void                              bool
}

var goFunctions = parseTemplate(`package {{.Package}}

import (
	"cmp"
	"context"
	"encoding/json"
	{{if or .Reads .Events}}"iter"{{end}}
	{{if or .Tasks .Events}}"reflect"{{end}}
	"strings"
	{{if .Validate}}"bytes"
	"fmt"
	"regexp"
	"sync"{{end}}

	holon "`+GoRuntimeModule+`"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	{{if .Validate}}"github.com/santhosh-tekuri/jsonschema/v6"{{end}}
)

var _ json.RawMessage // the type of a value may need the package

// Connect opens a Client for the {{.Alias}} dependency.
func Connect(ctx context.Context, opts ...holon.ConnectOption) (*Client, error) {
	session, err := holon.Connect(ctx, {{literal .Alias}}, opts...)
	if err != nil {
		return nil, err
	}
	return &Client{Caller: session}, nil
}

// Unwrap makes a function that returns e refuse its own caller with what the app said, or with what it asks.
func (e *Error) Unwrap() error {
	asks := e.Error()
	for _, asked := range e.Result.InputRequests {
		if question, ok := asked.(*mcp.ElicitParams); ok {
			asks += strings.TrimRight(": "+question.Message+" "+question.URL, " ")
		}
	}
	return &holon.ToolError{Message: cmp.Or(Text(e.Result), asks)}
}
{{if or .Tasks .Events}}
func normalized(input any) (any, error) {
	if _, err := json.Marshal(input); err != nil {
		return nil, err
	}
	value := reflect.ValueOf(input)
	if input == nil || value.Kind() != reflect.Struct && value.IsZero() {
		value = reflect.ValueOf(struct{}{})
	}
	return filled(value).Interface(), nil
}
{{end}}{{range .Unwrapped}}
func (c Client) {{.Name}}(ctx context.Context, input {{.Input}}) {{if .Void}}error {
	_, _, err := structured[struct{}](ctx, c.Caller, {{literal .Wire}}, input)
	return err
}{{else}}({{.Output}}, error) {
	_, output, err := structured[{{.Struct}}](ctx, c.Caller, {{literal .Wire}}, input)
	return output.Result, err
}{{end}}
{{end}}{{if .Reads}}
func plain[Input, Output any](method func(Client, context.Context, Input) (Output, error)) func(context.Context, holon.ToolCaller, Input) (Output, error) {
	return func(ctx context.Context, caller holon.ToolCaller, input Input) (Output, error) {
		return method(Client{Caller: caller}, ctx, input)
	}
}
{{end}}{{if .NeedVoid}}
func voidCall[Input any](method func(Client, context.Context, Input) error) func(Client, context.Context, Input) (struct{}, error) {
	return func(c Client, ctx context.Context, input Input) (struct{}, error) {
		return struct{}{}, method(c, ctx, input)
	}
}
{{end}}{{if .Tasks}}
type resultCaller struct{ result *mcp.CallToolResult }

func (r resultCaller) CallTool(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	return r.result, nil
}

func decoder[Input, Output any](method func(Client, context.Context, Input) (Output, error)) func(*mcp.CallToolResult) (Output, error) {
	return func(result *mcp.CallToolResult) (Output, error) {
		return method(Client{Caller: resultCaller{result}}, context.Background(), *new(Input))
	}
}
{{range .Tasks}}
func (c Client) Start{{.Name}}(ctx context.Context, input {{.Input}}) (*holon.Task[{{.Output}}], error) {
	args, err := normalized(input)
	if err != nil {
		return nil, err
	}
	return holon.StartTask(ctx, c.Caller, {{literal .Wire}}, args, decoder({{if .Void}}voidCall(Client.{{.Name}}){{else}}Client.{{.Name}}{{end}}))
}

func (c Client) {{.Name}}Task(id string) *holon.Task[{{.Output}}] {
	return holon.TaskOf(c.Caller, {{literal .Wire}}, id, decoder({{if .Void}}voidCall(Client.{{.Name}}){{else}}Client.{{.Name}}{{end}}))
}
{{end}}{{end}}{{range .Reads}}
func (c Client) Watch{{.Name}}(ctx context.Context, input {{.Input}}) iter.Seq2[{{.Output}}, error] {
	return holon.Watch(ctx, c.Caller, plain({{if .Void}}voidCall(Client.{{.Name}}){{else}}Client.{{.Name}}{{end}}), input)
}
{{end}}{{range .Events}}
func (c Client) {{.Name}}Now(ctx context.Context, input {{.Input}}) (string, error) {
	args, err := normalized(input)
	if err != nil {
		return "", err
	}
	return holon.EventNow(ctx, c.Caller, {{literal .Wire}}, args)
}

func (c Client) Subscribe{{.Name}}(ctx context.Context, input {{.Input}}, since string) iter.Seq2[holon.Event[{{.Output}}], error] {
	args, err := normalized(input)
	if err != nil {
		return func(yield func(holon.Event[{{.Output}}], error) bool) { yield(holon.Event[{{.Output}}]{}, err) }
	}
	return holon.SubscribeEvent[any, {{.Output}}](ctx, c.Caller, {{literal .Wire}}, args, since)
}
{{end}}{{if .Validate}}
var outputSchemas sync.Map

type anyRegexp string

func (r anyRegexp) String() string          { return string(r) }
func (r anyRegexp) MatchString(string) bool { return true }

func validateOutput(name string, data []byte) error {
	cached, ok := outputSchemas.Load(name)
	if !ok {
		var schema *jsonschema.Schema
		for _, tool := range Tools {
			if raw, ok := tool.OutputSchema.(json.RawMessage); tool.Name == name && ok && len(raw) > 0 {
				doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
				c := jsonschema.NewCompiler()
				c.AssertFormat()
				c.UseLoader(jsonschema.SchemeURLLoader{})
				c.UseRegexpEngine(func(p string) (jsonschema.Regexp, error) {
					if r, err := regexp.Compile(p); err == nil {
						return r, nil
					}
					return anyRegexp(p), nil
				})
				if err == nil {
					err = c.AddResource("urn:holon:output-schema", doc)
				}
				if err == nil {
					schema, err = c.Compile("urn:holon:output-schema")
				}
				if err != nil {
					return fmt.Errorf("invalid output schema for %s.%s: %w", {{literal .Alias}}, name, err)
				}
				break
			}
		}
		cached, _ = outputSchemas.LoadOrStore(name, schema)
	}
	if schema, _ := cached.(*jsonschema.Schema); schema != nil {
		val, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
		if err == nil {
			err = schema.Validate(val)
		}
		if err != nil {
			return fmt.Errorf("invalid structured output from %s.%s: %w", {{literal .Alias}}, name, err)
		}
	}
	return nil
}
{{end}}`, encoded)

type goFile struct {
	*ast.File
	set *token.FileSet
}

func parsedGo(source []byte) (goFile, error) {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "", source, parser.SkipObjectResolution)
	return goFile{file, set}, err
}

func (f goFile) text(node ast.Node) string {
	var text bytes.Buffer
	_ = format.Node(&text, f.set, node)
	return text.String()
}

// firstString returns the first string literal in node. In flong's client it names the tool of a method or of an entry in
// Tools.
func firstString(node ast.Node) (text string) {
	ast.Inspect(node, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING && text == "" {
			text, _ = strconv.Unquote(lit.Value)
		}
		return text == ""
	})
	return text
}

// methods returns the Client method that flong wrote for each tool of a package.
func (client goFile) methods() map[string]goFunction {
	methods := map[string]goFunction{}
	for _, decl := range client.Decls {
		f, ok := decl.(*ast.FuncDecl)
		if !ok || f.Recv == nil || client.text(f.Recv.List[0].Type) != "Client" {
			continue
		}
		if tool := firstString(f.Body); tool != "" {
			methods[tool] = goFunction{
				Name:   f.Name.Name,
				Wire:   tool,
				Input:  client.text(f.Type.Params.List[1].Type),
				Output: client.text(f.Type.Results.List[0].Type),
			}
		}
	}
	return methods
}

// valueType returns the Go type expression of the Result field on the struct named name.
func (types goFile) valueType(name string) (string, error) {
	named := map[string]ast.Expr{}
	for _, decl := range types.Decls {
		if d, ok := decl.(*ast.GenDecl); ok && d.Tok == token.TYPE {
			for _, spec := range d.Specs {
				t := spec.(*ast.TypeSpec)
				named[t.Name.Name] = t.Type
			}
		}
	}
	t := ast.Expr(ast.NewIdent(name))
	for {
		switch at := t.(type) {
		case *ast.StarExpr:
			t = at.X
			continue
		case *ast.Ident:
			if named[at.Name] != nil {
				t = named[at.Name]
				continue
			}
		}
		break
	}
	if out, ok := t.(*ast.StructType); ok {
		for _, field := range out.Fields.List {
			for _, id := range field.Names {
				if id.Name == "Result" {
					return types.text(field.Type), nil
				}
			}
		}
	}
	return "", fmt.Errorf("%s has no Result field", name)
}

// without returns the client without the methods in moved, and without events among its Tools.
func (client goFile) without(moved map[string]bool, events map[string]string) ([]byte, error) {
	client.Decls = slices.DeleteFunc(client.Decls, func(decl ast.Decl) bool {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			return d.Recv != nil && client.text(d.Recv.List[0].Type) == "Client" && moved[firstString(d.Body)]
		case *ast.GenDecl:
			if v, ok := d.Specs[0].(*ast.ValueSpec); ok && v.Names[0].Name == "Tools" {
				tools := v.Values[0].(*ast.CompositeLit)
				tools.Elts = slices.DeleteFunc(tools.Elts, func(tool ast.Expr) bool { return events[firstString(tool)] != "" })
			}
		}
		return false
	})
	var out bytes.Buffer
	fmt.Fprintf(&out, "// %s\n\n", header)
	err := format.Node(&out, client.set, client.File)
	return out.Bytes(), err
}

// withoutMethod returns the tools that callers in Go or Python cannot name, because their name is taken there.
func withoutMethod(tools []string) ([]string, error) {
	goClient, python := slotFiles{TargetGo, map[string][]byte{}, map[string]string{}}, slotFiles{TargetPy, map[string][]byte{}, map[string]string{}}
	declared := make([]Tool, len(tools))
	for i, name := range tools {
		declared[i] = Tool{Name: name, Input: json.RawMessage(`{"type":"object"}`)}
	}
	if err := errors.Join(goClient.add("app", "app", "the tools", declared), python.add("app", "app", "the tools", declared)); err != nil {
		return nil, err
	}
	client, goErr := parsedGo(goClient.files["app/client.go"])
	names, pythonErr := python.pythonNames("app")
	if err := errors.Join(goErr, pythonErr); err != nil {
		return nil, err
	}
	methods := client.methods()
	return slices.DeleteFunc(tools, func(tool string) bool { return methods[tool].Name != "" && names[tool] != "" }), nil
}

// goClient generates the Go client package for alias, unwrapping non-object outputs on Client and adding Connect,
// Watch<Name>, Start<Name>/<Name>Task, and <Name>Now/Subscribe<Name> directly on Client.
func (s slotFiles) goClient(pkg, alias string, contract *Contract) error {
	all := slices.Clone(contract.Tools)
	eventWire := map[string]string{}
	eventKeys := make([]string, 0, len(contract.Events))
	for _, e := range contract.Events {
		key := e.Name
		for eventWire[key] != "" || slices.ContainsFunc(contract.Tools, func(t Tool) bool { return t.Name == key }) {
			key += "_event"
		}
		eventWire[key] = e.Name
		eventKeys = append(eventKeys, key)
		all = append(all, Tool{Name: key, Input: e.Input, Output: e.Payload})
	}
	if err := s.add(pkg, alias, "the tools of alias "+alias, all); err != nil {
		return err
	}
	client, clientErr := parsedGo(s.files[pkg+"/client.go"])
	types, typesErr := parsedGo(s.files[pkg+"/types.go"])
	if err := errors.Join(clientErr, typesErr); err != nil {
		return fmt.Errorf("the tools of alias %s: %w", alias, err)
	}
	methods := client.methods()
	moved := map[string]bool{}
	data := struct {
		Package, Alias                  string
		NeedVoid, Validate              bool
		Unwrapped, Tasks, Reads, Events []goFunction
	}{Package: client.Name.Name, Alias: alias}

	toolMethodNames := map[string]bool{}
	for _, t := range contract.Tools {
		method := methods[t.Name]
		if method.Name == "" {
			continue
		}
		toolMethodNames[method.Name] = true
		switch t.Returns {
		case "void":
			method.Output, method.Void = "struct{}", true
		case "value":
			result, err := types.valueType(method.Output)
			if err != nil {
				return fmt.Errorf("the tools of alias %s: %w", alias, err)
			}
			method.Output, method.Struct = result, method.Output
		}
		if method.Output != methods[t.Name].Output {
			data.Unwrapped, moved[t.Name] = append(data.Unwrapped, method), true
		}
		if contract.Tasks {
			data.Tasks = append(data.Tasks, method)
		}
		if t.readOnly() {
			data.Reads = append(data.Reads, method)
		}
		data.NeedVoid = data.NeedVoid || method.Void && (contract.Tasks || t.readOnly())
	}
	for _, key := range eventKeys {
		moved[key] = true
		method := methods[key]
		if method.Name == "" {
			continue
		}
		wire := eventWire[key]
		if orig := methods[wire]; key != wire && orig.Name != "" && !toolMethodNames[orig.Name+"Now"] && !toolMethodNames["Subscribe"+orig.Name] {
			method.Name = orig.Name
		}
		method.Wire = wire
		data.Events = append(data.Events, method)
	}
	if len(moved) > 0 {
		var err error
		if s.files[pkg+"/client.go"], err = client.without(moved, eventWire); err != nil {
			return fmt.Errorf("the tools of alias %s: %w", alias, err)
		}
	}
	const unmarshal = "\tif json.Unmarshal(data, &output) != nil {"
	if before, after, ok := bytes.Cut(s.files[pkg+"/client.go"], []byte(unmarshal)); ok {
		s.files[pkg+"/client.go"] = slices.Concat(before, []byte("\tif err := validateOutput(name, data); err != nil {\n\t\treturn nil, output, err\n\t}\n"+unmarshal), after)
		data.Validate = true
	} else if bytes.Contains(s.files[pkg+"/client.go"], []byte("func structured[")) {
		return fmt.Errorf("the tools of alias %s: unexpected structured decoder in generated client", alias)
	}

	file := pkg + "/functions.go"
	s.write(file, goFunctions, data)
	source, err := format.Source(s.files[file])
	if err != nil {
		return fmt.Errorf("the tools of alias %s: %w", alias, err)
	}
	s.files[file] = source
	return nil
}
