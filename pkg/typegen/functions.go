package typegen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	functionKey = "sh.holon/fn"
	effectRead  = "read"
	// cursorArgument is the argument of an event source that says where to resume.
	cursorArgument = "since"
)

// A function is what an app declares of a function that callers other than a plain call rely on: Task if it can be started
// as a task, and Now if it is an event source. Effect is "read" for a read, which can be watched, a non-read effect when it
// contradicts readOnlyHint, and empty otherwise.
//
// A contract carries it in the tool's annotations, since released CLIs refuse a tool with a member they do not know.
type function struct {
	Effect string `json:"effect,omitempty"`
	Task   bool   `json:"task,omitempty"`
	Now    bool   `json:"now,omitempty"`
}

func members(annotations json.RawMessage) map[string]json.RawMessage {
	var found map[string]json.RawMessage
	if json.Unmarshal(annotations, &found) != nil || found == nil {
		return map[string]json.RawMessage{}
	}
	return found
}

func (t Tool) function() (f function) {
	_ = json.Unmarshal(members(t.Annotations)[functionKey], &f)
	return f
}

func (t Tool) hasFunction() bool { _, ok := members(t.Annotations)[functionKey]; return ok }

func (t Tool) readOnly() (hint bool) {
	_ = json.Unmarshal(members(t.Annotations)["readOnlyHint"], &hint)
	return hint
}

// annotated returns annotations with f in place of any function they name.
func annotated(annotations json.RawMessage, f function) json.RawMessage {
	hints := members(annotations)
	if _, named := hints[functionKey]; !named && f == (function{}) {
		return annotations
	}
	delete(hints, functionKey)
	if f != (function{}) {
		hints[functionKey] = json.RawMessage(encoded(f))
	}
	return json.RawMessage(encoded(hints))
}

func (c *Contract) functions(has func(function) bool) map[string]bool {
	names := map[string]bool{}
	for _, t := range c.Tools {
		if has(t.function()) {
			names[t.Name] = true
		}
	}
	return names
}

func isTask(f function) bool   { return f.Task }
func isRead(f function) bool   { return f.Effect == effectRead }
func isSource(f function) bool { return isRead(f) && f.Now }

func lookup(doc any, pointer string) any {
	for _, name := range strings.Split(pointer, "/") {
		within, _ := doc.(map[string]any)
		doc = within[strings.NewReplacer("~1", "/", "~0", "~").Replace(name)]
	}
	return doc
}

// pointed follows the references of a schema to the definitions of its own document.
func pointed(document, schema any) map[string]any {
	for range 100 {
		at, _ := schema.(map[string]any)
		if ref, _ := at["$ref"].(string); strings.HasPrefix(ref, "#/") {
			schema = lookup(document, ref[2:])
			continue
		}
		return at
	}
	return nil
}

func listProperty(output any) (propName string, list map[string]any, err error) {
	props, _ := pointed(output, output)["properties"].(map[string]any)
	count := 0
	for name, property := range props {
		c := pointed(output, property)
		types, _ := c["type"].([]any)
		if c["type"] == "array" || slices.Contains(types, any("array")) {
			propName, list, count = name, c, count+1
		}
	}
	if count != 1 {
		return "", nil, fmt.Errorf("output must hold exactly one list, not %d", count)
	}
	return propName, list, nil
}

// stripCursor removes cursorArgument from properties and required through local $refs and allOf branches.
func stripCursor(doc, schema any, seen map[string]bool) bool {
	at, ok := schema.(map[string]any)
	if !ok {
		return false
	}
	props, _ := at["properties"].(map[string]any)
	_, stripped := props[cursorArgument]
	delete(props, cursorArgument)
	if req, ok := at["required"].([]any); ok {
		if kept := slices.DeleteFunc(req, func(v any) bool { return v == cursorArgument }); len(kept) != len(req) {
			stripped = true
			if len(kept) == 0 {
				delete(at, "required")
			} else {
				at["required"] = kept
			}
		}
	}
	if ref, _ := at["$ref"].(string); strings.HasPrefix(ref, "#/") {
		if _, visited := seen[ref]; !visited {
			seen[ref] = false
			seen[ref] = stripCursor(doc, lookup(doc, ref[2:]), seen)
		}
		stripped = stripped || seen[ref]
	}
	if branches, ok := at["allOf"].([]any); ok {
		if kept := slices.DeleteFunc(slices.Clone(branches), func(b any) bool {
			if !stripCursor(doc, b, seen) {
				return false
			}
			stripped = true
			t := pointed(doc, b)
			p, ok := t["properties"].(map[string]any)
			return ok && len(p) == 0 && (len(t) == 1 || len(t) == 2 && t["type"] == "object")
		}); len(kept) > 0 {
			at["allOf"] = kept
		}
	}
	return stripped
}

// event describes the event of a source as a server's events/list does: a subscriber passes the function's arguments
// without the cursor, and each occurrence is an item of the one list that the function returns.
func (t Tool) event() (Event, error) {
	input, err := jsonschema.UnmarshalJSON(bytes.NewReader(t.Input))
	if err != nil {
		return Event{}, fmt.Errorf("tool %s: %w", t.Name, err)
	}
	stripCursor(input, input, map[string]bool{})
	output, _ := jsonschema.UnmarshalJSON(bytes.NewReader(t.Output))
	_, list, err := listProperty(output)
	if err != nil {
		return Event{}, fmt.Errorf("tool %s is an event source, so its %w", t.Name, err)
	}
	active, cyclic := map[string]bool{}, map[string]bool{}
	var inline func(any)
	inline = func(v any) {
		eachSchema(v, func(s map[string]any) {
			ref, _ := s["$ref"].(string)
			if !strings.HasPrefix(ref, "#/") || strings.HasPrefix(ref, "#/$defs/") || strings.HasPrefix(ref, "#/definitions/") || cyclic[ref] {
				return
			}
			if active[ref] || len(active) >= 100 {
				cyclic[ref] = true
				return
			}
			if target, ok := lookup(output, ref[2:]).(map[string]any); ok {
				copied := maps.Clone(target)
				active[ref] = true
				inline(copied)
				delete(active, ref)
				delete(s, "$ref")
				maps.Copy(copied, s)
				maps.Copy(s, copied)
			}
		})
	}
	item, _ := list["items"].(map[string]any)
	payload := map[string]any{}
	maps.Copy(payload, item)
	inline(payload)
	outMap, _ := output.(map[string]any)
	for _, key := range []string{"$defs", "definitions"} {
		if src, ok := outMap[key].(map[string]any); ok && len(src) > 0 {
			own, _ := payload[key].(map[string]any)
			dst := maps.Clone(src)
			maps.Copy(dst, own)
			payload[key] = dst
		}
	}
	inline(payload)
	return Event{Name: t.Name, Input: json.RawMessage(encoded(input)), Payload: json.RawMessage(encoded(payload))}, nil
}

// addSources adds the event of each source, in place of one that the server lists by the same name. An app that runs by
// itself lists none, because Holon's endpoint serves them.
func (c *Contract) addSources() error {
	sources := c.functions(isSource)
	c.Events = slices.DeleteFunc(c.Events, func(e Event) bool { return sources[e.Name] })
	for _, t := range c.Tools {
		if sources[t.Name] {
			event, err := t.event()
			if err != nil {
				return err
			}
			c.Events = append(c.Events, event)
		}
	}
	return nil
}

var (
	pythonMethods   = regexp.MustCompile(`(?m)^_METHODS: .* = (\{.*\})$`)
	pythonMethod    = regexp.MustCompile(`(?m)^    async def \w+\(self, /.*$`)
	pythonArguments = regexp.MustCompile(`Unpack\[(\w+)\]`)
	pythonImports   = regexp.MustCompile(`(?m)^from `)
	// flong writes _typing.NotRequired[_builtins.str] or _builtins.str for an app with a function named like a type, such as list.
	pythonCursor = regexp.MustCompile(`(?m)(^    ` + cursorArgument + `: |"` + cursorArgument + `": )(?:(?:_typing\.)?NotRequired\[((?:_builtins\.)?str)\]|(?:_typing\.)?Union\[(?:((?:_builtins\.)?str), None|None, ((?:_builtins\.)?str))\]|((?:_builtins\.)?str))([,}\n]|$)`)
)

// pythonNames returns the method that flong wrote for each tool of a package. A tool whose name is taken has none.
func (s slotFiles) pythonNames(pkg string) (methods map[string]string, err error) {
	found := pythonMethods.FindSubmatch(s.files[pkg+"/"+pythonModule])
	if found == nil {
		return nil, fmt.Errorf("%s has no table of its methods", pkg)
	}
	return methods, json.Unmarshal(found[1], &methods)
}

// resumable returns the arguments of an event source in a type of their own, whose cursor may be None as well. A subscriber
// that has not saved one yet passes None, and the runtime sends none then. Other functions may share the arguments' type,
// and their servers refuse a null.
func resumable(stub, arguments string) string {
	declared := regexp.MustCompile(`(?m)^(?:class ` + arguments + `\((?:_typing\.)?TypedDict\):\n(?:(?:    .+)?\n)+|` + arguments + ` = (?:_typing\.)?TypedDict\("` + arguments + `", .+(?:\n|$))`).FindString(stub)
	named := strings.Replace(strings.Replace(declared, arguments, "_"+arguments, 1), `TypedDict("`+arguments, `TypedDict("_`+arguments, 1)
	prefix := ""
	if strings.Contains(declared, "_typing.TypedDict") {
		prefix = "_typing."
	}
	if copied := pythonCursor.ReplaceAllString(named, "${1}"+prefix+"NotRequired["+prefix+"Union[${2}${3}${4}${5}, None]]${6}"); copied != named {
		return strings.TrimRight(copied, "\n") + "\n"
	}
	return ""
}

// pythonMarks gives each function of an app a parameter whose holon.client type says what the function is, which start,
// task, watch and subscribe ask for. A call passes nothing for it. The mark is not in the type that the function returns,
// since type checkers report a forgotten await only of a plain coroutine.
func (s slotFiles) pythonMarks(pkg, alias string, contract *Contract) error {
	methods, err := s.pythonNames(pkg)
	if err != nil {
		return err
	}
	sources, rows := contract.functions(isSource), map[string]string{}
	var events []Tool
	for _, e := range contract.Events {
		if sources[e.Name] {
			events = append(events, Tool{Name: e.Name, Input: e.Input, Output: e.Payload})
		}
	}
	if len(events) != 0 {
		if err := s.add(pkg+"/events", alias, "the events of alias "+alias, events); err != nil {
			return err
		}
		if rows, err = s.pythonNames(pkg + "/events"); err != nil {
			return err
		}
	}
	marked, imported := map[string]Tool{}, map[string]bool{}
	for _, t := range contract.Tools {
		if method, f := methods[t.Name], t.function(); method != "" && (f.Task || isRead(f)) {
			marked[method] = t
		}
	}
	resumed, stub := map[string]string{}, pkg+"/"+pythonModule+"i"
	original := string(s.files[stub])
	text := pythonMethod.ReplaceAllStringFunc(original, func(line string) string {
		head, tail, _ := strings.Cut(line, ", /")
		t, ok := marked[head[len("    async def "):len(head)-len("(self")]]
		if !ok {
			return line
		}
		var marks []string
		mark := func(name string) string {
			imported[name] = true
			return "_" + name
		}
		f, rest := t.function(), ", /"+tail
		if isRead(f) {
			marks = append(marks, mark("ReadMark"))
		}
		if f.Task {
			marks = append(marks, mark("TaskMark"))
		}
		parameters := ", _: " + strings.Join(marks, " | ") + " = ..."
		if row := rows[t.Name]; row != "" {
			parameters += ", _event: " + mark("EventMark") + "[_Events." + row + "] = ..."
			if arguments := pythonArguments.FindStringSubmatch(rest); arguments != nil {
				if _, done := resumed[arguments[1]]; !done {
					resumed[arguments[1]] = resumable(original, arguments[1])
				}
				if resumed[arguments[1]] != "" {
					rest = pythonArguments.ReplaceAllString(rest, "Unpack[_$1]")
				}
			}
		}
		return head + parameters + rest
	})
	if len(imported) == 0 {
		if len(marked) != 0 {
			return fmt.Errorf("%s declares none of its methods", stub)
		}
		return nil
	}
	var names []string
	for _, name := range slices.Sorted(maps.Keys(imported)) {
		names = append(names, name+" as _"+name)
	}
	imports := "from holon.client import " + strings.Join(names, ", ") + "\n"
	if len(events) != 0 {
		imports += "from .events import Outputs as _Events\n"
	}
	at := 0
	for _, m := range pythonImports.FindAllStringIndex(text, -1) {
		if !strings.HasPrefix(text[m[0]:], "from __future__ ") {
			at = m[0]
			break
		}
		if nl := strings.IndexByte(text[m[1]:], '\n'); nl >= 0 {
			at = m[1] + nl + 1
		}
	}
	if at == 0 {
		for rest := text; strings.HasPrefix(rest, "#") || strings.HasPrefix(rest, "\n"); {
			_, rest, _ = strings.Cut(rest, "\n")
			at = len(text) - len(rest)
		}
	}
	text = text[:at] + imports + text[at:]
	for _, arguments := range slices.Sorted(maps.Keys(resumed)) {
		if resumed[arguments] != "" {
			text += "\n" + resumed[arguments]
		}
	}
	s.files[stub] = []byte(text)
	return nil
}

type goFunction struct{ Name, Input, Output, Row string }

var goFunctions = parseTemplate(`package {{.Package}}

import (
	"context"
	{{if .Reads}}"iter"{{end}}

	holon "`+GoRuntimeModule+`"
	{{if .MCP}}"github.com/modelcontextprotocol/go-sdk/mcp"{{end}}
)

// plain gives the runtime a typed call that it can make with a Caller of its own.
func plain[Input, Output any](method func(Client, context.Context, Input) (Output, error)) func(context.Context, holon.ToolCaller, Input) (Output, error) {
	return func(ctx context.Context, caller holon.ToolCaller, input Input) (Output, error) {
		return method(Client{Caller: caller}, ctx, input)
	}
}
{{with .Tasks}}
// Tasks starts the server's task functions, whose work goes on after the caller leaves. Caller is a session from
// holon.Connect.
type Tasks struct {
	Caller Caller
}
{{range .}}
func (t Tasks) {{.Name}}() holon.TaskFunc[{{.Input}}, {{.Output}}] {
	return holon.NewTaskFunc(t.Caller, plain(Client.{{.Name}}))
}
{{end}}{{end}}{{with .Reads}}
// Watches calls the server's reads again whenever the server says that something changed, and yields each new answer.
// Caller is a session from holon.Connect.
type Watches struct {
	Caller Caller
}
{{range .}}
func (w Watches) {{.Name}}(ctx context.Context, input {{.Input}}) iter.Seq2[{{.Output}}, error] {
	return holon.Watch(ctx, w.Caller, plain(Client.{{.Name}}), input)
}
{{end}}{{end}}{{with .Sources}}
// Events subscribes to the server's event sources, from the Since of the input or else from now. Caller is a session from
// holon.Connect.
type Events struct {
	Caller Caller
}
{{range .}}
func (e Events) {{.Name}}(ctx context.Context, input {{.Input}}) (*holon.Subscription[{{.Row}}], error) {
	return holon.Subscribe[{{.Row}}](ctx, e.Caller, plain(Client.{{.Name}}), input)
}
{{end}}{{end}}`, encoded)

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

// methods returns the Client method that flong wrote for each tool of a package.
func (client goFile) methods() map[string]goFunction {
	methods := map[string]goFunction{}
	for _, decl := range client.Decls {
		f, ok := decl.(*ast.FuncDecl)
		if !ok || f.Recv == nil || client.text(f.Recv.List[0].Type) != "Client" || f.Body == nil || len(f.Type.Params.List) < 2 || f.Type.Results == nil {
			continue
		}
		ast.Inspect(f.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && len(call.Args) >= 3 {
				fn := call.Fun
				if idx, ok := fn.(*ast.IndexExpr); ok {
					fn = idx.X
				}
				if id, ok := fn.(*ast.Ident); ok && (id.Name == "call" || id.Name == "structured") {
					if lit, ok := call.Args[2].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						tool, _ := strconv.Unquote(lit.Value)
						methods[tool] = goFunction{Name: f.Name.Name, Input: client.text(f.Type.Params.List[1].Type), Output: client.text(f.Type.Results.List[0].Type)}
						return false
					}
				}
			}
			return true
		})
	}
	return methods
}

// named returns the types that a file declares.
func (f goFile) named() map[string]ast.Expr {
	named := map[string]ast.Expr{}
	for _, decl := range f.Decls {
		if d, ok := decl.(*ast.GenDecl); ok && d.Tok == token.TYPE {
			for _, spec := range d.Specs {
				t := spec.(*ast.TypeSpec)
				named[t.Name.Name] = t.Type
			}
		}
	}
	return named
}

// row returns the type of the items in the list property of the output named name.
func (types goFile) row(name, property string, named map[string]ast.Expr) (string, error) {
	underlying := func(t ast.Expr) ast.Expr {
		for range 100 {
			switch at := t.(type) {
			case *ast.StarExpr:
				t = at.X
			case *ast.Ident:
				if named[at.Name] == nil {
					return t
				}
				t = named[at.Name]
			default:
				return t
			}
		}
		return nil
	}
	if output, ok := underlying(ast.NewIdent(name)).(*ast.StructType); ok {
		for _, field := range output.Fields.List {
			if field.Tag != nil {
				raw, _ := strconv.Unquote(field.Tag.Value)
				tag, ok := reflect.StructTag(raw).Lookup("json")
				if fieldName, _, _ := strings.Cut(tag, ","); ok && tag != "-" && fieldName == property {
					if list, ok := underlying(field.Type).(*ast.ArrayType); ok {
						return types.text(list.Elt), nil
					}
				}
			}
		}
	}
	return "", fmt.Errorf("%s holds no list property %q", name, property)
}

// goAbilities writes a client for each thing a caller can do with an app's functions beyond a plain call.
func (s slotFiles) goAbilities(pkg string, contract *Contract) error {
	if len(contract.functions(func(f function) bool { return f.Task || isRead(f) })) == 0 {
		return nil
	}
	client, err := parsedGo(s.files[pkg+"/client.go"])
	if err != nil {
		return err
	}
	var types goFile
	var named map[string]ast.Expr
	data := struct {
		Package               string
		MCP                   bool
		Tasks, Reads, Sources []goFunction
	}{Package: client.Name.Name}
	methods := client.methods()
	for _, t := range contract.Tools {
		f, method := t.function(), methods[t.Name]
		if method.Name == "" || (!f.Task && !isRead(f)) {
			continue
		}
		data.MCP = data.MCP || strings.Contains(method.Output, "mcp.")
		if f.Task {
			data.Tasks = append(data.Tasks, method)
		}
		if isRead(f) {
			data.Reads = append(data.Reads, method)
		}
		if isSource(f) {
			if named == nil {
				if types, err = parsedGo(s.files[pkg+"/types.go"]); err != nil {
					return err
				}
				named = types.named()
			}
			output, _ := jsonschema.UnmarshalJSON(bytes.NewReader(t.Output))
			propName, _, err := listProperty(output)
			if err != nil {
				return fmt.Errorf("tool %s is an event source, so its %w", t.Name, err)
			}
			row, err := types.row(method.Output, propName, named)
			if err != nil {
				return err
			}
			for method.Row = method.Name + "Row"; named[method.Row] != nil; {
				method.Row += "_"
			}
			named[method.Row] = &ast.BadExpr{}
			// Declared beside the output, whose imports the row's type needs too.
			s.files[pkg+"/types.go"] = fmt.Appendf(s.files[pkg+"/types.go"], "\ntype %s = %s\n", method.Row, row)
			data.Sources = append(data.Sources, method)
		}
	}
	if len(data.Tasks)+len(data.Reads)+len(data.Sources) == 0 {
		return nil
	}
	file := pkg + "/functions.go"
	s.write(file, goFunctions, data)
	source, err := format.Source(s.files[file])
	s.files[file] = source
	return err
}
