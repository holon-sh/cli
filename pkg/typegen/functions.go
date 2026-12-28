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
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	functionKey = "sh.holon/fn"
	effectRead  = "read"
)

// A function is what an app declares of a function that callers other than a plain call rely on: Task if it starts a task,
// and Effect "read" for a read, which can be watched if it is no task, and empty otherwise.
//
// A contract carries it in the tool's annotations, since released CLIs refuse a tool with a member they do not know.
type function struct {
	Effect string `json:"effect,omitempty"`
	Task   bool   `json:"task,omitempty"`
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

func isTask(f function) bool { return f.Task }
func isRead(f function) bool { return f.Effect == effectRead && !f.Task }

var (
	pythonMethods    = regexp.MustCompile(`(?m)^_METHODS: .* = (\{.*\})$`)
	pythonDefSig     = regexp.MustCompile(`(?m)^    async def (\w+)\(self, /, ([^)]*)\) -> ([^:\n]+):`)
	pythonImports    = regexp.MustCompile(`(?m)^(?:import|from) `)
	pythonUnpackType = regexp.MustCompile(`(?:_typing\.)?Unpack\[(\w+)\]`)
)

// pythonNames returns the method that flong wrote for each tool of a package. A tool whose name is taken has none.
func (s slotFiles) pythonNames(pkg string) (methods map[string]string, err error) {
	found := pythonMethods.FindSubmatch(s.files[pkg+"/"+pythonModule])
	if found == nil {
		return nil, fmt.Errorf("%s has no table of its methods", pkg)
	}
	return methods, json.Unmarshal(found[1], &methods)
}

type pythonMethodSig struct {
	name   string
	params []string
	ret    string
}

func parsePythonClass(stub, className string) (preamble string, sigs []pythonMethodSig, err error) {
	preamble, body, ok := strings.Cut(stub, "\nclass "+className+":\n")
	if !ok {
		return "", nil, fmt.Errorf("class %s not found in stub", className)
	}
	byName := map[string]int{}
	for _, m := range pythonDefSig.FindAllStringSubmatch(body, -1) {
		name, params, ret := m[1], m[2], strings.TrimSpace(m[3])
		if idx, exists := byName[name]; exists {
			sigs[idx].params = append(sigs[idx].params, params)
		} else {
			byName[name] = len(sigs)
			sigs = append(sigs, pythonMethodSig{name: name, params: []string{params}, ret: ret})
		}
	}
	return preamble + "\n", sigs, nil
}

func pythonTypedDictField(preamble, className, field string) (string, bool) {
	for range 8 {
		alias := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(className) + `: (?:_typing\.)?TypeAlias = (\w+)\n`).FindStringSubmatch(preamble)
		if alias == nil {
			break
		}
		className = alias[1]
	}
	header := regexp.MustCompile(`(?m)^class ` + regexp.QuoteMeta(className) + `\([^)\n]*TypedDict[^)\n]*\):\n`).FindStringIndex(preamble)
	if header == nil {
		functional := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(className) + ` = (?:_typing\.)?TypedDict\("` + regexp.QuoteMeta(className) + `", \{[^}\n]*"` + regexp.QuoteMeta(field) + `": ([^,}\n]+)`).FindStringSubmatch(preamble)
		if functional == nil {
			return "", false
		}
		return strings.TrimSpace(functional[1]), true
	}
	inDoc := false
	for line := range strings.Lines(preamble[header[1]:]) {
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(trimmed, "    ") {
			break
		}
		inner := trimmed[4:]
		if strings.HasPrefix(inner, `"""`) {
			if !inDoc && len(inner) >= 6 && strings.HasSuffix(inner, `"""`) {
				continue
			}
			inDoc = !inDoc
			continue
		}
		if inDoc {
			if strings.HasSuffix(inner, `"""`) {
				inDoc = false
			}
			continue
		}
		if typ, ok := strings.CutPrefix(inner, field+": "); ok {
			return strings.TrimSpace(typ), true
		}
	}
	return "", false
}

func prependPythonImports(source string, lines []string) string {
	var add []string
	for _, line := range lines {
		if !strings.Contains(source, line) && !slices.Contains(add, line) {
			add = append(add, line)
		}
	}
	if len(add) == 0 {
		return source
	}
	block := strings.Join(add, "\n") + "\n"
	if at := pythonImports.FindStringIndex(source); at != nil {
		return source[:at[0]] + block + source[at[0]:]
	}
	return block + source
}

func replacePythonOutputs(source string, replacements map[string]string) string {
	before, after, ok := strings.Cut(source, "\nclass Outputs:\n")
	if !ok {
		return source
	}
	body, tail, hasTail := strings.Cut(after, "\nclass ")
	for method, typ := range replacements {
		re := regexp.MustCompile(`(?m)^(    ` + regexp.QuoteMeta(method) + `: (?:_typing\.)?TypeAlias = ).+$`)
		body = re.ReplaceAllString(body, "${1}"+typ)
	}
	if hasTail {
		tail = "\nclass " + tail
	}
	return before + "\nclass Outputs:\n" + body + tail
}

func writePythonOverloads(buf *strings.Builder, prefix, ret string, params []string) {
	for _, p := range params {
		if len(params) > 1 {
			buf.WriteString("    @_typing.overload\n")
		}
		fmt.Fprintf(buf, "    %s(self, /, %s) -> %s: ...\n", prefix, p, ret)
	}
}

// pythonClient rewrites a flong-generated Python package's stubs (and Outputs aliases) to expose unwrapped return types,
// callable tool descriptors (.prepare, .watch, .start/.task), and standalone events from contract.Events.
func (s slotFiles) pythonClient(pkg, alias, className string, contract *Contract, own bool) (map[string]pythonEvent, error) {
	methods, err := s.pythonNames(pkg)
	if err != nil {
		return nil, err
	}
	byMethod := map[string]Tool{}
	for _, t := range contract.Tools {
		if m := methods[t.Name]; m != "" {
			byMethod[m] = t
		}
	}
	stubPath := pkg + "/" + pythonModule + "i"
	preamble, toolSigs, err := parsePythonClass(string(s.files[stubPath]), className)
	if err != nil {
		return nil, err
	}

	var (
		holonImports           = map[string]bool{}
		stubOutputs, pyOutputs = map[string]string{}, map[string]string{}
		valueAliases, attrs    []string
		clientImports, fromDot []string
		body                   strings.Builder
		taken                  = map[string]bool{}
		emittedEvents          = map[string]pythonEvent{}
	)
	for _, sig := range toolSigs {
		taken[sig.name] = true
	}
	if !own && len(contract.Events) > 0 {
		if err := s.add(pkg+"/events", alias, "the events of alias "+alias, contract.lists()[eventKind]); err != nil {
			return nil, err
		}
		eventsClass := string(pythonClass.FindSubmatch(s.files[pkg+"/events/"+pythonModule])[1])
		evMethods, err := s.pythonNames(pkg + "/events")
		if err != nil {
			return nil, err
		}
		eventByMethod := map[string]Event{}
		for _, e := range contract.Events {
			if m := evMethods[e.Name]; m != "" {
				eventByMethod[m] = e
			}
		}
		eventsPreamble, eventSigs, err := parsePythonClass(string(s.files[pkg+"/events/"+pythonModule+"i"]), eventsClass)
		if err != nil {
			return nil, err
		}
		for _, sig := range eventSigs {
			ev := eventByMethod[sig.name]
			emittedEvents[sig.name] = pythonEvent{Name: ev.Name, PayloadSchema: relaxSchema(ev.Payload)}
			holonImports["Subscription as _Subscription"] = true
			params := make([]string, len(sig.params))
			variantHasSince := make([]bool, len(sig.params))
			totalDefs := 0
			for i, p := range sig.params {
				if m := pythonUnpackType.FindStringSubmatch(p); m != nil {
					_, variantHasSince[i] = pythonTypedDictField(eventsPreamble, m[1], "since")
				} else if strings.Contains(p, "**") {
					variantHasSince[i] = true
				}
				if variantHasSince[i] {
					totalDefs++
				} else {
					totalDefs += 2
				}
				p = pythonUnpackType.ReplaceAllString(p, "_typing.Unpack[_events.$1]")
				params[i] = strings.ReplaceAll(p, "**arguments: object", "**arguments: _builtins.object")
			}
			fmt.Fprintf(&body, "\nclass _Event_%s:\n", sig.name)
			writePythonOverloads(&body, "async def now", "_builtins.str", params)
			overloaded := totalDefs > 1
			subRet := "_Subscription[_events.Outputs." + sig.name + "]"
			for i, p := range params {
				if overloaded {
					body.WriteString("    @_typing.overload\n")
				}
				if variantHasSince[i] {
					fmt.Fprintf(&body, "    def subscribe(self, _cursor: _builtins.str, /, %s) -> %s: ...\n", p, subRet)
				} else {
					fmt.Fprintf(&body, "    def subscribe(self, since: _builtins.str, /, %s) -> %s: ...\n", p, subRet)
					body.WriteString("    @_typing.overload\n")
					fmt.Fprintf(&body, "    def subscribe(self, /, *, since: _builtins.str, %s) -> %s: ...\n", p, subRet)
				}
			}
			if !taken[sig.name] {
				attrs = append(attrs, fmt.Sprintf("    %s: _Event_%s\n", sig.name, sig.name))
			}
		}
		if len(emittedEvents) == 0 {
			maps.DeleteFunc(s.files, func(path string, _ []byte) bool { return strings.HasPrefix(path, pkg+"/events/") })
		}
	}
	for _, sig := range toolSigs {
		tool := byMethod[sig.name]
		out, stubOut := sig.ret, ""
		switch tool.Returns {
		case "void":
			out, stubOut = "None", "None"
		case "text":
			out, stubOut = "_builtins.str", "_builtins.str"
			clientImports = append(clientImports, "import builtins as _builtins")
		case "file":
			out, stubOut = "_File", "_File"
			holonImports["File as _File"] = true
			clientImports = append(clientImports, "from holon.app import File as _File")
		case "value":
			valType, ok := pythonTypedDictField(preamble, sig.ret, "result")
			if !ok {
				return nil, fmt.Errorf("%s has no result field", sig.ret)
			}
			out, stubOut = valType, "_Out_"+sig.name
			valueAliases = append(valueAliases, fmt.Sprintf("%s: _typing.TypeAlias = %s\n", stubOut, valType))
			fromDot = append(fromDot, stubOut)
		}
		if stubOut != "" {
			stubOutputs[sig.name], pyOutputs[sig.name] = stubOut, out
		}
		holonImports["ToolCall as _ToolCall"] = true
		if own {
			fmt.Fprintf(&body, "\nclass _Own_%s:\n", sig.name)
			writePythonOverloads(&body, "def prepare", "_ToolCall["+out+"]", sig.params)
			attrs = append(attrs, fmt.Sprintf("    %s: _Own_%s\n", sig.name, sig.name))
			continue
		}
		f := tool.function()
		if _, alsoEvent := emittedEvents[sig.name]; alsoEvent {
			fmt.Fprintf(&body, "\nclass _Fn_%s(_Event_%s):\n", sig.name, sig.name)
		} else {
			fmt.Fprintf(&body, "\nclass _Fn_%s:\n", sig.name)
		}
		writePythonOverloads(&body, "async def __call__", out, sig.params)
		writePythonOverloads(&body, "def prepare", "_ToolCall["+out+"]", sig.params)
		if isRead(f) {
			holonImports["WatchStream as _WatchStream"] = true
			writePythonOverloads(&body, "def watch", "_WatchStream["+out+"]", sig.params)
		}
		if isTask(f) {
			holonImports["Task as _Task"] = true
			writePythonOverloads(&body, "async def start", "_Task["+out+"]", sig.params)
			fmt.Fprintf(&body, "    def task(self, id: _builtins.str, /) -> _Task[%s]: ...\n", out)
		}
		attrs = append(attrs, fmt.Sprintf("    %s: _Fn_%s\n", sig.name, sig.name))
	}

	hasFile := holonImports["File as _File"]
	if strings.Contains(preamble, "File as _File") {
		delete(holonImports, "File as _File")
	}
	stubImports := []string{"import builtins as _builtins", "import typing as _typing"}
	if len(holonImports) > 0 {
		stubImports = append(stubImports, "from holon.app import "+strings.Join(slices.Sorted(maps.Keys(holonImports)), ", "))
	}
	if len(emittedEvents) > 0 {
		stubImports = append(stubImports, "from . import events as _events")
	}

	var outStub strings.Builder
	outStub.WriteString(prependPythonImports(preamble, stubImports))
	if len(valueAliases) > 0 {
		outStub.WriteString("\n" + strings.Join(valueAliases, ""))
	}
	outStub.WriteString(body.String())
	fmt.Fprintf(&outStub, "\nclass %s:\n", className)
	if !own {
		outStub.WriteString("    def __init__(self, caller: Caller) -> None: ...\n")
	}
	if len(attrs) == 0 && own {
		outStub.WriteString("    pass\n")
	}
	outStub.WriteString(strings.Join(attrs, ""))
	s.files[stubPath] = []byte(outStub.String())

	if len(stubOutputs) > 0 {
		if len(fromDot) > 0 {
			clientImports = append(clientImports, "from . import "+strings.Join(fromDot, ", "))
		}
		clientPath, pyPath := pkg+"/client.pyi", pkg+"/"+pythonModule
		s.files[clientPath] = []byte(replacePythonOutputs(prependPythonImports(string(s.files[clientPath]), clientImports), stubOutputs))
		pyMod := string(s.files[pyPath])
		if hasFile {
			pyMod = prependPythonImports(pyMod, []string{"from holon.app import File as _File"})
		}
		s.files[pyPath] = []byte(replacePythonOutputs(pyMod, pyOutputs))
	}
	return emittedEvents, nil
}

type goFunction struct {
	Name, Wire, Input, Output string
	Void                      bool
}

var goFunctions = parseTemplate(`package {{.Package}}

import (
	"cmp"
	"context"
	{{if or .JSON .Tasks .Events}}"encoding/json"{{end}}
	{{if .NeedFileHelper}}"errors"{{end}}
	{{if or .Reads .Events}}"iter"{{end}}
	{{if or .Tasks .Events}}"reflect"{{end}}
	"strings"

	holon "`+GoRuntimeModule+`"
	{{if .Files}}files "`+GoRuntimeModule+`/files"{{end}}
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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
{{end}}{{if .NeedFileHelper}}
func fileFromResult(tool string, result *mcp.CallToolResult) (files.File, error) {
	got := files.Downloads(result)
	if len(got) == 0 {
		return files.File{}, errors.New(tool + ": no file in result")
	}
	return got[0], nil
}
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

func methodWire(body *ast.BlockStmt) string {
	var wire string
	ast.Inspect(body, func(n ast.Node) bool {
		if wire != "" {
			return false
		}
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			wire, _ = strconv.Unquote(lit.Value)
			return false
		}
		return true
	})
	return wire
}

// methods returns the Client method that flong wrote for each tool of a package.
func (client goFile) methods() map[string]goFunction {
	methods := map[string]goFunction{}
	for _, decl := range client.Decls {
		f, ok := decl.(*ast.FuncDecl)
		if !ok || f.Recv == nil || client.text(f.Recv.List[0].Type) != "Client" {
			continue
		}
		if tool := methodWire(f.Body); tool != "" {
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

// valueType returns the Go type expression of the Result field on the struct named name.
func (types goFile) valueType(name string) (string, error) {
	named := types.named()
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

func parseGoFunc(src string) *ast.FuncDecl {
	f, err := parser.ParseFile(token.NewFileSet(), "", "package p\n"+src, parser.SkipObjectResolution)
	if err != nil {
		panic(err)
	}
	return f.Decls[0].(*ast.FuncDecl)
}

func compositeField(expr ast.Expr, key string) string {
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		return ""
	}
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == key {
				if b, ok := kv.Value.(*ast.BasicLit); ok {
					s, _ := strconv.Unquote(b.Value)
					return s
				}
			}
		}
	}
	return ""
}

func ensureGoImports(file *ast.File, needed map[string]string) {
	for _, imp := range file.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		delete(needed, path)
	}
	if len(needed) == 0 {
		return
	}
	for _, decl := range file.Decls {
		d, ok := decl.(*ast.GenDecl)
		if !ok || d.Tok != token.IMPORT {
			continue
		}
		if !d.Lparen.IsValid() {
			d.Lparen = d.Pos()
		}
		for _, path := range slices.Sorted(maps.Keys(needed)) {
			spec := &ast.ImportSpec{Path: &ast.BasicLit{Kind: token.STRING, Value: strconv.Quote(path)}}
			if alias := needed[path]; alias != "" {
				spec.Name = ast.NewIdent(alias)
			}
			d.Specs = append(d.Specs, spec)
		}
		return
	}
}

type goUnwrap struct {
	kind, origOut, outType string
}

func goUnwrappedMethod(name, input, wire string, u goUnwrap) *ast.FuncDecl {
	var src string
	switch u.kind {
	case "void":
		src = fmt.Sprintf("func (c Client) %s(ctx context.Context, input %s) error {\n\t_, err := call(ctx, c.Caller, %q, input)\n\treturn err\n}", name, input, wire)
	case "text":
		src = fmt.Sprintf("func (c Client) %s(ctx context.Context, input %s) (string, error) {\n\tresult, err := call(ctx, c.Caller, %q, input)\n\tif err != nil {\n\t\treturn \"\", err\n\t}\n\treturn Text(result), nil\n}", name, input, wire)
	case "file":
		src = fmt.Sprintf("func (c Client) %s(ctx context.Context, input %s) (files.File, error) {\n\tresult, err := call(ctx, c.Caller, %q, input)\n\tif err != nil {\n\t\treturn files.File{}, err\n\t}\n\treturn fileFromResult(%q, result)\n}", name, input, wire, wire)
	case "value":
		src = fmt.Sprintf("func (c Client) %s(ctx context.Context, input %s) (%s, error) {\n\t_, output, err := structured[%s](ctx, c.Caller, %q, input)\n\treturn output.Result, err\n}", name, input, u.outType, u.origOut, wire)
	}
	return parseGoFunc(src)
}

func rewriteGoClient(raw []byte, events map[string]string, unwrap map[string]goUnwrap) ([]byte, error) {
	if len(events) == 0 && len(unwrap) == 0 {
		return raw, nil
	}
	client, err := parsedGo(raw)
	if err != nil {
		return nil, err
	}
	needed := map[string]string{}
	for _, u := range unwrap {
		if u.kind == "file" || strings.Contains(u.outType, "files.") {
			needed[GoRuntimeModule+"/files"] = "files"
		}
		if strings.Contains(u.outType, "json.") {
			needed["encoding/json"] = ""
		}
	}
	ensureGoImports(client.File, needed)
	kept := client.Decls[:0]
	for _, decl := range client.Decls {
		if d, ok := decl.(*ast.GenDecl); ok && d.Tok == token.VAR && len(events) > 0 {
			for _, spec := range d.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok && vs.Names[0].Name == "Tools" {
					if lit, ok := vs.Values[0].(*ast.CompositeLit); ok {
						lit.Elts = slices.DeleteFunc(lit.Elts, func(elt ast.Expr) bool { return events[compositeField(elt, "Name")] != "" })
					}
				}
			}
		} else if d, ok := decl.(*ast.FuncDecl); ok && d.Recv != nil && client.text(d.Recv.List[0].Type) == "Client" {
			wire := methodWire(d.Body)
			if events[wire] != "" {
				continue
			}
			if u := unwrap[wire]; u.kind != "" {
				decl = goUnwrappedMethod(d.Name.Name, client.text(d.Type.Params.List[1].Type), wire, u)
			}
		}
		kept = append(kept, decl)
	}
	client.Decls = kept
	var out bytes.Buffer
	fmt.Fprintf(&out, "// %s\n\n", header)
	if err := format.Node(&out, client.set, client.File); err != nil {
		return nil, err
	}
	return format.Source(out.Bytes())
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
	taken := map[string]bool{}
	for _, t := range contract.Tools {
		taken[t.Name] = true
	}
	eventWire := map[string]string{}
	eventKeys := make([]string, 0, len(contract.Events))
	for _, e := range contract.Events {
		key := e.Name
		for taken[key] || eventWire[key] != "" {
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
	unwrap := map[string]goUnwrap{}
	data := struct {
		Package, Alias           string
		JSON, Files              bool
		NeedVoid, NeedFileHelper bool
		Tasks, Reads, Events     []goFunction
	}{Package: client.Name.Name, Alias: alias}
	use := func(m goFunction) {
		data.NeedVoid = data.NeedVoid || m.Void
		data.Files = data.Files || strings.Contains(m.Output, "files.")
		data.JSON = data.JSON || strings.Contains(m.Output, "json.")
	}

	toolMethodNames := map[string]bool{}
	for _, t := range contract.Tools {
		method := methods[t.Name]
		if method.Name == "" {
			continue
		}
		toolMethodNames[method.Name] = true
		switch t.Returns {
		case "void":
			unwrap[t.Name] = goUnwrap{kind: "void"}
			method.Output, method.Void = "struct{}", true
		case "text":
			unwrap[t.Name] = goUnwrap{kind: "text"}
			method.Output = "string"
		case "file":
			unwrap[t.Name] = goUnwrap{kind: "file"}
			method.Output, data.NeedFileHelper = "files.File", true
		case "value":
			valType, err := types.valueType(method.Output)
			if err != nil {
				return fmt.Errorf("the tools of alias %s: %w", alias, err)
			}
			unwrap[t.Name] = goUnwrap{kind: "value", origOut: method.Output, outType: valType}
			method.Output = valType
		}
		f := t.function()
		if f.Task {
			data.Tasks = append(data.Tasks, method)
			use(method)
		}
		if isRead(f) {
			data.Reads = append(data.Reads, method)
			use(method)
		}
	}
	for _, key := range eventKeys {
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
		use(method)
	}
	data.Files = data.Files || data.NeedFileHelper

	rewritten, err := rewriteGoClient(s.files[pkg+"/client.go"], eventWire, unwrap)
	if err != nil {
		return fmt.Errorf("the tools of alias %s: %w", alias, err)
	}
	s.files[pkg+"/client.go"] = rewritten

	file := pkg + "/functions.go"
	s.write(file, goFunctions, data)
	source, err := format.Source(s.files[file])
	if err != nil {
		return fmt.Errorf("the tools of alias %s: %w", alias, err)
	}
	s.files[file] = source
	return nil
}
