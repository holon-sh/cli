package mcptype

import (
	"fmt"
	"go/format"
	"strconv"
	"strings"
)

// The generated Go package holon: declarations and one client variable per dependency.

func generateGoPackage(request generateRequest, catalogs map[string]catalog) (map[string]string, error) {
	names := newNameAllocator()
	var declarations, source strings.Builder
	hasTools := false
	for _, binding := range sortedKeys(catalogs) {
		client := names.unique(typeIdentifier(binding))
		methodNames := newNameAllocator("CallTool", "Prepare")
		tools := catalogs[binding]
		nameDeclarations(names, binding, tools)
		var methods strings.Builder
		fmt.Fprintf(&source, "\nvar %s = _%s{_dependency: &holon.Dependency{Name: %s, Tools: map[string]holon.ToolSchema{", client, client, strconv.Quote(binding))
		if len(tools) > 0 {
			source.WriteByte('\n')
			hasTools = true
		}
		for _, name := range sortedKeys(tools) {
			tool, schema := tools[name], request.contracts[binding].Tools[name]
			method := methodNames.unique(typeIdentifier(name))
			symbols := []string{names.unique(client + method + "Input"), names.unique(client + method + "Output")}
			for i, shape := range []shape{tool.input, tool.output} {
				for _, ref := range shape.declared {
					// Only a defined type can contain itself, but one defined from json.RawMessage would
					// lose its methods.
					writeGoDeclaration(&declarations, ref.name, ref.value, ref.cyclic && goComposite(ref.value))
				}
				writeGoDeclaration(&declarations, symbols[i], shape.value, false)
			}
			output := `""`
			if schema.Output != nil {
				output = strconv.Quote(string(encode(schema.Output)))
			}
			fmt.Fprintf(&source, "\t%s: {\n\t\tInput:  %s,\n\t\tOutput: %s,\n\t},\n", strconv.Quote(name), strconv.Quote(string(encode(schema.Input))), output)
			fmt.Fprintf(&methods, "\nfunc (client _%s) %s(ctx context.Context, input %s) (%s, error) {\n\treturn holon.Call[%s](ctx, client._dependency, %s, input)\n}\n", client, method, symbols[0], symbols[1], symbols[1], strconv.Quote(name))
			fmt.Fprintf(&methods, "\nfunc (_prepare%s) %s(input %s) holon.ToolCall {\n\treturn holon.ToolCall{App: %s, Name: %s, Arguments: input}\n}\n", client, method, symbols[0], strconv.Quote(binding), strconv.Quote(name))
		}
		fmt.Fprintf(&source, "}}}\n\ntype _%[1]s struct {\n\t*_dependency\n\tPrepare _prepare%[1]s\n}\n\ntype _prepare%[1]s struct{}\n%[2]s", client, methods.String())
	}
	var imports []string
	if hasTools {
		imports = append(imports, "\t\"context\"\n")
	}
	text, types := source.String(), declarations.String()
	if len(catalogs) > 0 {
		imports = append(imports, fmt.Sprintf("\tholon %s\n", strconv.Quote(request.GoModule)))
		text = "\ntype _dependency = holon.Dependency\n" + text
	}
	header := ""
	if len(imports) > 0 {
		header = fmt.Sprintf("\nimport (\n%s)\n", strings.Join(imports, "\n"))
	}
	if strings.Contains(types, "json.") {
		types = "import \"encoding/json\"\n\n" + types
	}
	formatted, err := format.Source([]byte("package holon\n" + header + text))
	return map[string]string{
		"types.go":   "package holon\n\n" + types,
		"clients.go": string(formatted),
	}, err
}

func writeGoDeclaration(out *strings.Builder, name string, value typ, defined bool) {
	out.WriteString("type ")
	out.WriteString(name)
	out.WriteByte(' ')
	if !defined {
		out.WriteString("= ")
	}
	writeGo(out, value)
	out.WriteString("\n\n")
}
