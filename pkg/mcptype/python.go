package mcptype

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

var pythonKeywords = []string{
	"False", "None", "True", "and", "as", "assert", "async", "await", "break", "class",
	"continue", "def", "del", "elif", "else", "except", "finally", "for", "from", "global",
	"if", "import", "in", "is", "lambda", "nonlocal", "not", "or", "pass", "raise",
	"return", "try", "while", "with", "yield",
}

var pythonName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// pythonIdentifier reports whether name is a public ASCII identifier that is not a keyword.
func pythonIdentifier(name string) bool {
	return pythonName.MatchString(name) && !strings.HasPrefix(name, "_") && !slices.Contains(pythonKeywords, name)
}

// pythonMethod derives a method name for a tool whose name is not an identifier: its ASCII words
// joined by underscores, as Go joins them into a method name, with a prefix before a leading digit
// and a suffix after a keyword.
func pythonMethod(tool string) string {
	method := cmp.Or(strings.Join(asciiWords.FindAllString(tool, -1), "_"), "value")
	if method[0] >= '0' && method[0] <= '9' {
		method = "x" + method
	}
	if slices.Contains(pythonKeywords, method) {
		method += "_"
	}
	return method
}

// pythonMethods names each tool's method. A tool named as an identifier keeps its name, and the others
// take derived names. A derived name that another tool also claims is given to none of them, because
// a numeric suffix would move when the server adds a tool, leaving an existing method calling a
// different tool. Those tools and the ones the runtime does not expose, whose names start with an
// underscore, have no method.
func pythonMethods(tools catalog) map[string]string {
	methods := map[string]string{}
	claimed := map[string]int{}
	for name := range tools {
		if strings.HasPrefix(name, "_") {
			continue
		}
		method := name
		if !pythonIdentifier(name) {
			method = pythonMethod(name)
		}
		methods[name] = method
		claimed[method]++
	}
	maps.DeleteFunc(methods, func(name, method string) bool { return name != method && claimed[method] > 1 })
	return methods
}

func pythonBlock(header string, lines []string, indent string) string {
	body := indent + "pass"
	if len(lines) > 0 {
		body = strings.Join(lines, "\n")
	}
	return header + "\n" + body
}

func pythonOverloaded(lines []string) []string {
	if len(lines) > 1 {
		for i, line := range lines {
			lines[i] = "    @_typing.overload\n" + line
		}
	}
	return lines
}

type pythonEmitter struct {
	shapes  []string
	names   nameAllocator
	emitted map[*declaration]bool // Shared types already written.
	events  bool
	// Python evaluates TypedDict fields and alias values on import, so while a shape's recursive
	// types are declared their names may not exist yet. Every other type is rendered after them, and
	// a shared type is written when first rendered, before whatever uses it.
	declaring bool
	merging   bool // Rendering an intersection whose recursive members are inlined.
	files     bool // Whether a file argument was rendered, so that the module imports File.
}

// pythonTypedDict reports whether an object renders as a TypedDict rather than a dict.
func pythonTypedDict(value typ) bool {
	return value.kind == kindObject && value.extra.kind == extraClosed
}

// declare writes a shape's recursive types.
func (e *pythonEmitter) declare(s shape) {
	e.declaring = true
	defer func() { e.declaring = false }()
	for _, ref := range s.declared {
		if ref.cyclic {
			e.emit(ref)
		}
	}
}

// emit writes a declaration.
func (e *pythonEmitter) emit(ref *declaration) {
	e.emitted[ref] = true
	if pythonTypedDict(ref.value) {
		e.names.release(ref.name) // Rendering the TypedDict claims its name back.
		e.render(ref.value, ref.name)
	} else {
		rendered := e.render(ref.value, ref.name)
		e.shapes = append(e.shapes, fmt.Sprintf("%s: _typing.TypeAlias = %s", ref.name, rendered))
	}
}

func (e *pythonEmitter) render(value typ, name string) string {
	switch value.kind {
	case kindDeclared:
		if !value.ref.cyclic && !e.emitted[value.ref] {
			e.emit(value.ref)
		}
		if e.declaring && value.ref.cyclic {
			return quoted(value.ref.name)
		}
		return value.ref.name
	case kindNever:
		return "_typing.Never"
	case kindString:
		return "_builtins.str"
	case kindInteger:
		return "_builtins.int"
	case kindNumber:
		return "_builtins.float"
	case kindBoolean:
		return "_builtins.bool"
	case kindFile:
		e.files = true
		return "_File"
	case kindNull:
		return "None"
	case kindLiteral:
		switch literal := value.literal.(type) {
		case string:
			return fmt.Sprintf("_typing.Literal[%s]", quoted(literal))
		case bool:
			if literal {
				return "_typing.Literal[True]"
			}
			return "_typing.Literal[False]"
		case nil:
			return "None"
		case json.Number:
			if literal != "-0" && !strings.ContainsAny(string(literal), ".eE") {
				return fmt.Sprintf("_typing.Literal[%s]", literal)
			}
			return "_builtins.float"
		}
		return "_builtins.object"
	case kindArray:
		return fmt.Sprintf("_builtins.list[%s]", e.render(value.items[0], name+"Item"))
	case kindTuple:
		return "_builtins.list[_builtins.object]"
	case kindUnion:
		if len(value.items) == 0 {
			return "_typing.Never"
		}
		rendered := make([]string, len(value.items))
		for i, item := range value.items {
			rendered[i] = e.render(item, name)
		}
		// A quoted name does not support | at runtime.
		if e.declaring && slices.ContainsFunc(value.items, func(item typ) bool { return item.kind == kindDeclared && item.ref.cyclic }) {
			return "_typing.Union[" + strings.Join(rendered, ", ") + "]"
		}
		return strings.Join(rendered, " | ")
	case kindIntersection:
		// Only the outermost intersection inlines its recursive members, so that each renders once.
		// Shared members are inlined like any object.
		inline := !e.merging
		if inline {
			e.merging = true
			defer func() { e.merging = false }()
		}
		combined := map[string]field{}
		for _, item := range value.items {
			if item.kind == kindDeclared && (inline || !item.ref.cyclic) {
				item = item.ref.value
			}
			if item.kind != kindObject {
				return "_builtins.object"
			}
			for _, member := range item.fields {
				if previous, ok := combined[member.name]; ok && !reflect.DeepEqual(previous, member) {
					return "_builtins.object"
				}
				combined[member.name] = member
			}
		}
		fields := make([]field, 0, len(combined))
		for _, key := range sortedKeys(combined) {
			fields = append(fields, combined[key])
		}
		return e.render(objectType(fields, extra{kind: extraImplicit}), name)
	case kindObject:
		if !pythonTypedDict(value) {
			rendered := "_builtins.object"
			if len(value.fields) == 0 && value.extra.kind == extraOpen {
				rendered = e.render(*value.extra.value, name+"Value")
			}
			return fmt.Sprintf("_builtins.dict[_builtins.str, %s]", rendered)
		}
		fields := make([]string, 0, len(value.fields))
		for _, member := range value.fields {
			rendered := e.render(member.value, name+typeIdentifier(member.name))
			if !member.required {
				rendered = fmt.Sprintf("_typing.NotRequired[%s]", rendered)
			}
			fields = append(fields, fmt.Sprintf("%s: %s", quoted(member.name), rendered))
		}
		name = e.names.unique(name)
		e.shapes = append(e.shapes, fmt.Sprintf("%s = _typing.TypedDict(%q, {%s})", name, name, strings.Join(fields, ", ")))
		return name
	}
	return "_builtins.object"
}

// input renders one input type and its keyword signatures. Unpack requires a
// TypedDict, so unions become overloads and open objects use their value type.
func (e *pythonEmitter) input(value typ, name string) (string, []string) {
	for value.kind == kindDeclared && !pythonTypedDict(value.ref.value) {
		value = value.ref.value
	}
	if value.kind == kindUnion && len(value.items) > 0 {
		var inputs, arguments []string
		for _, item := range value.items {
			input, variants := e.input(item, name)
			inputs = append(inputs, input)
			arguments = append(arguments, variants...)
		}
		return strings.Join(inputs, " | "), arguments
	}
	input, argument := e.render(value, name), "_builtins.object"
	if e.names[input] != 0 {
		argument = "_typing.Unpack[" + input + "]"
	} else if item, ok := strings.CutPrefix(input, "_builtins.dict[_builtins.str, "); ok {
		argument = strings.TrimSuffix(item, "]")
	}
	return input, []string{argument}
}

func pythonPrepares(arguments []string) []string {
	prepares := make([]string, len(arguments))
	for i, argument := range arguments {
		prepares[i] = fmt.Sprintf("    def prepare(self, /, **arguments: %s) -> ToolCall: ...", argument)
	}
	return pythonOverloaded(prepares)
}

func (e *pythonEmitter) tool(clients *[]string, prefix string, signatures []string, method string) string {
	protocol := e.names.unique(prefix + "Tool")
	*clients = append(*clients, pythonBlock(fmt.Sprintf("class %s(_typing.Protocol):", protocol), signatures, "    "))
	return fmt.Sprintf("    %s: %s", method, protocol)
}

func generatePython(contracts, events map[string]catalog, own string, ownTools catalog) (string, string, map[string]map[string]string) {
	emitter := &pythonEmitter{names: newNameAllocator("Inputs", "Outputs", "InputTypes", "OutputTypes", "ToolCall"), emitted: map[*declaration]bool{}}
	renamed := map[string]map[string]string{}
	var clients []string
	exportNames := []string{"Inputs", "Outputs", "InputTypes", "OutputTypes"}
	exports := make([][]string, 4)
	var fields, indices []string
	for _, binding := range sortedKeys(contracts) {
		appName := emitter.names.unique(typeIdentifier(binding) + "App")
		toolsName := emitter.names.unique(typeIdentifier(binding) + "Tools")
		var methods, calls, starts []string
		appExports := make([][]string, 4)
		tools := contracts[binding]
		nameDeclarations(emitter.names, binding, tools)
		toolMethods := pythonMethods(tools)
		for _, name := range sortedKeys(tools) {
			tool, method := tools[name], toolMethods[name]
			shapes := []shape{tool.input, tool.output}
			prefix := typeIdentifier(binding) + typeIdentifier(name)
			emitter.declare(shapes[0])
			emitter.declare(shapes[1])
			input, arguments := emitter.input(shapes[0].value, prefix+"Input")
			output := emitter.render(shapes[1].value, prefix+"Output")
			returned := output
			if !tool.structured {
				returned = "_CompleteResult[_builtins.object]"
			}
			var signatures []string
			for _, argument := range arguments {
				call := fmt.Sprintf("(self, name: _typing.Literal[%s], options: _CallOptions | None = ..., /, **arguments: %s) -> _ToolResult[%s]", quoted(name), argument, output)
				calls = append(calls, "    async def call_tool"+call+": ...")
				starts = append(starts, "    async def start_task"+call+" | _CreateTaskResult: ...")
				signatures = append(signatures, fmt.Sprintf("    async def __call__(self, options: _CallOptions | None = ..., /, **arguments: %s) -> %s: ...", argument, returned))
			}
			if method == "" {
				continue
			}
			methods = append(methods, emitter.tool(&clients, prefix, append(pythonOverloaded(signatures), pythonPrepares(arguments)...), method))
			for i, rendered := range []string{input, output} {
				if i == 1 && !tool.structured {
					continue
				}
				appExports[i] = append(appExports[i], fmt.Sprintf("        %s: _typing.TypeAlias = %s", method, rendered))
				var types []string
				for _, member := range shapes[i].named {
					if pythonIdentifier(member.name) {
						types = append(types, fmt.Sprintf("            %s: _typing.TypeAlias = %s", member.name, emitter.render(member.value, prefix+exportNames[i]+typeIdentifier(member.name))))
					}
				}
				appExports[i+2] = append(appExports[i+2], pythonBlock(fmt.Sprintf("        class %s:", method), types, "            "))
			}
		}
		maps.DeleteFunc(toolMethods, func(tool, method string) bool { return tool == method })
		if len(toolMethods) > 0 {
			renamed[binding] = toolMethods
		}
		eventsName := emitter.names.unique(typeIdentifier(binding) + "Events")
		extName := emitter.names.unique(typeIdentifier(binding) + "Ext")
		appEvents := events[binding]
		nameDeclarations(emitter.names, binding, appEvents)
		var subscriptions []string
		for _, name := range sortedKeys(appEvents) {
			event := appEvents[name]
			prefix := typeIdentifier(binding) + typeIdentifier(name)
			emitter.declare(event.input)
			emitter.declare(event.output)
			arguments, _ := emitter.input(event.input.value, prefix+"Arguments")
			data := emitter.render(event.output.value, prefix+"Data")
			emitter.events = true
			subscriptions = append(subscriptions, fmt.Sprintf("    def subscribe(self, name: _typing.Literal[%s], arguments: %s, /, *, cursor: _builtins.str | None = ..., max_age: _builtins.float | None = ..., delivery: _typing.Literal[\"poll\", \"push\"] | None = ..., on_gap: _typing.Callable[[], _builtins.object] | None = ...) -> _Subscription[%s]: ...", quoted(name), arguments, data))
		}
		eventMethods := append([]string{"    async def list(self) -> _builtins.list[_builtins.dict[_builtins.str, _typing.Any]]: ..."}, pythonOverloaded(subscriptions)...)
		var app []string
		clients = append(clients, pythonBlock(fmt.Sprintf("class %s(_typing.Protocol):", toolsName), methods, "    "))
		clients = append(clients, pythonBlock(fmt.Sprintf("class %s(_typing.Protocol):", eventsName), eventMethods, "    "))
		clients = append(clients, pythonBlock(fmt.Sprintf("class %s(_typing.Protocol):", extName), []string{"    events: " + eventsName}, "    "))
		app = append(app, "    tools: "+toolsName, "    ext: "+extName)
		app = append(app, pythonOverloaded(calls)...)
		app = append(app, pythonOverloaded(starts)...)
		app = append(app,
			"    async def get_task(self, task_id: _builtins.str, *, timeout: _builtins.float | None = ...) -> _DetailedTask: ...",
			"    async def update_task(self, task_id: _builtins.str, input_responses: _InputResponses, *, timeout: _builtins.float | None = ...) -> None: ...",
			"    async def cancel_task(self, task_id: _builtins.str, *, timeout: _builtins.float | None = ...) -> None: ...",
		)
		clients = append(clients, pythonBlock(fmt.Sprintf("class %s(_typing.Protocol):", appName), app, "    "))
		if pythonIdentifier(binding) {
			fields = append(fields, fmt.Sprintf("    %s: %s", binding, appName))
			for i := range exports {
				exports[i] = append(exports[i], pythonBlock(fmt.Sprintf("    class %s:", binding), appExports[i], "        "))
			}
		}
		indices = append(indices, fmt.Sprintf("    def __getitem__(self, name: _typing.Literal[%s]) -> %s: ...", quoted(binding), appName))
	}
	ownEmitter, owned, ownImport := &pythonEmitter{names: emitter.names, emitted: map[*declaration]bool{}}, []string(nil), ""
	if own != "" {
		appName := emitter.names.unique(typeIdentifier(own) + "App")
		toolsName := emitter.names.unique(typeIdentifier(own) + "Tools")
		nameDeclarations(emitter.names, own, ownTools)
		var methods []string
		for _, name := range sortedKeys(ownTools) {
			if !pythonIdentifier(name) {
				continue
			}
			prefix := typeIdentifier(own) + typeIdentifier(name)
			ownEmitter.declare(ownTools[name].input)
			_, arguments := ownEmitter.input(ownTools[name].input.value, prefix+"Input")
			methods = append(methods, ownEmitter.tool(&owned, prefix, pythonPrepares(arguments), name))
		}
		owned = append(owned, pythonBlock(fmt.Sprintf("class %s(_typing.Protocol):", toolsName), methods, "    "))
		owned = append(owned, pythonBlock(fmt.Sprintf("class %s(_typing.Protocol):", appName), []string{"    tools: " + toolsName}, "    "))
		ownImport = "\n    from ._own import " + appName
		if pythonIdentifier(own) {
			fields = append(fields, fmt.Sprintf("    %s: %s", own, appName))
		}
		indices = append(indices, fmt.Sprintf("    def __getitem__(self, name: _typing.Literal[%s]) -> %s: ...", quoted(own), appName))
	}
	imports := "import builtins as _builtins\nimport typing as _typing"
	if emitter.files {
		imports += "\n\nfrom holon.ext.files import File as _File"
	}
	if emitter.events && !emitter.files {
		imports += "\n"
	}
	if emitter.events {
		imports += "\nfrom holon.ext.events import Subscription as _Subscription"
	}
	imports += "\n\nif _typing.TYPE_CHECKING:\n    from holon.client import CreateTaskResult as _CreateTaskResult\n    from holon.client import DetailedTask as _DetailedTask\n    from mcp.types import InputResponses as _InputResponses" + ownImport
	sections := []string{imports}
	sections = append(sections, emitter.shapes...)
	for i, name := range exportNames {
		sections = append(sections, pythonBlock(fmt.Sprintf("class %s:", name), exports[i], "    "))
	}
	sections = append(sections, clients...)
	fields = append(fields, pythonOverloaded(indices)...)
	sections = append(sections, pythonBlock("class _Clients(_typing.Protocol):", fields, "    "))
	if own == "" {
		return strings.Join(sections, "\n\n") + "\n", "", renamed
	}
	imports = pythonOwnHeader
	if ownEmitter.files {
		imports += "\nfrom holon.ext.files import File as _File"
	}
	return strings.Join(sections, "\n\n") + "\n", strings.Join(slices.Concat([]string{imports}, ownEmitter.shapes, owned), "\n\n") + "\n", renamed
}
